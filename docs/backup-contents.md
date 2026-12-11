# What a backup contains

A Backup has up to three parts: the **datastore snapshot**, the
**manifests** and the **volumes**. This page lists exactly what each part
holds, what kbo leaves out and why, and what else a complete recovery
plan may need that kbo does not back up. The rules are those of the
contract ([design.md](design.md) §5.2 to §5.4) and of
`internal/agent/manifests` and `internal/clean`.

## In the storage

```
backups/<backup>/kbo-backup.json                     index: the Backup object at the end of the run
backups/<backup>/etcd/snapshot.db.zst.*              etcd snapshot (state.db.zst.* for SQLite)
backups/<backup>/manifests/manifests.tar.zst.*       tar of YAML files and index.json
backups/<backup>/volumes/<namespace>/<claim>/data.tar.zst.*        one tar per claim
backups/<backup>/volumes/<namespace>/<claim>/files.jsonl.zst.*      file index of the claim's tree
backups/<backup>/volumes/<namespace>/<claim>/deletions.jsonl.zst.*  incremental copies: what is gone
```

Each part has an `artifact.json` with the size and SHA-256 of every chunk
and of the whole data, the kbo version and, for volumes, the first 100
warnings. `kbo storage download` returns the plain data; by hand,
`cat <name>.zst.* | zstd -d` does the same.

## Datastore snapshot

| Cluster | What is stored |
|---|---|
| k3s or RKE2 with embedded etcd, kubeadm, external etcd | The etcd snapshot as the maintenance API streams it, SHA-256 trailer included and verified while it streams; the file that `etcdutl snapshot restore` reads |
| k3s with SQLite (a single server without `--cluster-init`) | A copy of `state.db` made with `VACUUM INTO`, so the write-ahead log is included, and checked with `PRAGMA integrity_check` |
| k3s with an external SQL database | Nothing: the part is `Skipped`, back up that database with its own tools |
| Managed control plane (not reachable from the cluster) | Nothing: the part is `Skipped` with a warning |

The snapshot is the whole cluster state at one moment: every object of
every namespace, including what the manifests leave out. It is restored
by an administrator on the control-plane nodes, never by the operator
([deployment.md](deployment.md#restoring-the-datastore)).

Tested: the SQLite copy and the embedded etcd snapshot of k3s v1.35.5 on
k3d (`make e2e`, `make e2e-datastore`), and the etcd snapshot of kubeadm
on a kind v0.33.0 cluster with Kubernetes v1.37.0 and etcd 3.7.0
(`make e2e-kubeadm`), each read back by its restore procedure; for
kubeadm `etcdutl snapshot status` of the cluster's etcd image reads it
as well.

## Manifests

The manifests agent discovers every resource type that supports `list`
and `get`, in the version the API server prefers, and lists each type
page by page (500 objects per page). Custom resources are included. A
resource type that cannot be listed (an unavailable aggregated API, for
example) is a warning with its name in the status and in `index.json`,
not a failure.

The archive holds one YAML file per object, sorted:

```
cluster/<group>/<resource>/<name>.yaml
namespaces/<namespace>/<group>/<resource>/<name>.yaml
index.json
```

The core group is written `core` (`namespaces/shop/core/configmaps/app.yaml`).
`index.json` is the last entry: one record per object (`group`,
`version`, `kind`, `resource`, `namespace`, `name`, `path`), whether
cleaning was applied, the resource types that failed, and the cluster's
Kubernetes version. A Namespace object is exported only together with
its contents, that is when the namespace filter selects it.

### Applications

With `spec.applications` the manifests and volumes parts hold only the
closures of the applications: a workload with what it needs to run, or
every object of a Helm release with its storage Secrets and the closure
of its workloads ([configuration.md](configuration.md#applications),
[design.md](design.md) §5.6). The rules below still apply to the objects
of a closure, and so do the filters. With `includeClusterResources` a
closure holds the Namespace objects of the namespaces its objects are
in; without, it holds none, and a restore creates these namespaces bare
(without labels or annotations). A closure holds no
CustomResourceDefinition installed from a chart's `crds/` directory:
those carry no Helm annotations. `status.applications` of the Backup says what each
application resolved to.

### Never exported

These resource types describe the running cluster rather than what was
put into it; the cluster rebuilds them, and a copy would be wrong in any
other cluster or at any other time. They are exported only when
`includedResources` names the type itself (`*` does not count):

| Resource types | Why |
|---|---|
| `events` (core and `events.k8s.io`) | history, not state |
| `nodes` | registered by each kubelet |
| `componentstatuses` | health of the control plane, computed on every read; the API server refuses to create them, and a restore leaves them out of older backups too |
| `leases` | leader election and node heartbeats |
| `endpoints`, `endpointslices` | computed from Services and Pods |
| everything of `metrics.k8s.io`, `custom.metrics.k8s.io`, `external.metrics.k8s.io` | measurements |
| `csinodes`, `csistoragecapacities`, `volumeattachments` | maintained by storage drivers and the attach controller |
| `certificatesigningrequests` | one-time requests of this cluster's nodes and users |
| `ipaddresses`, `servicecidrs` | address allocations of this cluster |
| `resourceslices` | published by device drivers |
| kbo's own `backups` and `restores` | a backup is described by its index, not by an object in another backup |

### Objects left out

| Objects | Why |
|---|---|
| Pods, ReplicaSets, Jobs and ControllerRevisions with a controller owner | their owner (a Deployment, StatefulSet, DaemonSet or CronJob) recreates them; restoring both would make two of each |
| the ConfigMap `kube-root-ca.crt` in every namespace | published by the cluster with its own CA |
| APIServices labelled `kube-aggregator.kubernetes.io/automanaged` | created by the API server for its built-in groups |
| FlowSchemas and PriorityLevelConfigurations annotated `apf.kubernetes.io/autoupdate-spec: "true"` | the API server's defaults, kept up to date by itself |
| VolumeSnapshots and claims labelled `app.kubernetes.io/managed-by: kbo` and `app.kubernetes.io/component: volume-snapshot` | kbo reads a volume through them while a backup runs and deletes them afterwards; restored, they would take a snapshot again or wait for one that is gone |

Pods, Jobs and ReplicaSets without a controller owner are exported.

### Cleaning

With `cleanup.enabled` (the default) every object is cleaned so that it
reads like the manifest it was created from and can be applied again, to
the same or another cluster. Cleaning never fails: a field with an
unexpected shape is left as it is. A restore cleans every object again,
whatever the backup did.

| Where | Removed |
|---|---|
| `metadata` | `uid`, `resourceVersion`, `generation`, `creationTimestamp`, `deletionTimestamp`, `deletionGracePeriodSeconds`, `selfLink`, `managedFields`, `ownerReferences`; `generateName` when a name is set; the finalizers `kubernetes.io/pvc-protection`, `kubernetes.io/pv-protection`, `foregroundDeletion` and `orphan` |
| annotations | `kubectl.kubernetes.io/last-applied-configuration`, `deployment.kubernetes.io/revision`, `control-plane.alpha.kubernetes.io/leader`, `pv.kubernetes.io/bind-completed`, `pv.kubernetes.io/bound-by-controller`, `volume.kubernetes.io/selected-node`, `volume.kubernetes.io/storage-provisioner`, `volume.beta.kubernetes.io/storage-provisioner`, and the keys of `cleanup.removeAnnotations` |
| labels | the keys of `cleanup.removeLabels` |
| every object | `status` (unless `cleanup.keepStatus`); `creationTimestamp: null` in nested templates; empty `annotations` and `labels` maps |
| Service | `clusterIP` and `clusterIPs` unless `None`; `healthCheckNodePort`; `ipFamilies` and `ipFamilyPolicy` when both are the single-stack defaults |
| Pod without a controller | `nodeName`; the projected `kube-api-access-*` volume and its mounts; `serviceAccount` (the deprecated twin of `serviceAccountName`); the default tolerations for `not-ready` and `unreachable` with 300 seconds |
| PersistentVolumeClaim | `volumeName` when the claim was provisioned dynamically |
| PersistentVolume | `claimRef.uid` and `claimRef.resourceVersion` |
| Job | `spec.selector` and the template labels `controller-uid` and `batch.kubernetes.io/controller-uid`, unless `manualSelector` |
| Secret of type `kubernetes.io/service-account-token` | `data` and the annotation `kubernetes.io/service-account.uid` (the cluster issues a new token) |
| ServiceAccount | `secrets` (legacy token references) |
| Namespace | `spec.finalizers` |

With `cleanup.enabled: false` objects are stored exactly as the API
returns them.

Secrets are exported with their data. See
[security.md](security.md#secrets-in-backups).

## Volumes

Selected are the bound PersistentVolumeClaims with
`volumeMode: Filesystem` in the selected namespaces that match the label
selector, of any provisioner. Left out:

| Claim | Status |
|---|---|
| annotated `kbo.kubebench.io/exclude: "true"`, or in a namespace annotated so | not listed |
| used by a BackupStorage of type `pvc` | not listed |
| not bound, or being deleted | `Skipped`, with the reason |
| `volumeMode: Block` | `Failed`, with the reason |
| `ReadWriteOncePod`, in use by a pod and read live | `Failed`: it cannot be mounted a second time (a copy from a snapshot does not mount it) |

A failed claim makes the backup `PartiallyFailed`, because the backup
then lacks data its spec asked for; annotate the claim to leave it out on
purpose.

A claim is read in one of two ways, recorded as `method` in its status
item and in its descriptor (`volume.method` of `artifact.json`):

- **Snapshot**: from a temporary claim restored from a CSI VolumeSnapshot
  of the claim, taken at one instant (the default where the claim's CSI
  driver supports it; see
  [deployment.md](deployment.md#volume-snapshots));
- **Live**: from the claim itself, mounted next to the workload on its
  node. A descriptor without `method` was written by a kbo version
  without snapshots and is a live copy.

Either way the archive is a PAX tar of the volume's file tree:

- **Kept**: directories, regular files, symbolic links, hard links (the
  second and later links to one inode become link entries), FIFOs;
  numeric owner and group IDs; the mode with setuid, setgid and sticky
  bits; modification times with nanoseconds; extended attributes as
  `SCHILY.xattr.*` records.
- **Left out**: sockets; device nodes (with a warning); the extended
  attribute `security.selinux` (the target's context applies); the
  top-level `lost+found`; other file systems mounted below the volume.
- **Changing files**: a file that cannot be read is a warning and is left
  out; a file that shrinks while it is read is padded with zeros to the
  size in its header, and one that grows is cut there, each with a
  warning. Warnings do not fail the volume.

A live copy is file-level and not taken at one instant: files written
during the copy may be caught in between, which is what the warnings
about changing files are for. A copy from a snapshot holds the files of
the snapshot's instant and has none of them; it is crash-consistent,
like the volume after a power cut. Applications that need more than that
(a database that keeps data in memory, a live copy of any database)
should write a dump into the volume first, or stop writing while their
volume is copied or snapshotted; a pre-backup and a post-backup hook in
the pod's annotations do that from the backup itself
([deployment.md](deployment.md#application-hooks)).

### Incremental copies

With `spec.volumes.incremental.mode: Auto` a copy can be incremental
(`type: Incremental` in the status item, `volume.incremental` in the
descriptor): its archive holds only the entries that are new or changed
since its parent copy, each complete, and its deletion list the paths that
are gone or changed their type. The tree it stands for is its parent's
tree without the deleted paths, with the archive extracted over it; the
parent may be incremental itself, down to a full copy. Every copy, full or
incremental, has a file index (`files.jsonl.zst`): one JSON line per entry
of the whole tree with its type, mode, owner, size, times, link target,
SHA-256 of a file's contents and the layer of the chain that holds it. A
restore and `kbo storage download` use the index to take each entry from
the right copy; by hand, apply the chain from the full copy on: for each
incremental copy remove the paths of its deletion list, then extract its
archive.

What is stored again: a new file, a changed file (contents, size,
modification time, mode, owner or extended attributes; a file whose change
time or inode differs, or that changed within three seconds before the
previous copy read it, is compared by checksum first), a renamed file under
its new name, a directory whose own attributes changed, a symbolic link
with a new target and every name of a file with several names whose
contents changed. What is not: everything else; the index records it with
the layer that holds it. Descriptors and indexes of incremental copies
have storage format 2, which kbo versions before it refuse.

## What else could be backed up

kbo v0.1 covers the datastore, the objects and the volume data. A
recovery plan may need more; these are candidates and where they stand
today.

| Item | Today |
|---|---|
| Helm release history | Already in the manifests: Helm stores each release as a Secret (type `helm.sh/release.v1`) in the release's namespace, so it is backed up and restored with that namespace |
| CSI volume snapshots | Used to read a volume at one instant, then deleted: the backup holds the files, not the snapshot. A snapshot alone stays in the storage system of the volume and is no backup when that system is lost |
| Container images of the workloads | Not stored: the manifests name the images, and a restore pulls them again. A list of the images in use helps to mirror them in advance, for registries that may change or disappear |
| Node-level files | Not in any backup: on k3s the server token (`/var/lib/rancher/k3s/server/token`) and `/etc/rancher/k3s/registries.yaml`, the encryption configuration of the API server, and on kubeadm `/etc/kubernetes/pki` and the static Pod manifests. Back them up with the node's own tools; the token and the PKI are needed to restore a datastore snapshot |
| Cluster CA and service-account signing keys | Not in the manifests. On k3s with embedded etcd they are also kept in the datastore, encrypted with the server token; on kubeadm they exist only as files in `/etc/kubernetes/pki` (`ca.key`, `sa.key`). Without the same keys, restored tokens and kubeconfigs are not accepted |
| External databases of k3s (MySQL, PostgreSQL) | Not backed up: the datastore part is skipped, and such a database needs its own tools (a dump or the database's backup feature) |
| Object-store buckets used by applications | Not backed up: kbo copies PersistentVolumeClaims only. Data that applications keep in buckets needs the object store's replication or versioning |
| Secrets of an external secret manager | Only references: objects that point at an external secret manager are in the manifests, the secret values stay in that manager and must be backed up there |
