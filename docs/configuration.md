# Configuration

Everything about a backup is configured through custom resources of
`kbo.kubebench.io/v1alpha1`. The operator itself is configured through
the flags of `kbo manager`, which the Helm chart sets from its values.
Invalid fields are refused by the API server (CRD schema and CEL rules);
there are no admission webhooks.

All four kinds are cluster-scoped, in the category `kbo`:

| Kind | Short name | Name limit |
|---|---|---|
| `BackupStorage` | `kbst` | a DNS label of at most 40 characters (it names the gateway's Service) |
| `Backup` | `kbb` | 63 characters (it is a label value) |
| `BackupSchedule` | `kbs` | 48 characters (its Backups are `<schedule>-<yyyymmddhhmmss>`) |
| `Restore` | `kbr` | 63 characters |

`kubectl get kbo` lists all of them; `-o wide` adds the phase of each
part and the message.

## Custom resources

Durations are Go durations as Kubernetes writes them (`30m`, `6h`,
`168h`). A Secret or claim that a resource names is read from the
operator namespace (`kbo-system` in the chart and the manifests).

### BackupStorage

Exactly one of `s3`, `nfs`, `pvc`, `azure`, `gcs` and `sftp` is set.

| Field | Default | Meaning |
|---|---|---|
| `spec.s3.endpoint` | required | URL of the S3 API, `http://` or `https://` plus host and optional port, no path (`https://s3.example.com`, `http://objects.storage.svc:9000`); the scheme decides whether TLS is used |
| `spec.s3.bucket` | required | Bucket name, 3 to 63 characters; the bucket must exist |
| `spec.s3.region` | `us-east-1` | Region of the bucket; most S3-compatible servers accept any value |
| `spec.s3.addressingStyle` | `Auto` | `Auto` (virtual-hosted for known public endpoints, path otherwise), `Path` (`https://endpoint/bucket`) or `VirtualHosted` (`https://bucket.endpoint`) |
| `spec.s3.credentialsSecretRef.name` | required | Secret with the keys `accessKeyId` and `secretAccessKey`, and optionally `sessionToken` |
| `spec.s3.caBundleSecretRef` | unset | `name` and `key` of a Secret key with PEM certificates to trust for the endpoint, in addition to the system ones |
| `spec.s3.insecureSkipTLSVerify` | `false` | Do not verify the endpoint's certificate; for tests only |
| `spec.nfs.server` | required | Host name or IP address of the NFS server |
| `spec.nfs.path` | required | Exported directory, starting with `/` |
| `spec.nfs.mountOptions` | `[]` | Mount options, at most 32 (`nfsvers=4.1`; `nfsvers=3,nolock`) |
| `spec.pvc.claimName` | required | A PersistentVolumeClaim of the operator namespace |
| `spec.azure.account` | required | Name of the Azure storage account, 3 to 24 lowercase letters and digits |
| `spec.azure.container` | required | Container name, 3 to 63 characters; the container must exist |
| `spec.azure.endpoint` | `https://<account>.blob.core.windows.net` | URL of the account's Blob service, for another cloud (`https://<account>.blob.core.usgovcloudapi.net`) or an emulator that addresses accounts by path (`http://blob-emulator:10000/<account>`) |
| `spec.azure.credentialsSecretRef.name` | required | Secret with exactly one of the keys `accountKey` (a shared key of the account) and `sasToken` (a shared access signature with the permissions read, add, create, write, delete and list on the container) |
| `spec.gcs.bucket` | required | Google Cloud Storage bucket, 3 to 222 characters; the bucket must exist |
| `spec.gcs.endpoint` | Google's | URL of the JSON API, for a private endpoint or an emulator; `/storage/v1/` is appended when the URL has no path (`http://gcs-emulator:4443`) |
| `spec.gcs.credentialsSecretRef.name` | required | Secret with the key `serviceAccountKey`: the JSON key of a service account. Other credential types are refused |
| `spec.sftp.host` | required | Host name or IP address of the SFTP server |
| `spec.sftp.port` | `22` | Port of its SSH service |
| `spec.sftp.path` | required | Directory that holds the backups, absolute or relative to the login directory (`/upload/backups`); it must exist |
| `spec.sftp.username` | required | User to log in as |
| `spec.sftp.credentialsSecretRef.name` | required | Secret with the key `password`, the key `privateKey` (a private key without a passphrase, OpenSSH or PEM format) or both; the key is tried first |
| `spec.sftp.knownHosts` | required | The server's host keys: lines in the format of an OpenSSH `known_hosts` file (as `ssh-keyscan` prints them; hashed names, wildcards, `[host]:port`, `@cert-authority` and `@revoked` lines) or bare public keys (`ssh-ed25519 AAAA…`), which stand for the server whatever its name. The host key is always checked; there is no way to turn the check off |
| `spec.prefix` | `""` | Path below the bucket, container, export, volume or directory (`clusters/production`): segments of letters, digits, `.`, `_` and `-`, separated by `/`, at most 512 characters. Use one prefix per cluster when clusters share a destination |
| `spec.readOnly` | `false` | Only read: backups found are imported and can be restored; nothing is written or deleted |
| `spec.syncPeriod` | `10m` | How often the storage is scanned for backups to import, and for imported ones whose index is gone (their objects are deleted, never data); `0s` turns the scan off |
| `spec.encryption.readUnencrypted` | `true` | Read objects that are not encrypted (backups from before encryption was turned on). Set `false` once the storage holds only encrypted backups: whoever may write to the storage can make an unencrypted object without any key |
| `spec.encryption.secretRef.name` | unset | A Secret of the operator namespace with the key `identity` (age identities, one per line) and optionally `recipients` (more public keys, one per line); the gateway encrypts every object to all of them ([deployment.md](deployment.md#encryption)) |
| `spec.gateway.resources` | the chart's `gateway.resources` | Resources of the gateway container |
| `spec.gateway.nodeSelector` | unset | Node selector of the gateway pod |
| `spec.gateway.tolerations` | unset | Tolerations of the gateway pod |
| `spec.gateway.runAsUser` | `65532` | User the gateway runs as; it must be allowed to write to an NFS export or volume |
| `spec.gateway.runAsGroup` | `65532` | Group the gateway runs as |
| `spec.gateway.fsGroup` | `runAsGroup` | `fsGroup` of the gateway pod, for volumes that support it |
| `spec.gateway.bandwidth` | unset (no limit) | Bytes per second of object data the gateway receives and sends, all Backups, Restores and readers together, as a quantity (`200Mi`), at least `1Mi`. Listings, deletions and probes are not limited. A change restarts the gateway once no run uses the storage. See [Limiting a backup's impact](deployment.md#limiting-a-backups-impact) |

Status: `phase` (`Pending`, `Ready`, `Unavailable`), `type` (`S3`, `NFS`,
`PVC`, `Azure`, `GCS`, `SFTP`), `target` (`s3://bucket/prefix`,
`nfs://server/path`, `azure://account/container/prefix`,
`gs://bucket/prefix`, `sftp://user@host:22/path/prefix`), `message`,
`gatewayURL`, `lastProbeTime`, `lastSyncTime`, `backups` (complete
backups found at the last scan) and the conditions `Ready` and
`GatewayUpToDate`. The reasons of the condition `Ready` other than
`Ready` say what is wrong with a reference:
`SecretNotFound`, `SecretInvalid`, `ClaimNotFound`, `KnownHostsInvalid`
(`spec.sftp.knownHosts` cannot be read or holds no key for the server),
`GatewayNotReady` and `StorageUnavailable`.

A change of the spec, of a Secret it names or of kbo's version that
changes the gateway's pod restarts the gateway, but not while runs use
the storage: the new pod waits until the storage's Backups and Restores
that have not finished, and its agent Jobs, are done, at the latest for
the longest `spec.timeout` of those runs (6h by default). Meanwhile the
gateway keeps its old settings, `GatewayUpToDate` is `False` with reason
`WaitingForRuns` (otherwise `True`, reason `UpToDate`), and the `message`
of the ready storage says
`A gateway update waits for <n> runs: … It rolls out when no run uses the storage any more, at the latest at <time>`
([troubleshooting.md](troubleshooting.md#a-gateway-update-waits)).

```yaml
apiVersion: kbo.kubebench.io/v1alpha1
kind: BackupStorage
metadata:
  name: s3
spec:
  prefix: clusters/production
  syncPeriod: 30m
  s3:
    endpoint: https://s3.example.com
    bucket: backups
    region: eu-central-1
    addressingStyle: Path
    credentialsSecretRef:
      name: s3-credentials
    caBundleSecretRef:
      name: s3-ca
      key: ca.crt
```

Every destination with a complete example:
[deployment.md](deployment.md#storage). See also:
[Encrypt a storage](guides/encryption.md) for keys, rotation and recovery
keys.

### Backup

The spec cannot be changed after the Backup was created.

| Field | Default | Meaning |
|---|---|---|
| `spec.storageRef.name` | required | The BackupStorage that receives the backup |
| `spec.ttl` | unset (no expiry) | How long the backup is kept, counted from its start; then the Backup object is deleted, and with it the data (see `deletionPolicy`) |
| `spec.timeout` | `6h` | Bound of the whole run; Jobs still running then are stopped and their parts fail |
| `spec.deletionPolicy` | `Delete` | `Delete` removes the stored data with the object; `Retain` keeps it (it is imported again at the next scan, with `Retain`, unless its expiry has passed) |
| `spec.applications` | unset (no limit) | Up to 16 applications; the manifests and volumes parts store only their closures, and the filters below still apply ([Applications](#applications)) |
| `spec.bandwidth` | unset (no limit) | Bytes per second the run's agents send to the storage gateway, all of them together, as a quantity (`50Mi`), at least `64Ki`; it counts stored (compressed) bytes. Each agent gets an equal share when it starts, in the annotation `kbo.kubebench.io/bandwidth` of its Job ([Limiting a backup's impact](deployment.md#limiting-a-backups-impact)) |
| `spec.priorityClassName` | the chart's `agents.priorityClassName` | PriorityClass of the run's agent pods |
| `spec.compression` | `Default` | zstd level of the stored data: `Fastest`, `Default`, `Better` (about twice the CPU time of `Default`) or `Best` (several times more). Every level is read by every kbo version and by `zstd` |
| `spec.etcd.enabled` | `true` | Include the datastore snapshot |
| `spec.etcd.distribution` | `Auto` | `Auto`, `K3s`, `RKE2`, `Kubeadm` or `External`. `Auto` detects k3s and RKE2 by the kubelet version and kubeadm by the etcd static Pod, and skips the snapshot with a warning when none matches (a managed control plane); with any other value a datastore that cannot be reached fails the part |
| `spec.etcd.nodeSelector` | the distribution's control-plane label | Nodes the snapshot pod may run on |
| `spec.etcd.endpoints` | unset | etcd members, at most 16 (`https://10.0.0.10:2379`); required with `External` and refused otherwise |
| `spec.etcd.tlsSecretRef.name` | unset | Secret with `ca.crt`, `tls.crt` and `tls.key` for the endpoints; only with `External` |
| `spec.etcd.resources` | the chart's `agents.resources` | Resources of the snapshot pod |
| `spec.manifests.enabled` | `true` | Include the manifests |
| `spec.manifests.includedNamespaces` | all | Names or `*` patterns (`team-*`), at most 256 |
| `spec.manifests.excludedNamespaces` | none | Names or patterns; an exclusion wins |
| `spec.manifests.includedResources` | all | `<resource>.<group>` (`deployments.apps`), `<resource>` (`secrets`, in any group), `*.<group>` or `*`, at most 256 |
| `spec.manifests.excludedResources` | none | Same notation; an exclusion wins |
| `spec.manifests.labelSelector` | unset | Only objects with matching labels |
| `spec.manifests.includeClusterResources` | `true` | Also export cluster-scoped objects (namespaces, CRDs, ClusterRoles, StorageClasses, PersistentVolumes, …) |
| `spec.manifests.cleanup.enabled` | `true` | Remove the fields the API server and controllers fill in ([backup-contents.md](backup-contents.md#cleaning)) |
| `spec.manifests.cleanup.keepStatus` | `false` | Keep the `status` of every object |
| `spec.manifests.cleanup.removeAnnotations` | `[]` | More annotation keys to remove; an entry ending in `*` is a prefix (`example.com/*`); at most 128 |
| `spec.manifests.cleanup.removeLabels` | `[]` | More label keys to remove, same notation |
| `spec.manifests.resources` | the chart's `agents.resources` | Resources of the export pod |
| `spec.volumes.enabled` | `true` | Include volume data |
| `spec.volumes.includedNamespaces` | all | Namespaces whose claims are copied |
| `spec.volumes.excludedNamespaces` | none | Namespaces whose claims are not copied |
| `spec.volumes.labelSelector` | unset | Only claims with matching labels |
| `spec.volumes.parallelism` | `2` | Volumes copied at the same time, 1 to 32 |
| `spec.volumes.runAs` | `Auto` | `Root`, `Workload`, or `Auto` (`Workload` in namespaces that enforce `restricted`, else `Root`); see [security.md](security.md#volume-agents) |
| `spec.volumes.resources` | the chart's `agents.resources` | Resources of the volume agents |
| `spec.volumes.hooks.enabled` | `true` | Run the pre-backup and post-backup hooks that pods using the selected claims declare ([annotations](#annotations-and-labels), [deployment.md](deployment.md#application-hooks)) |
| `spec.volumes.snapshot` | `IfAvailable` | How a claim is read. `IfAvailable`: from a CSI VolumeSnapshot of the claim where one can be taken, live elsewhere; `Always`: from a snapshot, and a claim that cannot be snapshotted fails; `Never`: live, next to the workload. See [Volume snapshots](deployment.md#volume-snapshots) |
| `spec.volumes.snapshotClassName` | the driver's default | VolumeSnapshotClass of the snapshots; its driver must be the claim's. Unset picks, per claim, the class of the claim's CSI driver annotated `snapshot.storage.kubernetes.io/is-default-class: "true"`, else the first by name |
| `spec.volumes.incremental.mode` | `Never` | `Never` copies every volume in full. `Auto` stores only what changed since the newest earlier copy of the same claim in the same storage (same schedule, same claim UID and PersistentVolume); see [Incremental volume copies](deployment.md#incremental-volume-copies) |
| `spec.volumes.incremental.changeDetection` | `Metadata` | `Metadata`: a file whose size, times, mode, owner, extended attributes and inode match is unchanged; one whose change time or inode differs is compared by checksum. `Content`: every file is compared by checksum (reads the whole volume) |
| `spec.volumes.incremental.fullEvery` | `7` | A volume is copied in full when its newest copy is the `fullEvery - 1`th incremental one, so a restore reads at most `fullEvery` copies, 1 to 100. A schedule sets it from its `spec.fullEvery` |

A resource type that is never exported by default (events, nodes, leases
and the others in [backup-contents.md](backup-contents.md#never-exported))
is exported only when `includedResources` names it explicitly; `*` does
not count.

Status: `phase` (`Pending`, `InProgress`, `Completed`, `PartiallyFailed`,
`Failed`, `Deleting`), `message`, `startTime`, `completionTime`,
`expiresAt`, `path`, `storedBytes`, `size`, `warnings`, `formatVersion`,
`version` (of kbo), `applications` (one entry per entry of
`spec.applications`: `application`, `objects` stored per kind, `claims`
planned), `cluster` (`uid` of `kube-system`,
`kubernetesVersion`, `distribution`: `k3s`, `rke2` or `kubeadm` when
detected), `etcd`, `manifests` and `volumes`
with the phase (`Pending`, `InProgress`, `Completed`, `PartiallyFailed`,
`Failed`, `Skipped`), counters and sizes of each part and each claim (with
`method`, `Snapshot` or `Live`, once its copy started; `claimUID` and
`volumeName`; `type`, `Full` or `Incremental`; for an incremental copy its
`parent` Backup, its `depth` in the chain and `bytesSaved`, the file
contents not stored again; its `files` and `bytes` count only the new and
changed entries it stored),
`volumes.hooks` with the hooks of every pod that uses a selected claim
(`namespace`, `pod`, `uid`, `container`, `claims`, `timeout`, `onError`,
and `preBackup` and `postBackup` with `phase` — `Pending`, `Running`,
`Succeeded`, `Failed` or `Skipped` — `exitCode`, `startTime`,
`completionTime` and a `message` with the end of a failed hook's
output), and the conditions `Complete` and `Failed`.

```yaml
apiVersion: kbo.kubebench.io/v1alpha1
kind: Backup
metadata:
  name: shop-before-upgrade
spec:
  storageRef:
    name: s3
  ttl: 720h
  etcd:
    enabled: false
  manifests:
    includedNamespaces: [shop]
    includeClusterResources: false
  volumes:
    includedNamespaces: [shop]
    runAs: Workload
```

#### Applications

An entry of `spec.applications` is either a workload or a Helm release:

| Field | Meaning |
|---|---|
| `kind`, `namespace`, `name` | A workload: `kind` is `Deployment`, `StatefulSet`, `DaemonSet`, `CronJob` or `Job` |
| `helmRelease.namespace`, `helmRelease.name` | A Helm release: the namespace it was installed in and its name; then `kind`, `namespace` and `name` are not set |

The closure of a workload is the object, the ConfigMaps and Secrets its
pods use (volumes, projected volumes, `envFrom`, `env` references and
`imagePullSecrets`, of every container, init and ephemeral ones
included; a CronJob's job template), its ServiceAccount with that
account's `imagePullSecrets`, the Roles and RoleBindings of any namespace
bound to the account, the claims it mounts (for a StatefulSet also the
existing claims of its `volumeClaimTemplates`), the Services that select
its pods with the Ingresses and HTTPRoutes routing to them, and the
HorizontalPodAutoscalers, PodDisruptionBudgets and NetworkPolicies that
target it. With `includeClusterResources` also the ClusterRoles and
ClusterRoleBindings bound to its account, the PersistentVolumes of its
claims, its PriorityClass and RuntimeClass, and the Namespace objects of
every namespace the closure has objects in (with their labels, such as
the Pod Security level). Pods, ReplicaSets, Endpoints, EndpointSlices
and Events never are, nor the roles and bindings the API server makes
itself (`cluster-admin`, `edit`, `view`, `system:*`, labelled
`kubernetes.io/bootstrapping: rbac-defaults`) or the reserved `system-`
PriorityClasses: every application shares them.

The closure of a Helm release is every object annotated
`meta.helm.sh/release-name: <name>` and
`meta.helm.sh/release-namespace: <namespace>`, in any namespace
(cluster-scoped ones with `includeClusterResources`), the release's
storage Secrets (type `helm.sh/release.v1`, labels `owner=helm` and
`name=<release>`, every revision), and the closure of each workload of
the release. CustomResourceDefinitions that a chart installs from its
`crds/` directory carry no Helm annotations and are not part of it:
back them up with a second Backup that includes
`customresourcedefinitions.apiextensions.k8s.io`, or keep the chart.

How applications combine with the filters: the backup stores the
objects that are **both** in the union of the closures **and** selected
by the filters of their part. `spec.manifests` filters (namespaces,
resource types, label selector, `includeClusterResources`) decide which
objects of the closures are exported; `spec.volumes` filters (namespaces,
label selector, the `kbo.kubebench.io/exclude` annotation) decide which
claims of the closures are copied. The closures themselves are computed
without the filters: excluding `deployments.apps` still exports the
ConfigMaps of the Deployment, only not the Deployment.
`spec.etcd` is not affected: an application backup normally sets
`etcd.enabled: false`, because a datastore snapshot always holds the
whole cluster.

A missing application (a workload that does not exist, a release with no
storage Secret and no annotated object) fails the parts with a message
that names it, and so does a selection the filters leave empty; nothing
is backed up silently empty.

```yaml
apiVersion: kbo.kubebench.io/v1alpha1
kind: Backup
metadata:
  name: shop-release
spec:
  storageRef:
    name: s3
  etcd:
    enabled: false
  applications:
    - helmRelease: {namespace: shop, name: shop}
    - {kind: StatefulSet, namespace: db, name: postgres}
```

See also: [Back up and restore one application](guides/application-backup.md).

### BackupSchedule

| Field | Default | Meaning |
|---|---|---|
| `spec.schedule` | required | Cron with five fields (minute, hour, day of month, month, day of week) or a descriptor (`@daily`, `@hourly`, `@every 6h`) |
| `spec.timeZone` | UTC | IANA time zone the schedule and the retention's days, weeks and months are read in (`Europe/Istanbul`) |
| `spec.suspend` | `false` | Stop new runs; running backups continue |
| `spec.concurrencyPolicy` | `Forbid` | `Forbid` skips a run while a backup of the schedule is in progress; `Allow` starts it regardless |
| `spec.startingDeadlineSeconds` | unset | How late a missed run may still start; unset means a missed run always starts once |
| `spec.template.labels`, `spec.template.annotations` | unset | Added to every Backup of the schedule |
| `spec.template.spec` | required | A Backup spec, with its limits (`bandwidth`, `priorityClassName`, `compression`, the `resources` of each part) |
| `spec.retention.keepLast` | unset | Keep the newest N completed backups |
| `spec.retention.keepDaily` | unset | Keep the newest backup of each of the last N days that have one |
| `spec.retention.keepWeekly` | unset | The same per ISO week |
| `spec.retention.keepMonthly` | unset | The same per month |
| `spec.retention.keepFailed` | `3` | Keep the newest N failed or partially failed backups; `0` keeps none |
| `spec.fullEvery` | `7` | Longest chain of incremental volume copies (template `volumes.incremental.mode: Auto`): a volume is copied in full at least every `fullEvery` backups that copy it. Written into every Backup as `spec.volumes.incremental.fullEvery` |

A completed backup is kept when any keep rule keeps it. With no keep rule
set, every completed backup is kept. Failed and partially failed backups
never count for the keep rules. A backup that a kept or running backup's
incremental volume copy depends on (its `parent`, and that one's) is kept
too, so `keepLast: N` holds up to `N + fullEvery - 1` backups. Pruning
deletes the Backup objects, and with `deletionPolicy: Delete` their data.

Status: `lastScheduleTime`, `nextScheduleTime`, `lastBackup`,
`lastBackupPhase`, `lastSuccessfulTime`, `active`, `backups` and the
condition `Ready` (reasons `Scheduled`, `Suspended`, `InvalidSchedule`).

See also: [Schedules and retention](guides/schedules-and-retention.md)
for worked examples of retention and incremental chains.

### Restore

The spec cannot be changed after the Restore was created. The datastore
snapshot is never restored by the operator
([deployment.md](deployment.md#restoring-the-datastore)).

| Field | Default | Meaning |
|---|---|---|
| `spec.backupRef.name` | required | A Backup in phase `Completed` or `PartiallyFailed` |
| `spec.includedNamespaces` | all | Namespaces to restore, by their names in the backup, with `*` patterns. `kube-system`, `kube-public`, `kube-node-lease` and the operator namespace are restored only when named here |
| `spec.excludedNamespaces` | none | Namespaces to leave out |
| `spec.namespaceMapping` | unset | Backup namespace → cluster namespace (`{shop: shop-copy}`), at most 256 |
| `spec.timeout` | `6h` | Bound of the whole run |
| `spec.bandwidth` | unset (no limit) | Bytes per second the run's agents receive from the storage gateway, all of them together, as a quantity (`50Mi`), at least `64Ki`. The object restore runs alone and gets all of it; a volume agent gets the limit divided by the smaller of `volumes.parallelism` and the volumes not yet restored when it starts ([Limiting a backup's impact](deployment.md#limiting-a-backups-impact)) |
| `spec.priorityClassName` | the chart's `agents.priorityClassName` | PriorityClass of the run's agent pods |
| `spec.manifests.enabled` | `true` | Restore objects |
| `spec.manifests.includedResources`, `excludedResources` | all, none | Resource filter, as in a Backup |
| `spec.manifests.labelSelector` | unset | Only objects with matching labels |
| `spec.manifests.clusterResources` | `Auto` | `Auto`: Namespaces, the CRDs of restored custom resources and statically provisioned PersistentVolumes bound to restored claims; `All`: every cluster-scoped object that passes the resource filter, except kbo's own (below); `None`: only Namespaces |
| `spec.manifests.existingResourcePolicy` | `Skip` | `Skip` leaves an existing object alone; `Update` applies the backed-up object over it with server-side apply (field manager `kbo`, forced) |
| `spec.manifests.resources` | the chart's `agents.resources` | Resources of the object restore pods |
| `spec.manifests.includedObjects` | all | Only these objects, at most 1024: `{group, kind, namespace, name}` (below) |
| `spec.volumes.enabled` | `true` | Restore volume data into the claims (created from the manifests first, or existing) |
| `spec.volumes.overwrite` | `false` | Restore into a volume that already holds files: files of the backup replace files with the same path, others stay. Without it such a volume is skipped; a restore of `paths` leaves every entry that exists as it is |
| `spec.volumes.items` | every volume | Only these claims, at most 16, each whole or some paths, into its own claim or another (below) |
| `spec.volumes.parallelism` | `2` | Volumes restored at the same time, 1 to 32 |
| `spec.volumes.runAs` | `Auto` | As for a Backup |
| `spec.volumes.resources` | the chart's `agents.resources` | Resources of the volume agents |

kbo's own objects in a backup, the BackupStorages and BackupSchedules
and the CustomResourceDefinitions `*.kbo.kubebench.io`, are restored
only when `includedResources` names their type itself
(`backupschedules.kbo.kubebench.io` or `backupschedules`,
`customresourcedefinitions`); a wildcard such as `*.kbo.kubebench.io`
does not count. Being cluster-scoped, they also need
`clusterResources: All`. Naming one of them in `includedObjects` (below)
counts as naming its type for that object alone: `{group:
kbo.kubebench.io, kind: BackupSchedule, name: nightly}` restores the
schedule `nightly`, with `clusterResources: Auto` too, and no other
schedule. The definitions of kbo's kinds do not come back with it: they
are restored only when they are named themselves, so that a restore
never replaces the operator's current definitions by accident.

#### Selective restores

`spec.manifests.includedObjects` names single objects of the backup:

| Field | Meaning |
|---|---|
| `group` | The API group (`apps`, `rbac.authorization.k8s.io`); `core` for the core group; empty matches the kind in any group |
| `kind` | The kind (`Deployment`, `ConfigMap`); the case does not matter |
| `namespace` | The namespace in the backup, before `namespaceMapping`; empty for a cluster-scoped object |
| `name` | The name |

Only the named objects are restored, with what they cannot exist
without: their Namespace (created, or left alone when it exists), the
CustomResourceDefinition of a custom resource and the statically
provisioned PersistentVolume of a claim. The filters still narrow the
selection: an object is restored when it is named **and** passes the
namespace filter, the resource filter and the label selector; a named
object they leave out is counted as `skipped` with the reason in the
report. A named object the backup does not hold is counted as `failed`
(`the backup holds no such object`), so the Restore ends
`PartiallyFailed`. A named cluster-scoped object is restored with
`clusterResources: Auto` too (not with `None`). Naming an object of
`kube-system`, `kube-public`, `kube-node-lease` or the operator namespace
restores it like naming that namespace in `includedNamespaces`.
`namespaceMapping` and `existingResourcePolicy` apply as to any object.
With volume restores on and no `volumes.items`, the volume data of the
named PersistentVolumeClaims is restored too, and of no other claim.

`spec.volumes.items` restores some claims, or some files of a claim. It
does not narrow the objects: set `manifests.enabled: false`, or name
objects, to restore volume data only.

| Field | Meaning |
|---|---|
| `namespace`, `claim` | The claim in the backup; the namespace filter and `namespaceMapping` apply |
| `paths` | Up to 32 paths relative to the root of the volume (`data/db`, `/etc/app.conf`; a leading or trailing `/` is ignored): a file, a link, or a directory with everything below it. No `*` patterns, no empty, `.` or `..` elements. Empty: the whole volume |
| `targetClaim` | Restore into this existing claim of the (mapped) namespace instead of the claim of the same name, to compare before overwriting |
| `targetPath` | Restore below this directory of the target claim (created when missing) instead of its root |

The volume is restored from its copy in the backup; for an incremental
copy the newest version of each path in the chain, and a path deleted in
a later copy is not in the tree. Directories on the way to a path that
the target lacks are made as the backup has them; those it has keep
their owner, mode and time. With `overwrite` a restored entry replaces
the one that exists; without it the entry that exists stays and is
counted in the item's `skippedFiles`. A hard link brings the file's
first name with it. A path the backup does not hold fails the volume
before anything is written (`the backup holds nothing at "<path>"`). A
restore of the whole volume (no `paths`) needs its target, the claim or
`targetPath`, empty unless `overwrite`. Every target claim must exist
and must not be in use by a pod. Two items may not restore into the
same claim. Nothing is written outside the target: paths are never
cleaned into others, and no entry is reached through a symbolic link.
Checksums are verified as for a whole volume: every chunk and archive
of the chain, and each file against the file index.

```yaml
apiVersion: kbo.kubebench.io/v1alpha1
kind: Restore
metadata: {name: repair-db-files}
spec:
  backupRef: {name: nightly-20261210020000}
  manifests:
    includedObjects:
      - {kind: ConfigMap, namespace: shop, name: settings}
  volumes:
    overwrite: true
    items:
      - {namespace: shop, claim: data, paths: [db/table-1, conf/app.conf]}
      - {namespace: shop, claim: data, targetClaim: compare, targetPath: restored, paths: [db]}
```

Status: `phase` (`Pending`, `InProgress`, `Completed`, `PartiallyFailed`,
`Failed`), `message`, `startTime`, `completionTime`, `warnings`,
`manifests` (`stage`: `pre-volumes`, `volumes`, `post-volumes` or `all`;
`created`, `updated`, `skipped`, `failed`), `volumes` (per target claim,
with `sourceNamespace` when mapped, `sourceClaim` for a `targetClaim`,
`files`, `bytes`, `skippedFiles`, `warnings`) and the conditions
`Complete` and `Failed`.

See also: [Migrate applications to another cluster](guides/migrate-cluster.md)
and [Disaster recovery](guides/disaster-recovery.md).

## Annotations and labels

| Key | On | Meaning |
|---|---|---|
| `kbo.kubebench.io/exclude: "true"` | PersistentVolumeClaim or Namespace | Leave the claim's (or every claim's of the namespace) volume data out of every backup; the manifests are still exported |
| `kbo.kubebench.io/pre-backup` | Pod | Shell command (`/bin/sh -c`) the manager runs in the pod before a backup copies or snapshots its claims |
| `kbo.kubebench.io/post-backup` | Pod | Shell command run after all of the pod's claims were copied or failed (a claim read from a snapshot: once the snapshot is ready to use), also after a failed pre-backup hook |
| `kbo.kubebench.io/hook-container` | Pod | Container the hooks run in; the first container by default |
| `kbo.kubebench.io/hook-timeout` | Pod | Bound of each hook, `1s` to `24h`; `5m` by default. A hook that runs longer fails, but its command is not stopped: it goes on in the container |
| `kbo.kubebench.io/hook-on-error` | Pod | `Fail` (default): a failed pre-backup hook fails the pod's volumes without copying them; `Continue`: they are copied with a warning |
| `kbo.kubebench.io/skip-data-deletion: "true"` | Backup | Delete the object without deleting its data, for example when its storage is gone for good; a Backup that incremental copies of other Backups are based on still waits for them |
| `kbo.kubebench.io/schedule` | Backup | Set by kbo: the BackupSchedule that created it; retention works on these |
| `kbo.kubebench.io/imported: "true"` | Backup | Set by kbo: found in a storage, not taken by this cluster |
| `kbo.kubebench.io/restore` | any restored object, restore Jobs | Set by kbo: the Restore that created or updated it |
| `kbo.kubebench.io/backup` | backup Jobs, VolumeSnapshots and temporary claims | Set by kbo: the Backup the object works for |
| `kbo.kubebench.io/storage` | gateway objects, agent Jobs | Set by kbo: the BackupStorage they serve or use |
| `kbo.kubebench.io/bandwidth` | agent Jobs and their pods | Set by kbo when the run has a `spec.bandwidth`: the agent's share, in bytes per second as a quantity (`25Mi`, or a plain number when that is not exact) |
| `kbo.kubebench.io/volume` | volume Jobs and their pods | Set by kbo: the claim, `<namespace>/<claim>` |
| `app.kubernetes.io/managed-by: kbo` | every object kbo creates | The manager watches Jobs with this label |
| `app.kubernetes.io/component` | objects kbo creates | `gateway`, `etcd`, `manifests`, `volume-backup`, `volume-restore` or `manifests-restore` on pods; `volume-snapshot` on the VolumeSnapshots and temporary claims of a run |

To find what a restore created:
`kubectl get all -A -l kbo.kubebench.io/restore=<restore>`.

See also: [Consistent database backups](guides/database-consistency.md)
for hooks that freeze or dump a database.

## Helm chart values

This table lists every value; the chart README
([charts/kbo/README.md](../charts/kbo/README.md)) summarizes them.
`values.schema.json` refuses unknown keys.

| Value | Default | Meaning |
|---|---|---|
| `nameOverride`, `fullnameOverride` | `""` | Names of the chart's objects |
| `image.repository` | `ghcr.io/shavell/kbo` | Image of the manager, the gateways and the agents |
| `image.tag` | the chart's `appVersion` | Image tag |
| `image.digest` | `""` | `sha256:…`; pins the image and wins over the tag |
| `image.pullPolicy` | `IfNotPresent` | Pull policy of every pod kbo runs |
| `imagePullSecrets` | `[]` | Pull secrets of every pod kbo runs; a volume agent runs in the claim's namespace, where a Secret of the same name must exist |
| `crds.create` | `true` | Render the CRDs; with `false`, apply `kbo-crds.yaml` of the release before every install and upgrade |
| `crds.keep` | `true` | Keep the CRDs on `helm uninstall` |
| `replicaCount` | `1` | Manager replicas; one holds the lease, the others wait |
| `config.logLevel` | `info` | `debug`, `info` or `error` |
| `config.logFormat` | `json` | `json` or `console` |
| `config.chunkSize` | `0` | Chunk size in bytes; `0` means 1 GiB; at least 64 KiB |
| `gateway.resources` | requests `20m`/`64Mi`, limit `1Gi` | Default resources of gateway pods |
| `agents.resources` | requests `50m`/`64Mi`, limit `1Gi` | Default resources of agent pods; a Backup or Restore sets its own per part (`spec.etcd`, `spec.manifests`, `spec.volumes`) |
| `agents.priorityClassName` | `""` | Default PriorityClass of agent pods (the class must exist); a Backup or Restore sets its own with `spec.priorityClassName`. Empty for none |
| `extraEnv` | `[]` | More environment of the manager container, for example `HTTPS_PROXY` |
| `serviceAccount.create` | `true` | Create the manager's ServiceAccount |
| `serviceAccount.name` | the release fullname | Its name |
| `serviceAccount.annotations` | `{}` | Its annotations |
| `rbac.create` | `true` | Create the roles of the manager and the agents |
| `rbac.hooks` | `true` | Grant the manager `get` and `create` on `pods/exec` to run the hooks pods declare; without it every hook fails |
| `rbac.restore` | `true` | Bind the restore agent's ServiceAccount `<fullname>-agent-restore` to `cluster-admin`; without it a restore of manifests fails until you grant what it needs |
| `metrics.enabled` | `true` | Serve metrics on port 8080 with the Service `<fullname>-metrics` |
| `metrics.service.port` | `8080` | Port of that Service |
| `metrics.service.annotations` | `{}` | Its annotations |
| `serviceMonitor.enabled` | `false` | Create a ServiceMonitor (`monitoring.coreos.com/v1`; needs its CRD and `metrics.enabled`) |
| `serviceMonitor.labels`, `annotations` | `{}` | Its metadata |
| `serviceMonitor.interval`, `scrapeTimeout` | `""` | Empty keeps the scraper's defaults |
| `serviceMonitor.relabelings`, `metricRelabelings` | `[]` | Relabeling rules |
| `prometheusRule.enabled` | `false` | Create a PrometheusRule with kbo's alerts (needs its CRD and `metrics.enabled`) |
| `prometheusRule.labels` | `{}` | Labels the Prometheus instance selects rules by |
| `prometheusRule.severity` | `warning` | `severity` label of every alert |
| `prometheusRule.backupAgeFactor`, `prometheusRule.backupAgeGraceSeconds` | `1`, `7200` | `KboBackupTooOld` fires when a schedule's newest completed backup is older than its interval (`kbo_schedule_interval_seconds`) times the factor plus the grace (and than `maxBackupAgeSeconds`); `0` and `0` make `maxBackupAgeSeconds` the limit of every schedule |
| `prometheusRule.maxBackupAgeSeconds` | `93600` | The least age of a schedule's newest completed backup that fires `KboBackupTooOld` (the limit of a schedule without an interval), and how long a schedule may run without one before `KboScheduleNeverSucceeded` fires |
| `mcp.enabled` | `false` | Run the MCP server for AI assistants as the Deployment and Service `<fullname>-mcp`: `kbo mcp` over streamable HTTP at `/mcp`, behind a bearer token ([mcp.md](mcp.md)) |
| `mcp.allowWrite` | `false` | Add the tools that take a backup, start a restore, suspend a schedule and delete a backup |
| `mcp.storageContents` | `false` | Let `list_backup_contents` list the objects and files inside a backup, read through the gateways; grants `get` on the Secret `kbo-read-access`, whose keys read every backup in full |
| `mcp.existingSecret` | `""` | Secret with the key `token`; empty: the chart generates one, kept across upgrades |
| `mcp.service.port` | `8090` | Port of the MCP Service |
| `mcp.resources` | requests `10m`/`32Mi`, limit `128Mi` | Resources of the MCP server |
| `podAnnotations`, `podLabels` | `{}` | Metadata of the manager pod |
| `podSecurityContext` | non-root `65532`, `RuntimeDefault` seccomp | Pod security context of the manager |
| `securityContext` | no privilege escalation, read-only root, all capabilities dropped | Container security context of the manager |
| `resources` | requests `50m`/`128Mi`, limit `512Mi` | Resources of the manager |
| `readinessProbe`, `livenessProbe` | enabled; period 10 s and 20 s, timeout 3 s, 3 failures | `GET /readyz` and `/healthz` on port 8081; `enabled: false` turns one off |
| `priorityClassName`, `nodeSelector`, `tolerations`, `affinity` | empty | Scheduling of the manager pod |
| `terminationGracePeriodSeconds` | `30` | Grace period of the manager pod |

## Metrics

Besides the controller runtime's own metrics (reconciles, work queues,
client requests, Go runtime), the manager serves these, computed from the
objects at every scrape, so they are right after a restart too. A series
exists only for objects that exist (no `kbo_restores` without a
Restore), and a list that fails leaves its metrics out of that scrape.

| Metric | Labels | Meaning |
|---|---|---|
| `kbo_storage_ready` | `storage`, `type` | 1 when the BackupStorage is `Ready` (it answered its last probe), else 0; `type` is `S3`, `NFS`, `PVC`, `Azure`, `GCS` or `SFTP` |
| `kbo_storage_backups` | `storage` | Restorable backups found in the storage at its last scan (`syncPeriod`) |
| `kbo_backups` | `storage`, `phase` | Backup objects by phase |
| `kbo_backup_last_success_timestamp_seconds` | `storage`, `schedule` | Completion time of the newest Completed backup; `schedule=""` for Backups without the label `kbo.kubebench.io/schedule`: made by hand or imported |
| `kbo_backup_last_success_size_bytes` | `storage`, `schedule` | Its stored size |
| `kbo_backup_last_success_duration_seconds` | `storage`, `schedule` | Its run time |
| `kbo_schedule_last_backup_failed` | `schedule` | 1 when the newest finished backup of the schedule failed or partially failed, 0 when it completed; no series before the first run ends |
| `kbo_schedule_suspended` | `schedule` | 1 when the schedule is suspended |
| `kbo_schedule_next_run_timestamp_seconds` | `schedule` | Time of the next run; no series while the schedule is suspended or invalid |
| `kbo_schedule_interval_seconds` | `schedule` | Longest time between two runs of the schedule (over its runs in UTC from a fixed start: up to 20 000 runs or five years), for example `86400` for `0 2 * * *`, `259200` for `0 2 * * 1-5`; no series while the schedule or its time zone is invalid |
| `kbo_build_info` | `version` | `1` whenever the manager that leads serves metrics, also without any object |
| `kbo_restores` | `phase` | Restore objects by phase |

The `schedule` label of the `kbo_backup_last_success_*` and
`kbo_schedule_last_backup_failed` series comes from the Backups' label,
so these series stay after a schedule is deleted, as long as its
Backups do. `kbo_schedule_suspended` and `kbo_schedule_interval_seconds`
exist only for schedules that exist.

Only the replica that holds the lease `kbo-manager` serves the `kbo_*`
metrics; with `replicaCount` above 1 the others serve the controller
runtime's metrics only. Scrape every manager pod (a ServiceMonitor or an
`endpoints` scrape configuration does), not the Service address.

With `prometheusRule.enabled` the chart adds five alerts:
`KboBackupFailed` (the newest finished backup of a schedule failed),
`KboBackupTooOld` (a schedule that is not suspended has no completed
backup newer than its interval times `backupAgeFactor` plus
`backupAgeGraceSeconds`, and than `maxBackupAgeSeconds`),
`KboScheduleNeverSucceeded` (a schedule has run for
`maxBackupAgeSeconds` without a completed backup),
`KboStorageUnavailable` (a storage is not ready for 15 minutes) and
`KboMetricsMissing` (no `kbo_build_info` for 15 minutes: the manager is
down or not scraped). The first two consider only schedules that
exist. Their
unit tests are in `test/alerts` (`make alert-test`). What to do when one
fires: [the monitoring guide](guides/monitoring.md#alerts).

## Manager flags

The chart sets them; with plain manifests edit the Deployment's `args`.

| Flag | Default | Meaning |
|---|---|---|
| `--namespace` | `$POD_NAMESPACE` | Operator namespace; required |
| `--image` | `$KBO_IMAGE` | Image of the gateway and agent pods; required (the chart passes its own image) |
| `--image-pull-policy` | `IfNotPresent` | Pull policy of those pods |
| `--image-pull-secrets` | `""` | Comma-separated pull secret names of those pods |
| `--manifests-service-account` | `kbo-agent-manifests` | ServiceAccount of the manifests agent |
| `--restore-service-account` | `kbo-agent-restore` | ServiceAccount of the manifests-restore agent |
| `--agent-resources` | requests `50m`/`64Mi`, limit `1Gi` | Resources of agent containers, as JSON |
| `--agent-priority-class-name` | `""` | PriorityClass of agent pods whose Backup or Restore names none |
| `--gateway-resources` | requests `20m`/`64Mi`, limit `1Gi` | Resources of gateway containers, as JSON |
| `--chunk-size` | `0` (1 GiB) | Chunk size in bytes |
| `--metrics-bind-address` | `:8080` | Metrics endpoint; `0` turns it off |
| `--health-probe-bind-address` | `:8081` | `/healthz` and `/readyz` |
| `--leader-elect` | `true` | Leader election with the lease `kbo-manager` |
| `--kubeconfig` | in-cluster | Kubeconfig file, for running outside the cluster |
| `--zap-log-level` | `info` | `debug`, `info`, `error` or a number |
| `--zap-encoder` | `json` in the chart | `json` or `console` |
| `--zap-devel`, `--zap-stacktrace-level`, `--zap-time-encoding` | | Further logging options of the controller runtime |

The gateway and the agents are configured by the manager through their
environment (design §5.1); they log JSON lines to stderr.

## kbo storage

`kbo storage list|show|verify|download` reads a storage without a
cluster; `kbo storage keygen` prints a new age identity for an encrypted
storage and needs no storage. Every command, flag and exit code:
[CLI reference](reference/cli.md#kbo-storage).

| Flag | Meaning |
|---|---|
| `--dir <path>` | The storage is a directory (a mounted NFS export or volume) |
| `--s3-endpoint <url>`, `--s3-bucket <name>`, `--s3-region <name>` | The storage is a bucket; credentials from `AWS_ACCESS_KEY_ID`, `AWS_SECRET_ACCESS_KEY` and `AWS_SESSION_TOKEN` |
| `--s3-addressing-style <s>` | `Auto`, `Path` or `VirtualHosted` |
| `--s3-ca-file <file>` | PEM certificates to trust for the endpoint |
| `--azure-account <name>`, `--azure-container <name>`, `--azure-endpoint <url>` | The storage is an Azure container (`spec.azure`); credentials from `AZURE_STORAGE_KEY` (a shared key) or `AZURE_STORAGE_SAS_TOKEN` |
| `--gcs-bucket <name>`, `--gcs-endpoint <url>` | The storage is a Google Cloud Storage bucket (`spec.gcs`) |
| `--gcs-credentials-file <file>` | The service account's JSON key; defaults to `GOOGLE_APPLICATION_CREDENTIALS`. Without one, requests are not authenticated (for an emulator) |
| `--sftp-host <name>`, `--sftp-port <port>`, `--sftp-path <dir>`, `--sftp-user <name>` | The storage is a directory of an SFTP server (`spec.sftp`); a password comes from `KBO_SFTP_PASSWORD` |
| `--sftp-private-key <file>` | A private key without a passphrase |
| `--sftp-known-hosts <file>` | Required with `--sftp-host`: the server's host keys, in the format of `spec.sftp.knownHosts` |
| `--prefix <path>` | The `prefix` of the BackupStorage |
| `--age-identity <file>` | The age identities of an encrypted storage (the `identity` key of its encryption Secret); without it an encrypted storage reads as ciphertext |
| `--encrypted-only` | With `--age-identity` only: refuse objects that are not encrypted, as `encryption.readUnencrypted: false` does |
| `-o <file>` | `download` only: the output file, `-` for standard output |

`download <backup> <part>` takes `etcd`, `manifests` or
`volume/<namespace>/<claim>` and writes the verified, decompressed data:
the snapshot file or a tar archive. The file appears under its name only
after every checksum held. A volume is always the whole tree: for an
incremental copy the command finds its chain in the storage and merges
it; when a copy of the chain is missing it fails and names the chain and
the missing backup. `verify` checks the file indexes and deletion lists
too, and for an incremental copy reads the whole chain.

```bash
export AWS_ACCESS_KEY_ID='your-access-key-id' AWS_SECRET_ACCESS_KEY='your-secret-access-key'
kbo storage list --s3-endpoint https://s3.example.com --s3-bucket backups --prefix clusters/production
kbo storage verify nightly-20261208020000 --s3-endpoint https://s3.example.com --s3-bucket backups --prefix clusters/production
kbo storage download nightly-20261208020000 manifests -o manifests.tar \
  --s3-endpoint https://s3.example.com --s3-bucket backups --prefix clusters/production
```
