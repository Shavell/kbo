# Frequently asked questions

Short answers for kbo 0.6.2, with links to the details. Problems and
error messages are in [troubleshooting.md](troubleshooting.md).

## What kbo backs up

### Does kbo back up etcd and PersistentVolumeClaims?

Yes. A Backup has up to three parts: a snapshot of the cluster
datastore (etcd of k3s, RKE2, kubeadm or an external etcd, or the SQLite
database of a single k3s server), every object as cleaned YAML, and the
files of the selected PersistentVolumeClaims as tar archives. Each part
can be turned off. See [backup-contents.md](backup-contents.md).

### What about an external database of k3s, block volumes, emptyDir or hostPath?

- **k3s with an external SQL database**: the datastore part is
  `Skipped` with the reason; back that database up with its own tools.
- **Block volumes** (`volumeMode: Block`): not supported; such a claim
  is `Failed` with `block volumes are not supported`. Exclude it with the
  annotation `kbo.kubebench.io/exclude: "true"`.
- **emptyDir and hostPath volumes in a pod spec**: not copied. kbo copies
  PersistentVolumeClaims only. A claim bound to a `hostPath` or `local`
  PersistentVolume (such as `local-path` volumes) is copied like any
  other claim.

### Can I back up a managed cluster whose control plane I cannot reach?

Yes, without the datastore: with `distribution: Auto` the snapshot is
skipped with a warning, and manifests and volumes are backed up as
usual. Set `spec.etcd.enabled: false` to drop the warning. No managed
cluster is part of the test suite.

### Can I back up one application or one Helm release?

Yes. `spec.applications` takes up to 16 workloads (Deployment,
StatefulSet, DaemonSet, CronJob, Job) or Helm releases; the backup then
holds their objects (ConfigMaps, Secrets, RBAC, Services, claims and so
on) and their volumes. Namespace and label filters work too. See
[the application backup guide](guides/application-backup.md) and
[configuration.md](configuration.md#applications).

### Does a backup contain my Secrets?

Yes: the manifests hold every Secret the manifests agent can read (by
default all of them), and the datastore snapshot holds the whole
cluster state. Whoever can read the storage can read them; protect it,
and consider [encryption](guides/encryption.md).

### What is left out on purpose?

Events, nodes, leases, endpoints, pods that a controller recreates and
the fields the API server fills in. The datastore snapshot holds
everything. The full list is in
[backup-contents.md](backup-contents.md#never-exported).

### Are database backups consistent?

A live copy is file-level and not taken at one instant; a copy from a
CSI VolumeSnapshot is crash-consistent. For a consistent database
backup, let a pre-backup hook dump or freeze the database and a
post-backup hook release it. See
[the database consistency guide](guides/database-consistency.md).

## Storage and format

### Where are backups stored?

In a BackupStorage: an S3-compatible bucket, a container of Azure Blob
Storage, a bucket of Google Cloud Storage, a directory of an SFTP server,
an NFS export or a PersistentVolumeClaim of the operator namespace, below
an optional `prefix`. Each backup is a directory `backups/<backup>/` with
an index, `kbo-backup.json`, written last. The format is the same on
every destination: a backup copied from one to another with the
storage's own tools stays readable. See
[deployment.md](deployment.md#storage).

### Which destination should I pick?

The one you already run and back up. Object storages (S3-compatible,
Azure Blob Storage, Google Cloud Storage) scale without care, keep
nothing of an interrupted upload visible and offer versioning or
retention locks against deletion; SFTP suits a backup server you
already have, needs no extra software in the cluster and is slower over
long distances; NFS and a claim depend on a file system the nodes can
mount. Every one of them can be encrypted with `spec.encryption`.

### Does the SFTP storage check the server's identity?

Always. `spec.sftp.knownHosts` is required and every connection checks
the server's host key against it; there is no option to skip the check.
Pin a key whose fingerprint the server's administrators confirmed: a
key that `ssh-keyscan` printed is only what the server presented at
that moment.

### Can I read backups without kbo?

Yes. The format is zstd-compressed chunks of a tar archive, YAML and
JSON: `cat <name>.zst.* | zstd -d` gives the snapshot file or the tar
archive. The `kbo storage` command reads a storage without a cluster
and checks every checksum on the way
([cli.md](reference/cli.md#kbo-storage)). An encrypted object is an
ordinary age file; `kbo storage --age-identity` decrypts it.

### Is it encrypted? Is it post-quantum?

On request. With `spec.encryption` the storage gateway encrypts every
object with age before it leaves the cluster; the keys stay in the
gateway pod. `kbo storage keygen` writes a hybrid post-quantum key
(ML-KEM-768 with X25519); classic X25519 keys work too. Agents talk to
the gateway over TLS 1.3; the connections to S3, Azure Blob Storage and
Google Cloud Storage use TLS when the endpoint is `https://` (the
default for Azure and GCS); SFTP runs over SSH; NFS has no transport
encryption. See
[the encryption guide](guides/encryption.md).

### How much space do incremental copies save?

With `incremental.mode: Auto` a copy stores only new and changed files
plus a file index of the whole tree. In the disaster-recovery test a full
backup stored 50 to 59 MiB and an incremental one 7 to 10 MiB (the
database volume: 1.7 of 17.4 MiB). Limits: a changed file is stored
whole, and the index of a volume with 1.5 million files costs about
79 MB per copy. `status.volumes.items[].bytesSaved` shows the saving per
claim. See [deployment.md](deployment.md#incremental-volume-copies).

### Can two clusters share one storage?

Yes, with a different `spec.prefix` each. A cluster that uses another
cluster's prefix imports its backups and can restore them; make that
storage `readOnly: true`. Two clusters writing to one prefix collide on
names: a run whose name exists already fails with
`a backup named <backup> already exists in the storage; nothing was written`.

### Can I keep copies of a backup in two places?

kbo writes each Backup to one storage. Run two schedules with
different storages, or replicate the bucket or export with the
storage's own features.

## Restores

### How do I restore into another namespace or another cluster?

Another namespace: a Restore with `namespaceMapping` (`{shop:
shop-copy}`). Another cluster: install kbo there, create a
BackupStorage with the same destination and prefix (`readOnly: true`),
wait for the import, then create a Restore. See
[deployment.md](deployment.md#restore) and
[the migration guide](guides/migrate-cluster.md).

### Can I restore one object or one file?

Yes. `spec.manifests.includedObjects` names objects (`{kind: ConfigMap,
namespace: shop, name: settings}`), and `spec.volumes.items` names a
claim with the `paths` to restore, into the claim itself or another
claim (`targetClaim`) below a directory (`targetPath`), to compare
before overwriting. From an incremental chain each file comes in its
newest version. See
[configuration.md](configuration.md#selective-restores) and
[Disaster recovery](guides/disaster-recovery.md#volume-data-damaged).
The KubeBench plugin's "Restore objects or files…" creates such a
Restore from typed objects or paths.

### Does a restore overwrite what exists?

Not by default. Existing objects are skipped
(`existingResourcePolicy: Skip`; `Update` applies the backed-up object
over them), and a volume is filled only when its claim exists, no pod
uses it and it is empty (`volumes.overwrite: true` allows a volume
that holds files). A restore of some `paths` writes what is missing and
leaves every file that exists as it is, unless `overwrite` is set; files
it was not asked for are never touched.

### Does kbo restore the etcd snapshot?

No. Restoring the datastore replaces the whole cluster state and is done
by an administrator on the control-plane nodes, with the API server
stopped. The procedures are in
[deployment.md](deployment.md#restoring-the-datastore) and
[the disaster recovery guide](guides/disaster-recovery.md). The k3s
procedures and the kubeadm one (a single control-plane node, on kind)
are run by the end-to-end tests; the RKE2 one is not tested.

### Can I restore into a newer Kubernetes version?

The manifests are cleaned so that they apply to another cluster. When
the target cluster no longer serves an object's API version, the
restore sends it in a version the cluster serves and counts a warning;
objects the API server refuses are listed in the restore report.
Restores across Kubernetes versions are not part of the test suite.

### How do I check that a backup can be restored?

`kbo storage verify <backup>` reads every chunk and checks every
checksum, including the whole chain of an incremental copy. Restore
into another namespace or a test cluster now and then: only a restore
proves the backup works for your applications.

## Running kbo

### What runs in my cluster, and with which privileges?

| Pod | Where | Privileges |
|---|---|---|
| manager | operator namespace | non-root; kbo's kinds, Jobs in every namespace, `pods/exec` for hooks |
| gateway, one per storage | operator namespace | non-root; the only pod with the storage credentials or mount |
| datastore agent | operator namespace, control-plane node | user 0 without capabilities, read-only `hostPath`, host network for etcd: needs the `privileged` Pod Security level; for an `External` etcd a non-root `restricted` pod on any node |
| manifests agent | operator namespace | non-root; reads every resource |
| manifests-restore agent | operator namespace | non-root; `cluster-admin` |
| volume agents | the claim's namespace | user 0 with `DAC_OVERRIDE` (more for restores), or the workload's identity |

See [security.md](security.md#what-each-pod-may-do).

### Does kbo need internet access?

No. It opens connections only to the storage you configure (for Google
Cloud Storage also the token endpoint of its service account key), an
external etcd if you use one, and the registry the nodes pull the image
from.
There is no telemetry or update check. In an air-gapped cluster, mirror
`ghcr.io/shavell/kbo` and set `image.repository`
([security.md](security.md#outbound-connections-no-tracking)).

### Which Kubernetes distributions and versions are tested?

kbo needs Kubernetes 1.29 or newer. The end-to-end tests run on k3s
v1.35.5 in k3d, with the SQLite and the embedded etcd datastore,
`local-path` and CSI volumes, an S3-compatible server and an NFS
server, and on kubeadm: a kind v0.33.0 cluster with Kubernetes v1.37.0
(etcd 3.7.0, a static Pod with kubeadm's PKI) and a `local-path`
volume, datastore restore included (`make e2e-kubeadm`). Not tested:
RKE2 on a real cluster (supported by the code), managed control planes,
control planes with several servers or etcd members, block volumes, and
more than one manager replica under load.

### What happens if the operator restarts during a backup?

The run goes on. Agent Jobs keep running, and the new manager (or the
standby replica that takes over the lease `kbo-manager`) reads their
results. A pre-backup hook that was running counts as failed, because
whether it did its work is unknown; with `hook-on-error: Fail` the
claims of that pod fail. A post-backup hook that was running runs
again. If the storage gateway restarts, agents wait up to 3 minutes
for it, but a transfer that broke off is not resumed.

### What happens when a backup run fails?

A part that failed is reported as such. A backup with at least one
usable part is `PartiallyFailed` and can be restored; a `Failed` backup
has nothing usable, and its data is removed. A backup exists for
readers only once its index is written, and the index is written last.

### How do I get told when backups fail?

The manager serves metrics, and the chart can add alerts for failed or
missing backups (each schedule measured by its own interval),
unavailable storages and missing metrics (`prometheusRule.enabled`).
See [the monitoring guide](guides/monitoring.md) and
[configuration.md](configuration.md#metrics).

### How long are backups kept?

As long as the Backup object exists. `spec.ttl` deletes a Backup after
a time, a schedule's `retention` keeps the last N, daily, weekly and
monthly backups, and `deletionPolicy: Retain` keeps the data when the
object is deleted. See
[the schedules and retention guide](guides/schedules-and-retention.md).

### Can I run more than one manager replica?

Yes (`replicaCount`). One replica holds the lease `kbo-manager` and
acts; the others wait and take over when it goes away. Only the replica
that holds the lease serves the `kbo_*` metrics, so scrape every
manager pod, not the Service address
([configuration.md](configuration.md#metrics)).

## Upgrades, removal and tools

### How do I upgrade?

Read the CHANGELOG of every version in between, let running backups
and restores finish, then
`helm upgrade kbo oci://ghcr.io/shavell/charts/kbo --version <new> -n kbo-system --reset-then-reuse-values`
(Helm 3.14 or newer; `--reuse-values` works too), or apply the new
`kbo.yaml`. Backups keep their format. Going back is not supported once
the newer version wrote a format the older cannot read. See
[deployment.md](deployment.md#upgrades).

### How do I uninstall kbo without losing backups?

While the operator still runs, delete the BackupSchedules and Restores,
then the BackupStorages: their Backup objects go, and the data stays.
Then `helm uninstall kbo -n kbo-system`. Do not delete Backup objects
one by one: with `deletionPolicy: Delete` that deletes their data. See
[deployment.md](deployment.md#uninstall).

### Is there a UI?

Yes, a plugin for KubeBench 0.8 or later: it lists storages, backups,
schedules and restores, and, for administrators with write access,
takes a backup, starts a restore (also of single objects or files),
deletes and suspends. Every release
attaches it as `kbo-kubebench-plugin-<version>.tar.gz`
([kubebench-plugin/README.md](../kubebench-plugin/README.md)).

### Can an AI assistant use kbo?

Yes, through `kbo mcp`, a Model Context Protocol server. It is
read-only by default; with `--allow-write` it can also take a backup,
start a restore, suspend a schedule and delete a backup. It runs on your
machine with your kubeconfig, or in the cluster behind a bearer token.
See [mcp.md](mcp.md) and [cli.md](reference/cli.md#kbo-mcp).

### Which license does kbo use?

The GNU General Public License v3.0 only (`GPL-3.0-only`).
Contributions are accepted under the same license with a Developer
Certificate of Origin sign-off ([CONTRIBUTING.md](../CONTRIBUTING.md)).
