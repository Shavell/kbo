# Disaster recovery

Use this guide to prepare for losing a cluster, or part of one, and to
recover when it happens: the whole cluster, its control-plane
datastore, a namespace, or the data of a volume. It says what to keep
outside the cluster, which backups to take, which recovery fits which
loss, and how to check the result. Read it and practise it before you
need it. Field details are in [configuration.md](../configuration.md),
installation and storages in [deployment.md](../deployment.md).

## Before you begin

- kbo is installed, a BackupStorage is `Ready` and backups complete
  (`kubectl get kbo`).
- You have the `kbo` binary of the same release on a workstation
  outside the cluster ([CLI reference](../reference/cli.md)).
- The examples use an S3 storage named `s3` (bucket `backups`, prefix
  `clusters/production`, credentials in the Secret `s3-credentials`,
  age keys in the Secret `kbo-age`), a schedule `hourly`, and an
  application in the namespace `shop` with the claim `data`.

## Prepare

### 1. Keep the storage outside the cluster

A backup helps only if it outlives the cluster.

- Use an S3 bucket or an NFS export that neither runs on the cluster's
  nodes nor depends on its storage system, preferably at another site.
  A `pvc` storage is a volume of the cluster itself: it is lost with
  the cluster unless its volume lives elsewhere.
- Give each cluster its own `prefix` and credentials limited to it.
- Turn on the storage's versioning or object lock where it has them,
  so that deleted or overwritten backups can be brought back
  ([security.md](../security.md#hardening-checklist)).

### 2. Keep the keys outside the cluster

A backup of every namespace holds the Secrets of the operator
namespace, but you need some of them to read any backup at all. Keep
copies of these in a password manager, a vault or offline media:

| Item | Where it lives | Needed for |
|---|---|---|
| Storage credentials, or the means to issue new ones | Secret `s3-credentials` | Reading the storage from a new cluster or a workstation |
| The age identities and an offline recovery key | Secret `kbo-age` | Reading an encrypted storage at all ([encryption](encryption.md)) |
| Endpoint, bucket or export, `prefix`, CA bundle | The BackupStorage | Finding the backups again |
| kbo version and chart values | `helm get values kbo -n kbo-system` | Installing the same release |
| k3s server token, kubeadm `/etc/kubernetes/pki` | Control-plane nodes | Restoring a datastore snapshot ([backup-contents.md](../backup-contents.md#what-else-could-be-backed-up)) |

Check from time to time, from the workstation, that the copies still
open the storage:

```bash
export AWS_ACCESS_KEY_ID='your-access-key-id' AWS_SECRET_ACCESS_KEY='your-secret-access-key'
flags="--s3-endpoint https://s3.example.com --s3-bucket backups --prefix clusters/production"
kbo storage list $flags --age-identity kbo-recovery.txt
kbo storage verify hourly-20261210080000 $flags --age-identity kbo-recovery.txt --encrypted-only
```

`verify` reads every chunk and ends with
`Backup hourly-20261210080000: all <n> parts verified`.

### 3. Take the right backups

One schedule without filters covers every recovery in this guide: each
run holds the datastore snapshot, every object and the data of every
bound filesystem claim.

```yaml
apiVersion: kbo.kubebench.io/v1alpha1
kind: BackupSchedule
metadata:
  name: hourly
spec:
  schedule: "0 * * * *"
  fullEvery: 24
  retention:
    keepLast: 24
    keepDaily: 7
    keepWeekly: 4
    keepMonthly: 3
  template:
    spec:
      storageRef:
        name: s3
      timeout: 50m
      volumes:
        incremental:
          mode: Auto
```

- The interval is the most data you lose when the cluster goes, plus
  the run time ([RPO and RTO](#rpo-and-rto)). Hourly runs with
  incremental copies keep the stored size low; see
  [schedules and retention](schedules-and-retention.md).
- Keep `timeout` below the interval, so that a stuck run does not skip
  the next one.
- Databases need a consistent copy: hooks or volume snapshots, as in
  [database consistency](database-consistency.md).
- Set up the alerts of the [monitoring guide](monitoring.md): a failed
  run doubles the data at risk until the next one completes.

### 4. Practise

- **The reference drill.** `make e2e-drill` rebuilds a lost cluster on
  k3d from start to end: a database with a writer and freeze hooks, a
  file writer, RBAC, an Ingress and custom resources, a schedule every
  minute with incremental copies to an encrypted S3 storage. It deletes
  the cluster, installs kbo in a new one with the same storage and key,
  imports the backups, restores both namespaces with
  `clusterResources: All`, and checks the rows, the files and every
  object. It needs Docker, k3d, kubectl, Helm, Go, jq and curl, and
  takes about 15 minutes. `make e2e-datastore` runs the k3s datastore
  procedures.
- **Your own drill.** Restore a namespace into another one now and
  then ([deployment.md](../deployment.md#into-another-namespace)),
  run `kbo storage verify` outside the cluster, and rebuild a
  disposable cluster from a `readOnly` storage as in
  [Whole cluster lost](#whole-cluster-lost). Time each step: that is
  your recovery time.

## RPO and RTO

The recovery point (how much data is lost) is at most the interval
between two completed backups plus the run time; each failed run adds
another interval. A volume read live is copied over the run's
duration; hooks or snapshots fix one moment.

The recovery time adds up setting up a cluster and kbo, the import
scan (at once when the storage becomes `Ready`, then every
`syncPeriod`), the restore and the start of the workloads. Measured on
k3d with v0.5.0
([test-campaign-v0.5.md](../dev/test-campaign-v0.5.md),
[scale-test-results.md](../dev/scale-test-results.md)):

| What | Measured |
|---|---|
| Scheduled run: datastore, manifests, a volume of about 77 MiB | 15–20 s ([soak](../dev/scale-test-results.md#task-b-soak)) |
| Scheduled run with a 180 MiB database volume, full or incremental | 16–26 s ([drill](../dev/test-campaign-v0.5.md#disaster-recovery-drill-and-upgrade-test)) |
| Full backup of 309 namespaces, 8 760 objects, 62 volumes, 2.30 GB stored | 141 s with the manifest export of v0.6.0 ([scale](../dev/scale-test-results.md#task-a-scale)) |
| Datastore part, a 51 MB SQLite database | 4 s |
| Lost cluster to ready workloads in the drill: new cluster, install, import, restore of two namespaces | 65 s |
| Restore of the scale test's namespaces: 8 072 objects created, 62 volumes | 405 s |
| Objects alone | about 50 per second (8 072 in about 165 s) |
| A volume of 1.5 million files, from a chain of three copies | 230 s |
| A volume of large and sparse files, 7 GB apparent, 2.5 GB allocated | 28 s |

These are single runs on one host with a local S3 server. Over a real
network, transfer speed and image pulls dominate; measure your own in
a drill.

## Choose the recovery

| What happened | Signs | Recovery |
|---|---|---|
| The cluster is gone or cannot be repaired | Nodes or control plane lost for good | [Whole cluster lost](#whole-cluster-lost) |
| The datastore is lost or damaged, the nodes are fine (k3s, RKE2, kubeadm) | The API server does not start; etcd or SQLite is corrupt; or the whole cluster must go back in time | [Datastore lost](#datastore-lost) |
| A namespace was deleted | `kubectl get namespace shop` says `NotFound` | [Namespace deleted](#namespace-deleted) |
| Some objects were deleted or changed, their namespace is fine | `kubectl -n shop get configmap settings` says `NotFound` | [Objects deleted](#objects-deleted) |
| A volume's files are damaged or deleted, its objects are fine | The application reports bad or missing data | [Volume data damaged](#volume-data-damaged) |

Choose the smallest recovery that fixes the loss. A Restore changes
only what it selects and leaves existing objects alone. A datastore
restore sets every object of the cluster, kbo's included, back to the
moment of the snapshot. A managed control plane has no snapshot: use
the Restore-based recoveries there.

## Whole cluster lost

1. Create the new cluster with the same or a newer Kubernetes version,
   with what the workloads need from it: the StorageClasses (same
   names), CSI drivers, ingress controller. A restore creates objects,
   not the drivers behind them.

2. Install kbo of the same release, or a newer one
   ([deployment.md](../deployment.md#install)).

3. Recreate the Secrets of the operator namespace from your copies:

   ```bash
   kubectl -n kbo-system create secret generic s3-credentials \
     --from-literal=accessKeyId='your-access-key-id' \
     --from-literal=secretAccessKey='your-secret-access-key'
   kubectl -n kbo-system create secret generic kbo-age \
     --from-file=identity=kbo-age.txt \
     --from-file=recipients=kbo-recovery.pub
   ```

4. Create the BackupStorage with the old name, destination, prefix and
   `encryption` settings, read-only (leave out `encryption` for an
   unencrypted storage):

   ```yaml
   apiVersion: kbo.kubebench.io/v1alpha1
   kind: BackupStorage
   metadata:
     name: s3
   spec:
     prefix: clusters/production
     readOnly: true
     s3:
       endpoint: https://s3.example.com
       bucket: backups
       credentialsSecretRef:
         name: s3-credentials
     encryption:
       secretRef:
         name: kbo-age
       readUnencrypted: false
   ```

   ```bash
   kubectl apply -f storage.yaml
   kubectl get backupstorage s3 -o wide      # PHASE Ready, BACKUPS > 0
   ```

   `Unavailable` with `The storage holds encrypted backups (<n> found),
   but this BackupStorage has no key: …` means the `encryption` settings
   are missing: add them with the Secret of step 3.

5. Choose the backup. The first scan imports every complete backup as
   soon as the storage is `Ready`:

   ```bash
   kubectl get backups -l kbo.kubebench.io/imported=true --sort-by=.status.startTime -o wide
   ```

   Take the newest `Completed` one. A `PartiallyFailed` backup is
   restorable, but its message names a part that failed, and
   `status.volumes.items` the claims that are missing from it. Imported
   Backups have `deletionPolicy: Retain`: deleting one never deletes its
   data.

6. Restore everything:

   ```yaml
   apiVersion: kbo.kubebench.io/v1alpha1
   kind: Restore
   metadata:
     name: rebuild
   spec:
     backupRef:
       name: hourly-20261210080000
     manifests:
       clusterResources: All
   ```

   ```bash
   kubectl apply -f rebuild.yaml
   kubectl get restore rebuild -o wide -w
   kubectl wait restore/rebuild --for=condition=Complete --timeout=6h
   ```

   - Every namespace is restored except `kube-system`,
     `kube-public`, `kube-node-lease` and the operator namespace; name
     them in `includedNamespaces` to restore them too. To bring back
     the most important applications first, run one Restore per group
     of namespaces.
   - `clusterResources: All` brings back CustomResourceDefinitions,
     ClusterRoles, StorageClasses and every other cluster-scoped
     object; objects that exist are skipped. It leaves out kbo's own
     objects: the old BackupStorages, BackupSchedules and kbo's
     CustomResourceDefinitions are in the backup, but a Restore brings
     them back only when `includedResources` names them (step 8). A
     schedule restored now would run against the read-only storage and
     fail every run with `BackupStorage s3 is read-only`.
   - Each claim is created empty, filled from the backup, and only then
     are the workloads created.
   - The restore cannot write its reports to a read-only storage. It
     counts a warning for each and says so in its message:
     `manifests: the report could not be written: the storage is read-only`.

7. Check the applications ([Verify](#verify)).

8. Turn backups on again, but only once the old cluster can no longer
   write to the prefix: two clusters writing one prefix collide on
   backup names. If you cannot be sure, give the new cluster a new
   BackupStorage with its own prefix instead.

   ```bash
   kubectl patch backupstorage s3 --type merge -p '{"spec":{"readOnly":false}}'
   ```

   Then restore the schedules from the same backup, naming their type,
   or apply them from your own copies. To bring back one schedule only,
   name it instead: `manifests.includedObjects: [{group:
   kbo.kubebench.io, kind: BackupSchedule, name: hourly}]`.

   ```yaml
   apiVersion: kbo.kubebench.io/v1alpha1
   kind: Restore
   metadata:
     name: rebuild-schedules
   spec:
     backupRef:
       name: hourly-20261210080000
     manifests:
       clusterResources: All
       includedResources: [backupschedules.kbo.kubebench.io]
     volumes:
       enabled: false
   ```

   The first run copies every volume in full: an imported backup is
   never the parent of an incremental copy.

## Datastore lost

For k3s, RKE2 and kubeadm, whose datastore runs in the cluster. The
operator never restores a datastore: an administrator does, on the
control-plane nodes, with the API server stopped. The nodes' own files
(the k3s server token, the kubeadm certificates) must be those of the
cluster that took the snapshot.

1. Choose the backup on the workstation; the API server may be down:

   ```bash
   export AWS_ACCESS_KEY_ID='your-access-key-id' AWS_SECRET_ACCESS_KEY='your-secret-access-key'
   flags="--s3-endpoint https://s3.example.com --s3-bucket backups --prefix clusters/production --age-identity kbo-age.txt"
   kbo storage list $flags
   kbo storage show hourly-20261210080000 $flags
   ```

   The part `etcd` must be `Completed`; its details say `Etcd` or
   `SQLite`. Pick a snapshot from before the damage.

2. Download the snapshot. `download` checks every checksum before it
   writes the file:

   ```bash
   kbo storage download hourly-20261210080000 etcd -o snapshot.db $flags
   # wrote snapshot.db (13.2 MiB, verified)
   ```

3. Restore it with the procedure for your distribution in
   [deployment.md](../deployment.md#restoring-the-datastore): k3s with
   embedded etcd, kubeadm, k3s with SQLite; RKE2 like k3s. Read it to
   the end before you start, and keep a copy of the current datastore.

4. When the API server answers, check `kubectl get kbo`. The Backup
   that took the snapshot was running in it; the operator takes its
   finished status from the storage. Take a new backup.

5. Volume data is not part of the snapshot: the volumes keep their
   current files. If they must go back to the same moment too, restore
   them from the same backup as in
   [Volume data damaged](#volume-data-damaged).

## Namespace deleted

1. Wait until the namespace is gone; objects cannot be created in a
   namespace that is being deleted:

   ```bash
   kubectl wait --for=delete namespace/shop --timeout=10m
   ```

2. Choose the newest backup that holds the namespace:

   ```bash
   kubectl get backups --sort-by=.status.startTime -o wide
   kubectl get backup hourly-20261210080000 -o jsonpath='{.spec.manifests.includedNamespaces}{"\n"}{range .status.volumes.items[?(@.namespace=="shop")]}{.name} {.phase}{"\n"}{end}'
   ```

   An empty first line means every namespace. Only a claim whose copy
   is `Completed` is restored. To list the stored objects, with the
   `$flags` of [Datastore lost](#datastore-lost):

   ```bash
   kbo storage download hourly-20261210080000 manifests -o - $flags | tar -tf - | grep '^namespaces/shop/'
   ```

3. Restore the namespace:

   ```yaml
   apiVersion: kbo.kubebench.io/v1alpha1
   kind: Restore
   metadata:
     name: shop-20261210
   spec:
     backupRef:
       name: hourly-20261210080000
     includedNamespaces: [shop]
   ```

   ```bash
   kubectl apply -f shop-restore.yaml
   kubectl wait restore/shop-20261210 --for=condition=Complete --timeout=1h
   kubectl get restore shop-20261210 -o jsonpath='{.status.manifests}{"\n"}'
   # {"created":11,"phase":"Completed","skipped":1,"stage":"post-volumes"}
   ```

   The Namespace comes back with its labels, then its claims with
   their data, then everything else. `skipped` counts objects that
   existed already, such as the `default` ServiceAccount the cluster
   creates in every new namespace. On a k3d test cluster a namespace
   with 11 objects and two small claims was back in 14 s, its files
   identical.

4. Wait for the workloads:
   `kubectl -n shop rollout status deployment/app`.

`clusterResources: Auto` (the default) also restores the
statically provisioned PersistentVolumes of the claims and the
CustomResourceDefinitions of restored custom resources. A dynamically
provisioned volume is never restored: the claim gets a new one, which
the restore fills.

## Objects deleted

Name the objects in `manifests.includedObjects`; nothing else is
restored, and with `volumes.enabled: false` no volume either. To list
the stored objects, use the MCP tool `list_backup_contents`
(`manifests: true`) or the `kbo storage download` command of
[Namespace deleted](#namespace-deleted).

```yaml
apiVersion: kbo.kubebench.io/v1alpha1
kind: Restore
metadata:
  name: shop-settings-20261210
spec:
  backupRef:
    name: hourly-20261210080000
  manifests:
    includedObjects:
      - {kind: ConfigMap, namespace: shop, name: settings}
      - {group: apps, kind: Deployment, namespace: shop, name: web}
  volumes:
    enabled: false
```

```bash
kubectl wait restore/shop-settings-20261210 --for=condition=Complete --timeout=10m
kubectl get restore shop-settings-20261210 -o jsonpath='{.status.manifests}{"\n"}'
```

An object that still exists is skipped; `existingResourcePolicy:
Update` sets it back to the backed-up version. A named object the
backup does not hold counts as failed (`the backup holds no such
object`) and the Restore ends `PartiallyFailed`. `namespaceMapping`
restores the objects into another namespace, for example to compare
them first.

## Volume data damaged

A Restore writes into a claim only when no pod uses it; one that is in
use fails with `the claim is in use by pod …: stop the workload before
restoring into its volume` and is not touched. `spec.volumes.items`
names the claims to restore, each whole or only some of its paths, so
nothing else of the namespace is touched
([configuration.md](../configuration.md#selective-restores)).

1. Find the newest backup from before the damage whose copy of the
   claim is `Completed`:

   ```bash
   kubectl get backups --sort-by=.status.startTime \
     -o jsonpath='{range .items[*]}{.metadata.name}{" "}{.status.phase}{" "}{range .status.volumes.items[?(@.namespace=="shop")]}{.name}={.phase} {end}{"\n"}{end}'
   ```

   To see which files the copy holds, list them with the MCP tool
   `list_backup_contents` (`volume: shop/data`, `pathPrefix`), or
   download the copy, merged with its chain (`$flags` as in
   [Datastore lost](#datastore-lost)) and list the archive; paths are
   relative to the volume's root:

   ```bash
   kbo storage download hourly-20261210080000 volume/shop/data -o data.tar $flags
   tar -tvf data.tar orders/
   ```

2. **A few files: compare first.** Restore them into another claim of
   the namespace (it must exist and no pod may use it), below a
   directory, and look at them before you touch the live volume:

   ```yaml
   apiVersion: kbo.kubebench.io/v1alpha1
   kind: Restore
   metadata:
     name: shop-orders-compare
   spec:
     backupRef:
       name: hourly-20261210080000
     manifests:
       enabled: false
     volumes:
       items:
         - namespace: shop
           claim: data
           paths: [orders/2026-12.db, conf/app.conf]
           targetClaim: scratch
           targetPath: from-backup
   ```

   ```bash
   kubectl wait restore/shop-orders-compare --for=condition=Complete --timeout=30m
   kubectl get restore shop-orders-compare -o jsonpath='{.status.volumes.items[0]}'
   ```

   A path the backup does not hold (also one deleted before an
   incremental copy of the chain) fails the item before anything is
   written: `the backup holds nothing at "<path>"`.

3. Stop the workload and wait for its pods to end:

   ```bash
   kubectl -n shop scale deployment app --replicas=0
   kubectl -n shop wait --for=delete pod -l app=app --timeout=5m
   ```

4. **A few files: in place.** Restore just those paths into the claim.
   With `overwrite` they replace the damaged ones; every other file of
   the volume stays as it is, with its inode and time. Without
   `overwrite` only missing files come back and existing ones are
   counted in `skippedFiles`.

   ```yaml
   apiVersion: kbo.kubebench.io/v1alpha1
   kind: Restore
   metadata:
     name: shop-orders-20261210
   spec:
     backupRef:
       name: hourly-20261210080000
     manifests:
       enabled: false
     volumes:
       overwrite: true
       items:
         - namespace: shop
           claim: data
           paths: [orders/2026-12.db, conf/app.conf]
   ```

   **The whole volume**, in one of two ways.

   **Exactly as in the backup.** Delete the claim and let the restore
   create it again and fill it. With the reclaim policy `Delete` the
   old volume goes with the claim: copy out first what you want to
   keep.

   ```bash
   kubectl -n shop delete pvc data --wait=true
   ```

   ```yaml
   apiVersion: kbo.kubebench.io/v1alpha1
   kind: Restore
   metadata:
     name: shop-data-20261210
   spec:
     backupRef:
       name: hourly-20261210080000
     includedNamespaces: [shop]
     manifests:
       includedResources: [persistentvolumeclaims]
   ```

   Other claims of the namespace exist and are left alone: skipped
   when they hold files, failed when a pod uses them. Name the claim
   in `volumes.items` (`- {namespace: shop, claim: data}`) to try no
   other.

   **Over the current files.** Keep the claim and write the backup's
   files over it. Files with the same path are replaced; files created
   after the backup stay.

   ```yaml
   apiVersion: kbo.kubebench.io/v1alpha1
   kind: Restore
   metadata:
     name: shop-files-20261210
   spec:
     backupRef:
       name: hourly-20261210080000
     manifests:
       enabled: false
     volumes:
       overwrite: true
       items:
         - {namespace: shop, claim: data}
   ```

5. Start the workload again:

   ```bash
   kubectl -n shop scale deployment app --replicas=1
   ```

## Verify

After any restore:

- `kubectl get restore <restore> -o wide` shows `Completed`. For
  `PartiallyFailed`, list what failed:

  ```bash
  kubectl get restore <restore> -o jsonpath='{.status.manifests}{"\n"}{range .status.volumes.items[*]}{.namespace}/{.name} {.phase} {.message}{"\n"}{end}'
  ```

  The outcome of every object is in the storage, failures first, in
  `restores/<restore>/report-<stage>.json` (not on a read-only
  storage).
- `kubectl get all,pvc -A -l kbo.kubebench.io/restore=<restore>` lists
  what the restore created or updated.
- The workloads are ready, and the application's own checks pass: row
  counts, an integrity check of the database, a test request.
- A new backup completes, and the alerts of the
  [monitoring guide](monitoring.md) are quiet.

## Limits and pitfalls

- **Without the keys, nothing.** Lost storage credentials or age
  identities make every backup unreadable; the copies inside the
  backups do not help.
- The operator namespace and the system namespaces are not restored
  unless `includedNamespaces` names them. Recreate the operator's
  Secrets by hand.
- kbo's own BackupStorages, BackupSchedules and CustomResourceDefinitions
  come back only when `includedResources` names their type
  (`backupschedules.kbo.kubebench.io`) or `includedObjects` names the
  object itself; `*.kbo.kubebench.io` does not name them. Before 0.6.2,
  `clusterResources: All` restored them too.
- Only one cluster may write to a prefix. A run whose name exists in
  the storage fails with `a backup named <backup> already exists in
  the storage; nothing was written`.
- Imported Backups belong to no schedule: this cluster's retention
  never prunes them. When the cluster that took them deletes them (its
  retention, a `ttl`), the next scan removes their objects here. A
  deleted one is imported again at the next scan, because its
  data stays. To be rid of them, delete the read-only BackupStorage
  (its Backup objects go with it), or delete `backups/<backup>/` in the
  storage itself.
- A claim whose copy failed in the chosen backup is not restored. Take
  it from an earlier backup with a second Restore.
- A transfer that breaks off (the storage or its gateway restarts) is
  not resumed: that claim fails and holds part of the backup. Run a new
  Restore with `volumes.overwrite: true`, or delete and create the claim
  first.
- Restoring into another Kubernetes version is not part of the tests;
  objects whose API version the cluster no longer serves are sent in
  one it serves, with a warning.
- The RKE2 datastore procedure and kubeadm with several etcd members
  are not covered by a test; the k3s ones are (`make e2e-datastore`),
  and so is kubeadm on a single control-plane node (`make e2e-kubeadm`,
  on kind).
- A restore applies what the storage holds with `cluster-admin`
  rights: restore only from storages whose writers you trust
  ([security.md](../security.md#storage-credentials-and-transport)).
- Data written after the chosen backup is lost.

## Related

- [Monitoring](monitoring.md): know when backups fail or get old.
- [Schedules and retention](schedules-and-retention.md): intervals,
  retention and incremental chains.
- [Encrypt a storage](encryption.md): keys and the offline recovery key.
- [Consistent database backups](database-consistency.md): restorable
  databases.
- [Migrate applications to another cluster](migrate-cluster.md): the
  same import and restore for a planned move.
- [Troubleshooting](../troubleshooting.md#restores): restores that wait
  or fail.
- Reference: [disaster recovery](../deployment.md#disaster-recovery)
  and [restoring the datastore](../deployment.md#restoring-the-datastore)
  in deployment.md;
  [beyond the backups](../backup-contents.md#what-else-could-be-backed-up);
  [CLI reference](../reference/cli.md).
