# Concepts

This page is the mental model of kbo: the resources an administrator
creates, the pods the operator runs for them, and what ends up in a
storage. Each section links to the reference for the details. To see the
model at work first, follow [Getting started](getting-started.md).

## The four kinds

kbo is driven by four custom resources of the API group
`kbo.kubebench.io/v1alpha1`. All four are **cluster-scoped** and belong
to the category `kbo`, so `kubectl get kbo` lists every one of them.

| Kind | Short name | What it is |
|---|---|---|
| BackupStorage | `kbst` | A destination: an S3-compatible bucket, an Azure Blob Storage container, a Google Cloud Storage bucket, a directory of an SFTP server, an NFS export or a PersistentVolumeClaim, with an optional `prefix` |
| Backup | `kbb` | One backup run into one storage; its spec cannot be changed after it was created |
| BackupSchedule | `kbs` | A cron schedule that creates Backups from a template, and the retention that deletes old ones |
| Restore | `kbr` | One restore run from one Backup; its spec cannot be changed either |

They are cluster-scoped because a backup reads every namespace and a
restore can create any object: creating them is a right for cluster
administrators ([who can do what](security.md#who-can-do-what)). The
Secrets and claims they name (credentials, keys, the claim of a `pvc`
storage) are read from the **operator namespace**, the namespace kbo is
installed in (`kbo-system` in the chart and the manifests).

Every field and default:
[configuration.md](configuration.md#custom-resources).

## What runs in the cluster

kbo is one binary, `kbo`, in one image. In the cluster it runs three
kinds of pods; together they are **the operator**.

- The **manager**, the Deployment `kbo` in the operator namespace, runs
  one controller per kind. It plans every run, creates the other pods,
  runs the hooks and writes the status of every object.
- A **storage gateway** per BackupStorage, the Deployment and Service
  `kbo-gateway-<storage>` in the operator namespace. It is the only pod
  that holds the storage's credentials or mounts it. Every destination
  looks the same to the rest of kbo: objects under keys, written whole or
  not at all. Object storages (S3, Azure, GCS) commit an upload only
  when it is complete; file destinations (SFTP, NFS, a claim) write a
  temporary file and rename it. The storage is `Ready` while the
  gateway's probe can write, read back and delete a small object (a
  read-only storage is only listed).
- **Agents**, Jobs that each do one piece of a run and end:

| Agent | Runs in | Does |
|---|---|---|
| `etcd` | the operator namespace, on a control-plane node (any node for an external etcd) | copies the datastore |
| `manifests` | the operator namespace | exports the objects |
| `volume-backup` | the claim's namespace | archives one claim |
| `volume-restore` | the claim's namespace | fills one claim |
| `manifests-restore` | the operator namespace | applies the objects |

An agent's Job is named `kbo-<agent>-<hash>`, carries the labels
`app.kubernetes.io/managed-by: kbo` and
`app.kubernetes.io/component: <agent>`, and is owned by its Backup or
Restore. The agent reports its result in its pod's termination message;
the Job retries a failed pod once. When the run ends, the Jobs that
succeeded are deleted; a failed one stays for a day, so that its logs
can be read.

### Tokens

Agents and the manager reach a storage only through its gateway, over
TLS 1.3, with a token the manager signs. A token is valid for one
**prefix** (a directory of the storage), one **access level** and a
limited time:

| Access | Allows | Given to |
|---|---|---|
| `r` | reading and listing | a restore agent, for what it reads; the agent of an incremental copy, for its parent's copy |
| `w` | writing only | the manifests-restore agent, for its report |
| `a` | everything, deletion included | a backup agent, for its own directory, valid for the run's `timeout` plus one hour; the manager, without a prefix, for 10 minutes |

A token cannot be revoked; it expires. No agent ever holds a storage
credential. Details:
[the gateway and its tokens](security.md#the-gateway-and-its-tokens).

## The parts of a backup

A Backup has up to three parts. Without filters it takes all three,
cluster-wide; `spec.<part>.enabled: false` turns one off, and filters
(namespaces, resource types, label selectors) narrow the other two.

| Part | Spec and status field | Holds | Restored by |
|---|---|---|---|
| Datastore | `etcd` | An etcd snapshot, or a copy of the SQLite database of a single-server k3s cluster | An administrator, on the control-plane nodes |
| Manifests | `manifests` | Every object that can be listed, custom resources included, as cleaned YAML | A Restore |
| Volumes | `volumes` | The files of every selected claim, one tar archive per claim | A Restore |

- **Datastore.** With `distribution: Auto` kbo finds k3s, RKE2 and
  kubeadm control planes. Where the control plane cannot be reached from
  the cluster (a managed service), the part is `Skipped` with the reason.
  The snapshot is the whole cluster at one moment; the operator never
  restores it
  ([restoring the datastore](deployment.md#restoring-the-datastore)).
- **Manifests.** Cleaning removes the fields the API server and
  controllers fill in (`uid`, `resourceVersion`, `status` and more), so
  that the YAML can be applied again, to this or another cluster. Events,
  nodes, leases and a few more types are never exported, and objects
  that a controller recreates (the Pods of a Deployment) are left out.
- **Volumes.** Every bound claim with `volumeMode: Filesystem` in the
  selected namespaces, of any provisioner, except claims annotated
  `kbo.kubebench.io/exclude: "true"` (or in a namespace annotated so)
  and the claim of a `pvc` storage. The archive is a PAX tar with owners,
  modes, times, hard links and extended attributes. A claim is read
  **live**, next to its workload, or from a **snapshot** (below).

Exactly what each part holds and leaves out:
[backup-contents.md](backup-contents.md).

### Applications

`spec.applications` limits the manifests and volumes parts to up to 16
**applications**. An application is a workload (a Deployment,
StatefulSet, DaemonSet, CronJob or Job) or a Helm release, and stands
for its **closure**: the object and what it needs to run, such as its
ConfigMaps, Secrets, ServiceAccount and RBAC, claims, Services and
routes, autoscalers, disruption budgets and network policies; for a
release, every object of the release and its storage Secrets. The
filters still apply on top of the closures. A missing application fails
the part instead of producing an empty backup. The datastore snapshot
always holds the whole cluster, so an application backup normally sets
`etcd.enabled: false`.

Guide: [back up one application](guides/application-backup.md).
Reference: [applications](configuration.md#applications).

## Phases and conditions

A Backup goes through these phases:

| Phase | Meaning |
|---|---|
| `Pending` | Waits for its storage to be ready; fails when it is not ready within the run's `timeout` |
| `InProgress` | Its agents run |
| `Completed` | Every enabled part succeeded, or was skipped by design |
| `PartiallyFailed` | Stored and restorable, but at least one part or volume failed; the status says which and why |
| `Failed` | Nothing usable was stored; what the run wrote is removed |
| `Deleting` | The object is being deleted: its data is removed first, or it waits for backups that are based on it |

Each part, each volume and each hook has a phase of its own. A part is
`Pending`, `InProgress`, `Completed`, `PartiallyFailed`, `Failed` or
`Skipped` (turned off, or not possible on this cluster; the message says
why). A Restore has the phases of a Backup without `Deleting`; it is
`Pending` until its Backup can be restored and its storage is ready. A
new BackupStorage is `Pending` while its gateway is first created;
after that it is `Ready` or `Unavailable`, with the reason in its
message.

The conditions follow the pattern of a Job:

| Kind | Conditions |
|---|---|
| BackupStorage | `Ready` |
| BackupSchedule | `Ready`, with the reason `Scheduled`, `Suspended` or `InvalidSchedule` |
| Backup, Restore | `Complete` and `Failed` |

`Complete` is true only for the phase `Completed`. `Failed` is true for
both `Failed` and `PartiallyFailed`, and its reason says which. So
`kubectl wait --for=condition=Complete` returns for a run that fully
succeeded; for any other outcome it waits until its own `--timeout`.

## Restores

A Restore brings back objects and volume data from a Backup in phase
`Completed` or `PartiallyFailed`. It runs in three stages, so that
workloads start on restored data:

1. `pre-volumes`: Namespaces, CustomResourceDefinitions, StorageClasses,
   PersistentVolumes and claims;
2. the volume data, into the claims;
3. `post-volumes`: everything else, workloads last.

Its defaults never overwrite anything:

- An object that exists is skipped; `existingResourcePolicy: Update`
  applies the backed-up object over it.
- A volume is filled only when its claim is empty and no pod uses it;
  `volumes.overwrite: true` restores into a claim that holds files.
- `kube-system`, `kube-public`, `kube-node-lease` and the operator
  namespace are restored only when `includedNamespaces` names them.
- Of the cluster-scoped objects, `clusterResources: Auto` restores only
  what the selected namespaces need; `All` restores every one that
  passes the filters.

A Restore can also be **selective**: `manifests.includedObjects` names
single objects, which are restored with what they cannot exist without
(their Namespace, the definition of a custom resource, the volume of a
claim) while the filters still narrow them; `volumes.items` names
claims, each whole or only some `paths`, restored into the claim itself
or another one (`targetClaim`), below a directory (`targetPath`).
Without `overwrite`, files that exist stay as they are; files that were
not selected are never touched. From an incremental chain every path
comes in its newest version, and a deleted path stays deleted. A named
object or path the backup does not hold is reported, never ignored.

`namespaceMapping` restores a namespace under another name. The objects
are applied by the manifests-restore agent, whose ServiceAccount is bound
to `cluster-admin` (chart value `rbac.restore`). Every restored object
carries the label `kbo.kubebench.io/restore: <restore>`, and each stage
writes a report with the outcome of every object to the storage (unless
the storage is read-only).

Reference: [Restore](deployment.md#restore).

## Schedules, retention and expiry

A BackupSchedule creates a Backup from its template at every time of its
cron `schedule`, read in its `timeZone` (UTC by default). Its Backups
are named `<schedule>-<yyyymmddhhmmss>` (the scheduled time in UTC) and
labelled `kbo.kubebench.io/schedule: <schedule>`. They are not owned by
the schedule: deleting a schedule keeps its backups. By default a run is
skipped while the previous one is still in progress
(`concurrencyPolicy: Forbid`).

After every finished Backup the schedule's **retention** deletes the
backups that no keep rule keeps:

- `keepLast`, `keepDaily`, `keepWeekly` and `keepMonthly` count only
  completed backups; a backup is kept when any rule keeps it. With no
  rule set, every completed backup is kept.
- Failed and partially failed backups never count for these rules, so a
  failed run cannot push out a good backup; the newest `keepFailed`
  (default 3) of them are kept for inspection.
- A backup that a kept backup's incremental copy depends on is kept too.

A single Backup can expire on its own with `ttl`. What deleting a Backup
does to its data is its `deletionPolicy`: `Delete` (the default) removes
the data with the object, `Retain` keeps it. Deleting a BackupStorage
deletes the Backup objects that use it, never their data.

Guide: [schedules and retention](guides/schedules-and-retention.md).

## Incremental chains

With `spec.volumes.incremental.mode: Auto`, usually in a schedule's
template, a claim's copy can be **incremental**: it stores only the
files that are new or changed since its **parent**, each changed file
whole, plus a list of the paths that are gone. The parent is the copy of
the same claim (same UID and PersistentVolume) in the newest earlier
backup of the same schedule and storage that completed that copy;
imported backups are never parents. Every copy, full or incremental,
also stores a **file index** of the whole tree.

- A **chain** is a full copy and the incremental copies on top of it;
  `depth` is a copy's place in it (0 for the full copy). The schedule's
  `fullEvery` (default 7) bounds a chain, so a restore reads at most
  `fullEvery` copies.
- A restore, `kbo storage download` and `kbo storage verify` follow the
  chain in the storage and read the newest tree in one pass, checking
  every copy.
- A parent's data stays as long as a Backup based on it exists: its
  deletion waits in phase `Deleting`. Retention keeps the parents of the
  backups it keeps, so `keepLast: N` can hold up to `N + fullEvery - 1`
  backups.
- The default is `mode: Never`, a full copy every time. A one-off
  Backup with `Auto` is based on earlier one-off Backups.

Reference:
[incremental volume copies](deployment.md#incremental-volume-copies).

## Hooks and snapshots

Two features make a volume copy consistent for applications that write
while they run, such as databases.

**Hooks** are shell commands that a pod declares in its annotations:
`kbo.kubebench.io/pre-backup` runs before the first of the pod's claims
is copied or snapshotted, `kbo.kubebench.io/post-backup` after all of
them were captured, also when a copy failed. The manager runs them with
`/bin/sh -c` in the pod's container through `pods/exec`, only in running
pods that use a claim the backup copies. A failed pre-backup hook fails
the pod's volumes, unless `kbo.kubebench.io/hook-on-error: Continue`.
Hooks should do no harm when they run twice.

**Volume snapshots**: with `spec.volumes.snapshot: IfAvailable` (the
default), a claim whose CSI driver can take snapshots (the cluster
serves the VolumeSnapshot API and has a VolumeSnapshotClass for the
driver) is read from a snapshot. kbo creates a VolumeSnapshot of the
claim, restores it into a temporary claim, lets the volume agent read
that claim, and deletes both. Every other claim is read live. A
snapshot holds the files of one instant, like the disk after a power
cut (crash-consistent). With hooks as well, the application is paused
only until its snapshots are ready, not for the whole copy.

Guide: [database consistency](guides/database-consistency.md).
Reference: [application hooks](deployment.md#application-hooks),
[volume snapshots](deployment.md#volume-snapshots).

## Storage layout and format versions

Everything a storage holds is below the BackupStorage's `prefix`:

```text
backups/<backup>/kbo-backup.json                     index, written last
backups/<backup>/etcd/                               datastore snapshot
backups/<backup>/manifests/                          manifest archive
backups/<backup>/volumes/<namespace>/<claim>/        one claim's archive and file index
restores/<restore>/report-<stage>.json               restore reports
```

- Each part is an **artifact**: its data compressed with zstd and cut
  into chunks of at most 1 GiB, each with a SHA-256, and an
  `artifact.json` written after the last chunk that lists them. Every
  read checks the checksums.
- The **index** `kbo-backup.json` is the Backup object as it was when
  the run finished. It is written last: a backup exists for readers once
  its index exists, so a run that broke off never looks complete.
- Every document carries a `formatVersion`. Version 1 is used for
  everything that older readers understand; version 2 only for an
  incremental copy and the index of a backup that has one. kbo 0.6
  reads both and refuses a higher version. Versions before 0.5.0 know
  only version 1: they refuse backups with incremental copies and read
  all others.
- The format is open: zstd, tar, YAML and JSON, readable without kbo
  (`cat data.tar.zst.* | zstd -d | tar -x`).

Reference: [storage format](design.md#3-storage-format).

## Encryption

A BackupStorage with `spec.encryption.secretRef` encrypts everything it
stores. The gateway encrypts every object with age before it is stored
and decrypts it on reading; the keys, in a Secret of the operator
namespace, stay in the gateway pod like the storage credentials. Agents
and the layout do not change: the storage holds the same objects, each
an age file.

- `kbo storage keygen` writes a post-quantum identity; classic X25519
  keys work too, but one storage uses one family.
- More public keys under `recipients` can decrypt everything as well,
  for example a recovery key kept offline.
- `readUnencrypted` (default `true`) still reads objects written before
  encryption was turned on; set it to `false` once every backup is
  encrypted.
- Without an identity nobody can read an encrypted backup, kbo
  included: keep a copy outside the cluster.

Guide: [encryption](guides/encryption.md).

## Import of existing backups

Every `syncPeriod` (default `10m`, `0s` turns it off) the operator lists
the backups in each storage. For each restorable backup that has an
index but no Backup object of its name, it creates one from the index:
labelled `kbo.kubebench.io/imported: "true"`, with
`deletionPolicy: Retain` and no `ttl`, and not part of any schedule.
Backups whose expiry has passed are not imported. The storage's
`status.backups` (the `BACKUPS` column) counts the restorable backups
found at the last scan.

So a cluster sees every backup of the destination and prefix it points
at: a new cluster restores what an old one took
([disaster recovery](guides/disaster-recovery.md)), and a second
cluster restores what the first backs up
([migrate a cluster](guides/migrate-cluster.md)). Deleting an imported
Backup never deletes its data. A storage with `readOnly: true` only
imports and restores; it never writes or deletes.

## Tools around the resources

- The `kbo` command line reads a storage without a cluster
  (`kbo storage list`, `show`, `verify` and `download`) and makes
  encryption keys (`kbo storage keygen`):
  [CLI reference](reference/cli.md).
- `kbo mcp` serves kbo's tools to AI assistants, on an administrator's
  machine or in the cluster as an optional Deployment of the chart:
  [MCP server](mcp.md).
- The KubeBench plugin shows and manages kbo's objects in KubeBench:
  [kubebench-plugin/README.md](../kubebench-plugin/README.md).
- The manager serves metrics, and the chart can add alert rules:
  [monitoring](guides/monitoring.md).

## Glossary

| Term | Meaning |
|---|---|
| Administrator | A person who installs and runs kbo |
| Agent | A Job that does one piece of a backup or restore: `etcd`, `manifests`, `volume-backup`, `volume-restore` or `manifests-restore` |
| Application | A workload or Helm release named in `spec.applications`; the backup stores its closure |
| Artifact | One stored part or claim: zstd chunks with SHA-256 checksums and an `artifact.json` |
| Chain | A full volume copy and the incremental copies based on it |
| Closure | An application's object with everything it needs to run |
| Cleaning | Removing the fields the API server and controllers fill in from exported objects |
| Datastore | The cluster state: etcd, or the SQLite database of a single-server k3s cluster; the `etcd` part of a backup |
| Deletion policy | `Delete` or `Retain`: whether deleting a Backup deletes its data |
| File index | The list of every entry of a copied volume, stored with each copy |
| Format version | The version of the storage layout a document needs; 1 or 2 |
| Gateway | The pod per BackupStorage that alone holds its credentials or mount |
| Hook | A command a pod declares in an annotation, run before or after its volumes are copied |
| Import | Creating Backup objects for backups found in a storage |
| Incremental copy | A volume copy that stores only what changed since its parent |
| Index | `kbo-backup.json`, the last file of a backup; without it the backup does not exist for readers |
| Manager | The Deployment `kbo` that runs the controllers |
| Manifests | The cleaned YAML of the cluster's objects; the second part of a backup |
| Operator | The software: the manager, the gateways and the agents |
| Operator namespace | The namespace kbo is installed in, `kbo-system` by default |
| Parent | The earlier copy an incremental copy is based on |
| Part | One of the datastore, manifests and volumes of a backup |
| Phase | The state of a run, part, volume or hook, in `status.phase` |
| Prefix | The directory below a bucket, container, export, claim or SFTP directory that a BackupStorage uses; also the scope of a token |
| Retention | The keep rules of a schedule |
| Snapshot | A CSI VolumeSnapshot that a claim is read from; also the datastore snapshot |
| Token | A signed permission for one prefix, one access level and a limited time |
| TTL | `spec.ttl`: how long a Backup is kept |
