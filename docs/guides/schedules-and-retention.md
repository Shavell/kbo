# Schedules and retention

Use this guide to take backups on a timetable and to keep only the ones
you need: a BackupSchedule creates a Backup from its template at every
scheduled time and deletes the Backups its retention no longer keeps.
It also covers how long a single Backup lives (`ttl`), what happens to
the stored data when a Backup goes (`deletionPolicy`), and incremental
volume copies, which change how many backups retention holds. Every
field is listed in
[configuration.md](../configuration.md#backupschedule); this guide shows
how they work together.

## Before you begin

- kbo is installed and a BackupStorage is `Ready`
  (`kubectl get backupstorage`). The examples use one named `s3`.
- A one-off Backup with the same spec as your template has completed,
  so you know the run works and how long it takes
  ([deployment.md](../deployment.md#first-backup)).

## Write a schedule

1. Pick the time. `spec.schedule` takes five cron fields (minute, hour,
   day of month, month, day of week) or a descriptor: `@hourly`,
   `@daily` (or `@midnight`), `@weekly`, `@monthly`, `@yearly`, and
   `@every <duration>` such as `@every 6h`. `spec.timeZone` is an IANA
   name (`Europe/Istanbul`); without it the schedule runs in UTC. The
   time zone also decides where a day, week and month of the retention
   begin.

2. Write the template. `spec.template.spec` is a Backup spec, exactly
   as in [configuration.md](../configuration.md#backup);
   `spec.template.labels` and `annotations` are added to every Backup.

3. Add the retention and apply:

   ```yaml
   apiVersion: kbo.kubebench.io/v1alpha1
   kind: BackupSchedule
   metadata:
     name: nightly
   spec:
     schedule: "0 2 * * *"
     timeZone: Europe/Istanbul
     retention:
       keepLast: 3
       keepDaily: 7
       keepWeekly: 4
       keepMonthly: 6
       keepFailed: 3
     template:
       labels:
         backup-tier: nightly
       spec:
         storageRef:
           name: s3
         timeout: 2h
   ```

   ```bash
   kubectl apply -f nightly.yaml
   kubectl get backupschedule nightly -o wide
   # NAME      SCHEDULE    SUSPEND   LAST BACKUP   LAST PHASE   LAST SUCCESS   NEXT                   AGE
   # nightly   0 2 * * *                                                      2026-12-09T23:00:00Z   5s
   ```

   `NEXT` is in UTC: 02:00 in Istanbul is 23:00 UTC.

4. Watch the first run. Backups are named
   `<schedule>-<yyyymmddhhmmss>` (the scheduled time in UTC) and
   labelled `kbo.kubebench.io/schedule=<schedule>`:

   ```bash
   kubectl get backups -l kbo.kubebench.io/schedule=nightly -o wide
   kubectl describe backupschedule nightly     # Events: Created, Pruned, SkippedRun, MissedRun
   ```

### Suspend and resume

```bash
kubectl patch backupschedule nightly --type merge -p '{"spec":{"suspend":true}}'
kubectl patch backupschedule nightly --type merge -p '{"spec":{"suspend":false}}'
```

`suspend: true` stops new runs; a running backup continues, and the
retention still prunes. The `Ready` condition has the reason
`Suspended`, `NEXT` is empty and `kbo_schedule_suspended` is 1. When
the schedule is resumed (or the operator starts after being down), the
latest scheduled time that was missed runs at once, one run only. To
skip missed runs that are too late to be useful, set
`startingDeadlineSeconds`: a run more than that many seconds late is
skipped with a `MissedRun` Event.

### Overlapping runs

With `concurrencyPolicy: Forbid` (the default) a scheduled time is
skipped while a backup of the schedule still runs, with a `SkippedRun`
Event. Keep the run time well below the interval, and the template's
`timeout` below it as well. `Allow` starts the run regardless.

### Gentle runs

A schedule that runs during working hours can bound its Backups in the
template ([Limiting a backup's impact](../deployment.md#limiting-a-backups-impact)):

```yaml
  template:
    spec:
      storageRef:
        name: s3
      timeout: 8h
      bandwidth: 20Mi            # all agents of a run together
      priorityClassName: backup-low
      volumes:
        parallelism: 1
        resources:
          limits: {cpu: 500m, memory: 1Gi}
```

A limit makes every run longer: at `20Mi` a run stores about 70 GiB an
hour. Check that the runs still fit in the interval (with `Forbid` a run
that does not is skipped) and in the template's `timeout`. The limit is
per Backup: two schedules that run at the same time use up to the sum
of their limits. Stagger their times, or bound everything that goes to
the storage with its `spec.gateway.bandwidth`.

### Daylight saving time

The schedule is read in its time zone, clock changes included. A time
in the hour the clocks skip does not run that day; one in the hour they
repeat runs twice. For example `30 2 * * *` in `Europe/Berlin` does not
run on 28 March 2027 and runs twice on 25 October 2026. Pick an hour
outside the change, or a time zone without one.

## Retention

The keep rules decide which **completed** backups stay. A backup is
kept when any rule keeps it:

| Rule | Keeps |
|---|---|
| `keepLast: N` | the newest N completed backups |
| `keepDaily: N` | the newest completed backup of each of the newest N days that have one |
| `keepWeekly: N` | the same per ISO week (Monday to Sunday) |
| `keepMonthly: N` | the same per calendar month |
| `keepFailed: N` | the newest N backups that `Failed` or `PartiallyFailed`; default 3, `0` keeps none |

- Backups are ordered by their start time. Days, weeks and months are
  taken in the schedule's `timeZone`, and a day without a backup does
  not use up a place of `keepDaily`.
- `Failed` and `PartiallyFailed` backups never count for the first four
  rules: a failed run cannot push out a good backup. A
  `PartiallyFailed` backup is restorable, but retention treats it as
  failed and keeps it only through `keepFailed`.
- With none of the first four rules set, every completed backup is
  kept; failed ones beyond `keepFailed` are still deleted.
- A backup that a kept or running backup's incremental copy is based
  on stays as well ([Incremental copies](#incremental-copies)).
- Backups that run or are being deleted are never pruned.
- The schedule prunes whenever one of its Backups changes, so in
  practice after every run. Pruning deletes the Backup objects and,
  with `deletionPolicy: Delete`, their data; each deletion is a
  `Pruned` Event on the schedule.
- Only Backups labelled with the schedule's name are pruned. Deleting a
  schedule keeps its Backups; they are then pruned by nothing but their
  `ttl`.

### Example: daily backups

The schedule above, after a successful run every night at 02:00
Istanbul time since 1 May 2026, keeps 14 of the 223 backups on
Wednesday 9 December 2026:

| Backup started (Istanbul) | Kept by |
|---|---|
| 2026-12-03 Thu to 2026-12-09 Wed (7 backups) | `keepDaily: 7`; the newest three also by `keepLast: 3`, 12-09 also by `keepWeekly` and `keepMonthly` |
| 2026-12-06 Sun | also by `keepWeekly` (newest of ISO week 49) |
| 2026-11-30 Mon | `keepMonthly` (newest of November) |
| 2026-11-29 Sun, 2026-11-22 Sun | `keepWeekly` (weeks 48 and 47) |
| 2026-10-31, 2026-09-30, 2026-08-31, 2026-07-31 | `keepMonthly` |

`keepWeekly: 4` and `keepMonthly: 6` each count the current week and
month, so they reach back three weeks and five months.

### Example: failures

With `keepLast: 3` and `keepFailed: 1`, seven runs that succeed (S) or
fail (F) in the order S F S F F S S keep the three newest successes
(runs 3, 6 and 7) and the newest failure (run 5). Runs 1, 2 and 4 are
deleted.

## TTL and deletion policy

These are fields of a Backup, so a schedule sets them in its template.

- `ttl` (for example `720h`) deletes the Backup object once that long
  has passed since it started, with an `Expired` Event; `Expires` in
  `kubectl get backups` shows when. Unset, a Backup never expires. A
  schedule with keep rules seldom needs it; where both are set,
  whichever comes first deletes the backup.
- `deletionPolicy: Delete` (the default) deletes the stored data with
  the object. `Retain` keeps the data in the storage.

`Retain` is for one-off backups you want to keep beyond their object,
for example a backup before a migration with a `ttl`: the object goes
at the end of the `ttl`, the data stays and is not imported again,
because its expiry has passed. Remove it in the storage when you no
longer need it.

Do not use `Retain` in a schedule's template without a `ttl`. The
retention deletes the objects but not the data, and the next scan of
the storage (`syncPeriod`, default `10m`) imports every such backup
again as a Backup labelled `kbo.kubebench.io/imported=true`, which
belongs to no schedule and is never pruned. The storage and the list of
Backups then only grow.

## Incremental copies

A schedule can store each volume incrementally: only the files that
changed since the newest earlier copy of the same claim, with a full
copy at least every `fullEvery` runs. Details are in
[deployment.md](../deployment.md#incremental-volume-copies).

1. Turn it on in the template and bound the chains on the schedule:

   ```yaml
   apiVersion: kbo.kubebench.io/v1alpha1
   kind: BackupSchedule
   metadata:
     name: hourly
   spec:
     schedule: "0 * * * *"
     fullEvery: 24
     retention:
       keepLast: 48
     template:
       spec:
         storageRef:
           name: s3
         volumes:
           incremental:
             mode: Auto
             changeDetection: Metadata
   ```

   - `mode: Auto` copies a claim incrementally when an earlier copy
     can be its parent: the newest completed or partially failed
     Backup of the same schedule in the same storage, not imported,
     whose copy of the same claim (same UID and PersistentVolume)
     completed and has a file index, and whose chain is shorter than
     `fullEvery`. Otherwise, and for the first run, the copy is full.
   - `changeDetection: Metadata` (default) recognizes an unchanged file
     by its size, times, mode, owner, extended attributes and inode,
     and compares a doubtful one by checksum. `Content` compares every
     file by checksum, which reads the whole volume each time; use it
     for workloads that write through shared memory mappings.
   - `fullEvery` (1 to 100, default 7) belongs to the schedule: it is
     written into every Backup as `spec.volumes.incremental.fullEvery`,
     whatever the template says. A chain holds at most `fullEvery`
     copies, the full one included, and a restore reads all of them.

2. Check the chain after a few runs:

   ```bash
   kubectl get backups -l kbo.kubebench.io/schedule=hourly \
     -o custom-columns='NAME:.metadata.name,PHASE:.status.phase,SIZE:.status.size,COPIES:.status.volumes.items[*].type,PARENT:.status.volumes.items[*].parent'
   ```

### How chains change retention

Retention keeps the parents of every backup it keeps, up to the full
copy. With `keepLast: N` a schedule holds up to
`N + fullEvery - 1` backups: when the oldest kept backup is the last
copy of a chain, all `fullEvery - 1` copies before it stay too. A
chain is deleted whole once no kept backup needs it.

A schedule every minute with `fullEvery: 3` and `keepLast: 2`, tried on
a k3d cluster, held:

| After run | Copy | Backups held |
|---|---|---|
| 1 | full | 1 |
| 2 | incremental, depth 1 | 2 |
| 3 | incremental, depth 2 | 3: `keepLast` keeps runs 2 and 3, run 1 is their parent |
| 4 | full | 4 = `2 + 3 - 1`: runs 3 and 4 kept, runs 1 and 2 their chain |
| 5 | incremental, depth 1 | 2: runs 4 and 5; the first chain was deleted whole |

### Storage cost

Every run stores its full copies, its incremental copies, the manifests
and the datastore snapshot (which is always whole). Measured per run in
the soak test of v0.5.0 (a volume of about 77 MiB, mostly small files
and a 50 MiB file, plus manifests and the datastore,
[scale-test-results.md](../dev/scale-test-results.md#task-b-soak)): a
run with a full copy stored about 79 MiB, one with an incremental copy
about 4.6 MiB, and 54.6 MiB when the 50 MiB file had changed. Computed
from those sizes, for runs in which the large file did not change, a
schedule with `keepLast: 3` holds:

| `fullEvery` | Backups held | Stored |
|---|---|---|
| 1 (every copy full) | 3 | 237 MiB |
| 5 (the soak test) | 3 to 7 | 88 to 181 MiB, depending on where the newest run is in its chain |

The soak test never held more than 7 Backups in 151 runs. In the
disaster-recovery drill (`fullEvery: 3`, `keepLast: 4`; a 180 MiB
database), a run with full copies stored 49.6 to 58.6 MiB and one with
incremental copies 7.1 to 9.9 MiB
([test-campaign-v0.5.md](../dev/test-campaign-v0.5.md#disaster-recovery-drill-and-upgrade-test)).

What an incremental copy cannot save:

- A changed file is stored whole: 1 MiB changed inside a 2 GiB file
  stored 2.15 GB again.
- Every copy stores the file index of the whole tree: 79 MB per copy
  for a volume of 1.5 million files, even when nothing changed
  ([scale-test-results.md](../dev/scale-test-results.md#task-a-scale)).

## When a parent is deleted

A Backup whose data an incremental copy of another Backup is based on
is not deleted while that Backup exists, whether it goes by
`kubectl delete`, `ttl` or retention. It stays in phase `Deleting`:

```bash
kubectl delete backup hourly-20261209100000 --wait=false
kubectl get backup hourly-20261209100000 -o wide
# NAME                    STORAGE   PHASE      ...   MESSAGE
# hourly-20261209100000   s3        Deleting   ...   incremental volume copies of Backup hourly-20261209110000 are based on this backup's data; it is deleted when they are gone
```

A `DeletionWaits` Event says the same: of type `Normal` when every
dependent is being deleted as well (as when retention deletes a whole
chain), `Warning` otherwise. The deletion goes on by itself when the
last dependent is gone. To get rid of a chain at once, delete its
newest Backup first, or all of them: children never wait for their
parents.

The annotation `kbo.kubebench.io/skip-data-deletion: "true"` deletes a
Backup object without deleting its data, for example when its storage
is gone for good and the deletion would otherwise wait for it:

```bash
kubectl annotate backup nightly-20261101020000 kbo.kubebench.io/skip-data-deletion=true
kubectl delete backup nightly-20261101020000
```

- It does not skip the wait for dependents: delete those first.
- A dependent deleted this way no longer holds its parents back, so its
  kept data cannot be restored once a parent is deleted.
- When the BackupStorage object itself is deleted, or is `readOnly`,
  the data is never deleted and the annotation is not needed.

## Verify

- `kubectl get backupschedule -o wide`: `LAST PHASE` is `Completed`,
  `LAST SUCCESS` is recent and `NEXT` is set (empty when suspended).
- `kubectl get backups -l kbo.kubebench.io/schedule=<schedule>`: the
  number of Backups stays within what the rules allow (with chains,
  `keepLast + fullEvery - 1`).
- `kubectl describe backupschedule <schedule>` shows `Created` and
  `Pruned` Events and no `SkippedRun` or `MissedRun`.
- A restore of the newest backup and of an older one works; for an
  incremental copy, `kbo storage verify <backup> …` reads the whole
  chain.

## Limits and pitfalls

- A schedule name has at most 48 characters, because its Backups add
  15.
- The retention counts only Backups of the schedule. Backups imported
  from a storage (after a rebuild, or `Retain` data, see above) have no
  schedule label and are never pruned.
- `keepFailed` applies even without keep rules; set it to `0` only if
  you never need to look at a failed run.
- A `PartiallyFailed` run is restorable, but it never counts for
  `keepLast` and the other keep rules. With frequent partial failures,
  the newest restorable backup may be one that only `keepFailed`
  keeps.
- With incremental copies, plan the storage for
  `keepLast + fullEvery - 1` backups, not `keepLast`.
- Do not go back to an older kbo once backups have incremental copies:
  it cannot read them, and its retention does not know the chains
  ([deployment.md](../deployment.md#incremental-volume-copies)).
- An imported Backup is never used as a parent: after a rebuild the
  first run of a schedule copies every volume in full.
- A template's `bandwidth` stretches every run; a run that reaches its
  `timeout` fails, and with `Forbid` a run that outlasts the interval
  makes the next one be skipped.

## Related

- [Disaster recovery](disaster-recovery.md): the interval and retention
  for the recovery you need.
- [Monitoring](monitoring.md): alerts on failed and missing runs.
- [Encrypt a storage](encryption.md): key rotation depends on old
  backups being pruned.
- [Back up and restore one application](application-backup.md): a
  schedule for one application.
- [Troubleshooting](../troubleshooting.md#schedules-and-retention):
  schedules that do not run, backups that stay.
- Reference: [BackupSchedule](../configuration.md#backupschedule) in
  configuration.md; [schedules and retention](../deployment.md#schedules-and-retention)
  and [incremental volume copies](../deployment.md#incremental-volume-copies)
  in deployment.md.
