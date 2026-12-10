# Consistent database backups

Use hooks and snapshots when a claim holds a database or another
program that keeps files open and changes them while it runs:
PostgreSQL, MySQL or MariaDB, MongoDB, Redis. kbo copies a claim file by
file, and files that change during the copy can make a copy the
database cannot start from. Two tools fix that and work together:
*hooks*, commands that a pod declares in annotations and kbo runs in it
before and after its claims are captured (flush, lock, unlock, dump),
and *CSI volume snapshots*, which capture a claim at one instant so that
the database is paused only while the snapshot is cut.

## Before you begin

- kbo is installed and a BackupStorage is `Ready`
  ([getting started](../getting-started.md)). The examples use a storage
  named `s3` and kbo installed as the release `kbo` in `kbo-system`.
- The manager may run commands in pods. The chart value `rbac.hooks`
  (default `true`) grants it `get` and `create` on `pods/exec`:

  ```bash
  kubectl auth can-i create pods --subresource=exec \
    --as=system:serviceaccount:kbo-system:kbo -n orders
  ```

- The container that runs the hooks has `/bin/sh` and the database's
  client (`psql`, `mysql`, `mongosh`, `redis-cli`). The official images
  of these databases have both; distroless images have no shell.
- You may change the database's pod template. For a database installed
  with a chart, put the annotations into the chart's pod annotations
  value, or the next `helm upgrade` removes them.
- For snapshots: the snapshot CRDs and controller, a CSI driver that
  supports snapshots and a VolumeSnapshotClass for it
  ([deployment.md](../deployment.md#volume-snapshots)).

## Crash-consistent and application-consistent copies

- A **live copy** (`method: Live`) reads the files of the claim one
  after another while the database writes. Without a hook it can hold
  parts of different moments: not even crash-consistent.
- A **snapshot** (`method: Snapshot`) captures the claim at one instant,
  like a power cut: crash-consistent. Databases with a write-ahead log
  recover from it at start. Each claim is snapshotted on its own, so a
  database spread over several claims needs a hook to be consistent
  across them.
- An **application-consistent** copy is taken while the database has
  flushed its data and accepts no writes, or holds a dump the database
  wrote itself. It needs no crash recovery.

| Method | No hook | Freeze hook | Dump hook |
|---|---|---|---|
| `Live` | unreliable for a database | consistent; writes wait for the whole copy | the dump is consistent, the data files are not |
| `Snapshot` | crash-consistent | consistent; writes wait only for the snapshot | the dump is consistent |

## How hooks run

Put the annotations on the pod; in a Deployment or StatefulSet, on the
pod template:

| Annotation | Default | Meaning |
|---|---|---|
| `kbo.kubebench.io/pre-backup` | none | Shell command run before the first of the pod's claims is copied or snapshotted |
| `kbo.kubebench.io/post-backup` | none | Shell command run once all of the pod's claims are captured, whatever the outcome |
| `kbo.kubebench.io/hook-container` | the first container | Container of `spec.containers` the commands run in |
| `kbo.kubebench.io/hook-timeout` | `5m` | Bound of each command, a duration from `1s` to `24h` |
| `kbo.kubebench.io/hook-on-error` | `Fail` | A failed pre-backup hook: `Fail` fails the pod's claims without copying them, `Continue` copies them with a warning |

- **How.** The manager runs the command through the API server's
  `pods/exec` as `/bin/sh -c '<command>'` in the named container, with
  the container's user, environment and file system, without standard
  input or a terminal. A multi-line annotation is one shell script. The
  command is read from the pod when it runs and is never stored.
- **Which pods.** Running pods, not being deleted, that mount a claim
  the backup copies. They are listed when the run is planned
  (`status.volumes.hooks`); a pod that starts later has no hooks in
  that run.
- **When.** The pre-backup hook runs once per pod and run, before the
  copy or snapshot of the first of its claims; a claim waits for the
  pre-backup hooks of every pod that uses it. The post-backup hook runs
  once, after every claim of the pod is captured: its live copy ended,
  or its snapshot is ready to use. It also runs after a failed copy and
  after a failed pre-backup hook, which may have done half its work; it
  is skipped only when the pre-backup hook never started.
- **Failures.** A hook fails when its exit status is not 0, when it
  times out, and when the pod is gone, replaced, no longer running or
  lost the annotation. A pre-backup hook also stops at the Backup's
  `spec.timeout`. With `Fail` the pod's claims are `Failed`; with
  `Continue` they are copied and the Backup counts a warning. A failed
  post-backup hook is a warning and never fails a claim. A hook that
  ran and failed emits a `Warning` Event `HookFailed` on the Backup.
  Invalid annotations, such as `hook-timeout: 48h` or a container that
  does not exist, fail the pod's hooks when the run is planned
  (`invalid hook annotations: …`).
- **A timeout ends the wait, not the command.** The command can go on
  in the container after kbo gave up on it. Bound long work inside the
  script.
- **Idempotent.** A manager that restarts while a post-backup hook runs
  runs it again. A pre-backup hook that was running then counts as
  failed (`the operator restarted while the hook ran; whether it did its
  work is unknown`). Write hooks that do no harm when they run twice,
  and a post-backup hook that does no harm without its pre-backup hook.
  The examples below first undo what an earlier run may have left.
- **Slots.** A pre-backup hook takes one of the run's
  `spec.volumes.parallelism` slots (default `2`) while it runs.
- **Off switches.** `spec.volumes.hooks.enabled: false` on a Backup, or
  in a schedule's template, skips every hook of that run. The chart
  value `rbac.hooks=false` withholds `pods/exec` from the manager: every
  hook then fails, and with `Fail` so do the claims of pods that declare
  hooks.

## Steps

### 1. Find out how the claims will be read

```bash
kubectl get pvc -n orders \
  -o custom-columns=CLAIM:.metadata.name,CLASS:.spec.storageClassName,VOLUME:.spec.volumeName
kubectl get pv <volume> -o jsonpath='{.spec.csi.driver}{"\n"}'
kubectl get volumesnapshotclasses
```

A claim is read from a snapshot (with the default `snapshot:
IfAvailable`) when its volume is a CSI volume, the cluster serves
`snapshot.storage.k8s.io/v1`, a VolumeSnapshotClass exists for the
driver, and the claim or its volume names a StorageClass. Every other
claim is read live. After a backup, `method` of each claim in
`status.volumes.items` says which it was.

### 2. Add hooks to the database

The example is a PostgreSQL StatefulSet in the namespace `orders`. The
pre-backup hook locks every table of the database `app` against writes,
waits until the lock is granted and writes a checkpoint; the
post-backup hook ends the lock.

```yaml
apiVersion: v1
kind: Namespace
metadata:
  name: orders
---
apiVersion: v1
kind: Secret
metadata:
  name: postgres-auth
  namespace: orders
stringData:
  POSTGRES_PASSWORD: change-me
---
apiVersion: v1
kind: ConfigMap
metadata:
  name: postgres-hooks
  namespace: orders
data:
  # Locks every table of the database "app" against writes in a session
  # that stays in the background, waits until the lock is granted, then
  # writes a checkpoint. The lock ends with thaw.sh, or after 15 minutes.
  freeze.sh: |
    set -e
    q() { psql -U postgres -d app -Atq -c "$1"; }
    q "SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE application_name = 'kbo-freeze'" >/dev/null
    tables=$(q "SELECT string_agg(format('%I.%I', schemaname, tablename), ', ') FROM pg_tables WHERE schemaname NOT IN ('pg_catalog', 'information_schema')")
    if [ -n "$tables" ]; then
      PGAPPNAME=kbo-freeze setsid nohup psql -U postgres -d app -q \
        -c "BEGIN; LOCK TABLE $tables IN EXCLUSIVE MODE; SELECT pg_sleep(900);" >/dev/null 2>&1 &
      i=0
      until [ "$(q "SELECT count(*) FROM pg_stat_activity WHERE application_name = 'kbo-freeze' AND wait_event = 'PgSleep'")" = 1 ]; do
        i=$((i + 1)); [ $i -lt 300 ] || { echo "the tables were not locked within 30 seconds" >&2; exit 1; }
        sleep 0.1
      done
    fi
    q CHECKPOINT
  thaw.sh: |
    psql -U postgres -d app -Atq -c "SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE application_name = 'kbo-freeze'" >/dev/null
---
apiVersion: v1
kind: Service
metadata:
  name: postgres
  namespace: orders
spec:
  clusterIP: None
  selector:
    app: postgres
  ports:
    - port: 5432
---
apiVersion: apps/v1
kind: StatefulSet
metadata:
  name: postgres
  namespace: orders
spec:
  serviceName: postgres
  replicas: 1
  selector:
    matchLabels:
      app: postgres
  template:
    metadata:
      labels:
        app: postgres
      annotations:
        kbo.kubebench.io/pre-backup: "sh /hooks/freeze.sh"
        kbo.kubebench.io/post-backup: "sh /hooks/thaw.sh"
        kbo.kubebench.io/hook-container: postgres
        kbo.kubebench.io/hook-timeout: 2m
    spec:
      # The freeze leaves a psql in the background. With a shared process
      # namespace it is not a child of the postmaster, which would take
      # its end for a crashed server process and restart.
      shareProcessNamespace: true
      containers:
        - name: postgres
          image: postgres:17
          env:
            - name: POSTGRES_DB
              value: app
            - name: PGDATA
              value: /var/lib/postgresql/data/pgdata
            - name: POSTGRES_PASSWORD
              valueFrom:
                secretKeyRef:
                  name: postgres-auth
                  key: POSTGRES_PASSWORD
          volumeMounts:
            - name: data
              mountPath: /var/lib/postgresql/data
            - name: hooks
              mountPath: /hooks
              readOnly: true
      volumes:
        - name: hooks
          configMap:
            name: postgres-hooks
  volumeClaimTemplates:
    - metadata:
        name: data
      spec:
        accessModes: [ReadWriteOnce]
        resources:
          requests:
            storage: 1Gi
```

What matters in it:

- **The lock lives in a background session.** A table lock ends with
  its session, and the hook must return before kbo copies anything, so
  a `psql` in the background holds the lock and the hook only waits
  until it is granted. `CHECKPOINT` then writes every changed page to
  the data files, so a restore has almost nothing to recover.
- **Its output goes to `/dev/null`.** An exec ends only when every
  process that holds its output has closed it: a background process
  that keeps the output open keeps the hook running until it ends or
  the hook times out.
- **`pg_sleep(900)` bounds the freeze** to 15 minutes if the post-backup
  hook never comes. Make it longer than the capture takes: the whole
  copy for a live copy, the snapshot for a snapshot. When the sleep
  ends first, the lock ends silently and the copy goes on unlocked.
- **`shareProcessNamespace: true`** makes the pause container, not the
  database, the parent of orphaned processes.
- **Reads go on; writes wait** until the thaw. Clients with short
  timeouts of their own may fail during the freeze.
- The first statement ends a freeze an earlier run left behind; the
  thaw does nothing when there is no freeze. Both can run twice.
- The lock covers the tables of the database `app` that exist when the
  hook runs. Lock the tables of every database the application writes.

Apply it and run both hooks once by hand, the way kbo runs them:

```bash
kubectl apply -f postgres.yaml
kubectl -n orders rollout status statefulset/postgres --timeout=5m
kubectl -n orders exec postgres-0 -c postgres -- /bin/sh -c 'sh /hooks/freeze.sh'
kubectl -n orders exec postgres-0 -c postgres -- /bin/sh -c 'sh /hooks/thaw.sh'
```

Both return within a second or two with exit status 0.

### 3. Back up and read the hooks' outcome

```yaml
apiVersion: kbo.kubebench.io/v1alpha1
kind: Backup
metadata:
  name: orders-1
spec:
  storageRef:
    name: s3
  etcd:
    enabled: false
  applications:
    - kind: StatefulSet
      namespace: orders
      name: postgres
```

```bash
kubectl apply -f orders-1.yaml
kubectl wait backup/orders-1 --for=condition=Complete --timeout=1h
kubectl get backup orders-1 -o json | jq '.status.volumes.hooks'
```

```json
[
  {
    "claims": [
      "data-postgres-0"
    ],
    "container": "postgres",
    "namespace": "orders",
    "onError": "Fail",
    "pod": "postgres-0",
    "postBackup": {
      "completionTime": "2026-12-10T06:35:46Z",
      "exitCode": 0,
      "phase": "Succeeded",
      "startTime": "2026-12-10T06:35:46Z"
    },
    "preBackup": {
      "completionTime": "2026-12-10T06:35:40Z",
      "exitCode": 0,
      "phase": "Succeeded",
      "startTime": "2026-12-10T06:35:40Z"
    },
    "timeout": "2m0s",
    "uid": "4c5c90d7-ce5c-4623-addc-65a185ef1034"
  }
]
```

A hook's `phase` is `Pending`, `Running`, `Succeeded`, `Failed` or
`Skipped`. The database was frozen from the end of the pre-backup hook
to the start of the post-backup hook:

```bash
kubectl get backup orders-1 -o json | jq -r '.status.volumes.hooks[]
  | "\(.pod): frozen from \(.preBackup.completionTime) to \(.postBackup.startTime)"'
```

```text
postgres-0: frozen from 2026-12-10T06:35:40Z to 2026-12-10T06:35:46Z
```

When a hook fails, the claims and the Events say why; the message
holds the end of the hook's output:

```bash
kubectl get backup orders-1 -o json | jq -c '.status.volumes.items[] | {name, phase, method, message}'
kubectl get events --field-selector involvedObject.name=orders-1,reason=HookFailed
```

```text
{"name":"data-postgres-0","phase":"Failed","method":null,"message":"the pre-backup hook of pod postgres-0 failed (hook-on-error is Fail): exit code 1; output: the tables were not locked within 30 seconds"}
```

With `hook-on-error: Continue` the claim is copied instead and says
`copied although the pre-backup hook of pod postgres-0 failed
(hook-on-error is Continue)`.

### 4. MySQL or MariaDB

`FLUSH TABLES WITH READ LOCK` belongs to the session that took it. A
hook such as `mysql -e "FLUSH TABLES WITH READ LOCK"` ends its session
when it returns, and the lock with it: the copy then runs unlocked
while the hook reported success. Hold the lock in a session in the
background, note its connection ID, and end that connection in the
post-backup hook. Save as `mysql-hooks.yaml`:

```yaml
spec:
  template:
    metadata:
      annotations:
        kbo.kubebench.io/hook-container: mysql
        kbo.kubebench.io/hook-timeout: 2m
        kbo.kubebench.io/pre-backup: |
          set -e
          export MYSQL_PWD="$MYSQL_ROOT_PASSWORD"
          out=/tmp/kbo-freeze.out
          [ ! -s "$out" ] || mysql -uroot -e "KILL $(head -n 1 "$out")" 2>/dev/null || true
          nohup mysql -uroot -N -n -e "SELECT CONNECTION_ID(); SET SESSION lock_wait_timeout = 60;
            FLUSH TABLES WITH READ LOCK; SELECT 'locked'; DO SLEEP(900);" >"$out" 2>&1 &
          until grep -qx locked "$out"; do
            kill -0 $! 2>/dev/null || { cat "$out" >&2; exit 1; }
            sleep 0.1
          done
        kbo.kubebench.io/post-backup: |
          export MYSQL_PWD="$MYSQL_ROOT_PASSWORD"
          out=/tmp/kbo-freeze.out
          [ ! -s "$out" ] || mysql -uroot -e "KILL $(head -n 1 "$out")" 2>/dev/null || true
          rm -f "$out"
    spec:
      shareProcessNamespace: true
```

```bash
kubectl -n mysql patch statefulset mysql --patch-file mysql-hooks.yaml
kubectl -n mysql rollout status statefulset/mysql --timeout=5m
```

- The lock waits for running statements and blocks new writes while it
  waits; `lock_wait_timeout = 60` gives up after a minute, and the hook
  then fails with the client's error.
- `-n` makes the client print `locked` as soon as the lock is held;
  `DO SLEEP(900)` bounds the freeze to 15 minutes.
- **InnoDB keeps writing its files under the lock**: it flushes changed
  pages and writes its redo log in the background. The lock makes a
  snapshot application-consistent, but a live copy can still read
  files that change. For a live copy, write a dump (step 7).
- In a MariaDB image without a `mysql` command, call `mariadb`, and use
  the password variable that your pod sets.

### 5. MongoDB

`db.fsyncLock()` flushes the data files and blocks writes until
`db.fsyncUnlock()`. Unlike the MySQL lock it outlives the connection
that took it, so the hook can return at once. Locks nest: each lock
needs its own unlock, so both hooks first unlock until none is left.
Save as `mongo-hooks.yaml`:

```yaml
spec:
  template:
    metadata:
      annotations:
        kbo.kubebench.io/hook-container: mongo
        kbo.kubebench.io/hook-timeout: 2m
        kbo.kubebench.io/pre-backup: |
          mongosh --quiet -u "$MONGO_INITDB_ROOT_USERNAME" -p "$MONGO_INITDB_ROOT_PASSWORD" \
            --authenticationDatabase admin admin --eval '
              try { while (Number(db.fsyncUnlock().lockCount) > 0) {} } catch (e) {}
              db.fsyncLock()'
        kbo.kubebench.io/post-backup: |
          mongosh --quiet -u "$MONGO_INITDB_ROOT_USERNAME" -p "$MONGO_INITDB_ROOT_PASSWORD" \
            --authenticationDatabase admin admin --eval '
              try { while (Number(db.fsyncUnlock().lockCount) > 0) {} } catch (e) {}'
```

```bash
kubectl -n mongo patch statefulset mongo --patch-file mongo-hooks.yaml
kubectl -n mongo rollout status statefulset/mongo --timeout=5m
```

Reads go on while the lock holds. The user needs the `fsync` and
`unlock` privileges (the root user has both).

### 6. Redis

`BGSAVE` writes `dump.rdb` in a child process. The hook starts a save
(retrying while another one runs), waits until it ends and checks that
it succeeded. Redis writes the new file under a temporary name and
renames it, so even a live copy reads either the old or the new file,
never half of one. No post-backup hook is needed. Save as
`redis-hooks.yaml`:

```yaml
spec:
  template:
    metadata:
      annotations:
        kbo.kubebench.io/hook-container: redis
        kbo.kubebench.io/hook-timeout: 10m
        kbo.kubebench.io/pre-backup: |
          set -e
          until redis-cli BGSAVE | grep -q started; do sleep 1; done
          while redis-cli INFO persistence | grep -q '^rdb_bgsave_in_progress:1'; do sleep 1; done
          redis-cli INFO persistence | grep -q '^rdb_last_bgsave_status:ok'
```

```bash
kubectl -n redis patch statefulset redis --patch-file redis-hooks.yaml
kubectl -n redis rollout status statefulset/redis --timeout=5m
```

With `requirepass`, give the container the variable `REDISCLI_AUTH`.
With `appendonly yes`, Redis starts from its append-only files, not
from `dump.rdb`: read such a claim from a snapshot.

### 7. Write a dump instead of a freeze (live copies)

When the claims are read live, a freeze makes writers wait for the
whole copy, and for MySQL it does not stop InnoDB from writing. A
pre-backup hook that writes a dump into the claim avoids both: the
database dumps a consistent view without blocking writes (`pg_dumpall`
per database, `mysqldump --single-transaction` for InnoDB tables), and
the copy reads the finished file. The claim needs room for the dump.

PostgreSQL, as `postgres-dump.yaml`:

```yaml
spec:
  template:
    metadata:
      annotations:
        kbo.kubebench.io/hook-container: postgres
        kbo.kubebench.io/hook-timeout: 30m
        kbo.kubebench.io/pre-backup: |
          set -e
          dir=/var/lib/postgresql/data/dump
          mkdir -p "$dir"
          pg_dumpall -U postgres --clean --if-exists > "$dir/all.sql.tmp"
          mv "$dir/all.sql.tmp" "$dir/all.sql"
        kbo.kubebench.io/post-backup: null
```

MySQL, as `mysql-dump.yaml`:

```yaml
spec:
  template:
    metadata:
      annotations:
        kbo.kubebench.io/hook-container: mysql
        kbo.kubebench.io/hook-timeout: 30m
        kbo.kubebench.io/pre-backup: |
          set -e
          export MYSQL_PWD="$MYSQL_ROOT_PASSWORD"
          mysqldump -uroot --single-transaction --routines --events --all-databases > /var/lib/mysql/dump.sql.tmp
          mv /var/lib/mysql/dump.sql.tmp /var/lib/mysql/dump.sql
        kbo.kubebench.io/post-backup: null
```

```bash
kubectl -n orders patch statefulset postgres --patch-file postgres-dump.yaml
kubectl -n mysql patch statefulset mysql --patch-file mysql-dump.yaml
```

`null` removes the freeze's post-backup hook. The file is renamed only
when the dump is complete, so a failed dump never replaces a good one.
After a restore, treat the dump as the backup: load it into a freshly
initialised database (`psql -U postgres -f all.sql`,
`mysql -uroot < dump.sql`) rather than trusting the copied data files.

### 8. Shorten the pause with snapshots

With snapshots the application is paused only while the snapshots are
cut, not while the data is copied:

| Step | `Live` | `Snapshot` |
|---|---|---|
| 1 | pre-backup hook | pre-backup hook |
| 2 | the Job copies the claim | a VolumeSnapshot is created and waited for until it is ready to use |
| 3 | post-backup hook | a temporary claim restored from the snapshot and the Job that reads it are created; post-backup hook |
| 4 | | the Job copies the temporary claim; both objects are deleted |

```yaml
apiVersion: kbo.kubebench.io/v1alpha1
kind: Backup
metadata:
  name: orders-2
spec:
  storageRef:
    name: s3
  etcd:
    enabled: false
  applications:
    - kind: StatefulSet
      namespace: orders
      name: postgres
  volumes:
    snapshot: Always
    snapshotClassName: csi-snapclass
    parallelism: 4
```

- `snapshot`: `IfAvailable` (default) takes a snapshot where one can be
  taken and copies other claims live, also when a snapshot fails or is
  refused (Event `SnapshotUnavailable`); the pause then lasts for that
  live copy. `Always` fails a claim that cannot be snapshotted
  (`cannot snapshot the claim: <reason>`) instead. `Never` copies every
  claim live.
- `snapshotClassName`: the VolumeSnapshotClass to use. Its driver must
  be the claim's driver. Unset, kbo takes the driver's class annotated
  `snapshot.storage.kubernetes.io/is-default-class: "true"`, else its
  first by name.
- `parallelism`: a claim read from a snapshot holds a slot until its
  copy ends, and the post-backup hook waits for every claim of the pod.
  Give at least as many slots as the pod has claims, so that all its
  snapshots are cut together; otherwise the pause includes copies.
- The snapshot of a frozen, flushed database is application-consistent;
  without a hook it is crash-consistent.

```bash
kubectl get backup orders-2 -o json | jq -c '.status.volumes.items[] | {name, method, phase}'
```

## Verify

Restore the backup into another namespace and check the data from
inside the database:

```yaml
apiVersion: kbo.kubebench.io/v1alpha1
kind: Restore
metadata:
  name: orders-1-check
spec:
  backupRef:
    name: orders-1
  namespaceMapping:
    orders: orders-check
```

```bash
kubectl apply -f orders-1-check.yaml
kubectl wait restore/orders-1-check --for=condition=Complete --timeout=1h
kubectl -n orders-check rollout status statefulset/postgres --timeout=5m
kubectl -n orders-check logs postgres-0 -c postgres | grep -E 'redo|ready to accept'
kubectl -n orders-check exec postgres-0 -c postgres -- \
  psql -U postgres -d app -Atc 'SELECT count(*), max(ts) FROM ticks'
```

Here an application inserted a row into the table `ticks` every
100 ms during the backup. The copy taken under the freeze starts after
a recovery with almost nothing to replay, and holds exactly the rows
written before the pre-backup hook ended; the next row in the source
was written 5.6 seconds later, after the thaw:

```text
2026-12-10 06:36:15.807 UTC [35] LOG:  redo starts at 0/87A5730
2026-12-10 06:36:15.807 UTC [35] LOG:  redo done at 0/87A5788 system usage: CPU: user: 0.00 s, system: 0.00 s, elapsed: 0.00 s
2026-12-10 06:36:15.816 UTC [7] LOG:  database system is ready to accept connections
69|2026-12-10 06:35:40.652654+00
```

For MySQL, MongoDB and Redis, check a row count or a key you know in
the same way. Delete the copy afterwards:

```bash
kubectl delete namespace orders-check
kubectl delete restore orders-1-check
```

## Limits and pitfalls

- **A lock ends with its session.** A hook that takes a lock in its own
  client and returns has released it. Keep the session in the
  background (PostgreSQL, MySQL) or use a lock that outlives it
  (MongoDB).
- **Background processes**: redirect their output, or the hook waits
  for them; bound them (`pg_sleep`, `SLEEP`), because a post-backup hook
  that never comes, or a hook that timed out while still running, can
  otherwise leave the lock behind.
- **The pause is per pod**: from the end of its pre-backup hook to the
  start of its post-backup hook, while kbo captures all of the pod's
  claims. With live copies that is the whole copy.
- **Pod by pod.** Each pod runs its own hooks. In a replicated database
  every member is frozen on its own; when the members hold the same
  data, one member's claim may be enough: annotate the claims of the
  others with `kbo.kubebench.io/exclude=true`.
- **Not hooked**: pods that are not `Running` when the run is planned,
  pods whose claims the backup does not copy, and init and sidecar
  containers (`hook-container` names a container of `spec.containers`).
- **A pod replaced during the run** (a rollout, an eviction) fails its
  hooks: `the pod was replaced by another of the same name after the run
  was planned`.
- **`shareProcessNamespace: true`** lets the containers of the pod see
  each other's processes.
- **Output is visible**: the end of a failed hook's output is stored in
  the Backup's status and its index in the storage, which every reader
  of Backups sees ([security.md](../security.md#hooks)). Do not print
  secrets.
- **Restored copies keep the annotations**, so they are hooked in their
  next backups too.
- **Snapshots are taken claim by claim.** Without a freeze, a database
  whose data and log are on two claims gets two snapshots of different
  instants.

## Related

- [configuration.md: Annotations and labels](../configuration.md#annotations-and-labels)
  and [Backup](../configuration.md#backup): every field
- [deployment.md: Application hooks](../deployment.md#application-hooks)
  and [Volume snapshots](../deployment.md#volume-snapshots)
- [security.md: Hooks](../security.md#hooks)
- [Back up and restore one application](application-backup.md)
- [Schedules and retention](schedules-and-retention.md)
- [Migrate to another cluster](migrate-cluster.md)
- [Troubleshooting](../troubleshooting.md)
