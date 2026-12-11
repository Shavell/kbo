# Design: kbo v0.1 — operator, storage gateway, agents, storage format

Status: **accepted** (implementation contract for the v0.1.0 release).
Every change in v0.1 implements against this document. When code and this
document disagree, fix one of them in the same change.

Goals, in priority order:

1. **Trust** — a backup either exists completely or not at all; every
   stored byte is covered by a checksum that restore verifies; a part that
   failed or was skipped is reported as such, never hidden.
2. **Least privilege** — the credentials of a storage and its mount exist
   in one pod of the operator namespace only. Every other pod works with a
   token limited to one directory, one access level and a lifetime.
3. **Open format** — a backup is zstd, tar, YAML and JSON. It can be read
   and restored with standard tools, without kbo.
4. **Coverage** — the cluster datastore (etcd, or the SQLite database of a
   single-server k3s cluster), the cluster's objects as cleaned manifests
   and the contents of PersistentVolumeClaims of any provisioner, to
   S3-compatible object storage, Azure Blob Storage, Google Cloud
   Storage, an SFTP server, an NFS export or a volume.
5. **Distribution** — one image and one binary; Helm chart and a plain
   manifest; k3s, k3d and kubeadm clusters.

Out of scope for v0.1 (see [ROADMAP.md](../ROADMAP.md)): block
volumes, restoring etcd from inside the cluster, incremental backups.
Volume snapshots through CSI, hooks in workload pods and incremental
volume copies (storage format 2) were added later (§3, §5.4, §6).

---

## 0. Ground rules (all changes)

- Go: `gofmt`, `go vet`, table tests, fake clients; no dead code. A
  package's doc comment says what it is for. No license headers in files.
- The API group is `kbo.kubebench.io`; the field manager, the value of
  `app.kubernetes.io/managed-by` and the container name prefix are `kbo`.
- No admission webhooks. Validation is the CRD schema and its CEL rules.
- No telemetry and no connection the administrator did not configure.
- Everything that parses data from a storage or from the network has a
  fuzz test next to it (`FuzzXxx`).
- Docs, comments, commits and pull requests are English, describe kbo on
  its own and do not name other products (CONTRIBUTING.md).
- Commits: Conventional Commits with a `Signed-off-by` line (`git commit -s`).

## 1. Components

One binary, `kbo`, in one image (`ghcr.io/shavell/kbo`):

| Command | Runs as | Purpose |
|---|---|---|
| `kbo manager` | Deployment in the operator namespace | the controllers (§6) |
| `kbo gateway` | one Deployment per BackupStorage, operator namespace | the storage gateway (§4) |
| `kbo agent etcd` | Job on a control-plane node, operator namespace | datastore snapshot (§5.2) |
| `kbo agent manifests` | Job, operator namespace | manifest export (§5.3) |
| `kbo agent volume-backup` | Job in the namespace of the claim | archive one volume (§5.4) |
| `kbo agent volume-restore` | Job in the namespace of the claim | fill one volume (§5.4) |
| `kbo agent manifests-restore` | Job, operator namespace | apply manifests (§5.5) |
| `kbo mcp` | on any machine, or a Deployment of the chart | kbo's tools for AI assistants over MCP ([docs/mcp.md](mcp.md)) |
| `kbo storage …` | on any machine | list, verify and download backups straight from a storage, without a cluster (§7) |
| `kbo version` | | print the version |

The operator namespace is the namespace the manager runs in (`kbo-system`
by default). Secrets and PersistentVolumeClaims that kbo objects name are
read from it.

## 2. API

Group `kbo.kubebench.io`, version `v1alpha1`, all kinds cluster-scoped
(`api/v1alpha1`, the Go types are the reference):

| Kind | Short | Meaning |
|---|---|---|
| `BackupStorage` | `kbst` | a destination: `s3`, `nfs`, `pvc`, `azure`, `gcs` or `sftp` (a CEL rule allows exactly one) |
| `Backup` | `kbb` | one backup run; the spec is immutable |
| `BackupSchedule` | `kbs` | cron schedule, Backup template, retention |
| `Restore` | `kbr` | one restore run from a Backup; the spec is immutable |

Cluster scope is deliberate: a backup reads every namespace, so creating
one is a cluster administrator's permission, and a cluster-scoped owner may
own Jobs in any namespace, which makes garbage collection work everywhere.

Rules that are not in the schema:

- A `BackupStorage` name is a DNS label of at most 40 characters (it names
  the gateway's Service); a `Backup` or `Restore` name has at most 63
  characters (it is a label value); a `BackupSchedule` name at most 48 (its
  Backups are called `<schedule>-<yyyymmddhhmmss>`, the scheduled time in UTC).
- Conditions: `Ready` (BackupStorage, BackupSchedule); `GatewayUpToDate`
  (BackupStorage, §6.1); `Complete` and
  `Failed` (Backup, Restore), in the manner of a Job, so
  `kubectl wait --for=condition=Complete` works.
- Phases of a Backup: `Pending` (waits for its storage), `InProgress`,
  `Completed` (every enabled part succeeded or was skipped by design),
  `PartiallyFailed` (an index exists, at least one part or volume failed),
  `Failed` (nothing usable was stored), `Deleting`.

## 3. Storage format

Package `internal/layout`; format versions 1 and 2. Below the prefix of a
BackupStorage:

```
backups/<backup>/kbo-backup.json                  index, written last
backups/<backup>/etcd/artifact.json               descriptor
backups/<backup>/etcd/snapshot.db.zst.00000       (state.db.zst.* for SQLite)
backups/<backup>/manifests/artifact.json
backups/<backup>/manifests/manifests.tar.zst.00000
backups/<backup>/volumes/<namespace>/<claim>/artifact.json
backups/<backup>/volumes/<namespace>/<claim>/data.tar.zst.00000
backups/<backup>/volumes/<namespace>/<claim>/files.jsonl.zst.00000      file index
backups/<backup>/volumes/<namespace>/<claim>/deletions.jsonl.zst.00000  incremental copies
restores/<restore>/report-<stage>.json
kbo-probe/<random>                                written and removed by probes
```

- **Versions**: every document carries `formatVersion`, the version a
  reader must know to read it. kbo reads 1 and 2 and refuses anything
  higher. Writers use 1 for everything older readers understand and 2
  only for the descriptor of an incremental volume copy and the index of
  a backup that has one: a reader that knows only version 1 would take
  such an archive for the whole volume. A kbo older than storage format 2
  therefore refuses those backups (`uses storage format 2`) and still
  reads every other one, including full volume copies with a file index
  (it ignores the fields it does not know).

- **Keys** (`store.ValidateKey`): segments of `[A-Za-z0-9._-]`, at most 200
  bytes each and 900 in total, never empty, `.` or `..`, never starting
  with `-`. Every implementation refuses anything else.
- **Artifact** (`internal/artifact`): the data is hashed (SHA-256),
  compressed with zstd and cut into chunk objects of at most 1 GiB named
  `<name>.00000`, `<name>.00001`, …; each chunk has its own SHA-256. The
  chunks concatenated in order are one plain zstd stream; its frames use a
  window of at most 8 MiB, and readers refuse a window above 64 MiB
  (the decoder would allocate it up front). `artifact.json`
  (`layout.Artifact`) is written after the last chunk and lists the
  chunks; without it the directory is not an artifact. A writer first
  clears its directory, so a retry never leaves chunks the descriptor does
  not list. A directory that holds a descriptor is a finished artifact,
  and a writer refuses it without changing anything: an agent pod of a
  part that finished long ago may run again (every datastore snapshot
  holds its own agent pod, running; after a restore from it the kubelet
  finds that pod again), and its data must not replace what a finished
  backup stored.
- **Index** (`layout.Index`): the Backup object (metadata, spec, status)
  as it was when the run finished. It is written last and is the commit
  marker: a backup exists for readers when its index exists.
- **Side streams** (`layout.Stream`): a volume artifact also holds its
  file index and, when incremental, its deletion list, stored like the
  data (zstd, chunks, SHA-256 per chunk and of the whole stream) next to
  it and listed in the descriptor (`volume.files`,
  `volume.incremental.deletions`). They are written while the volume is
  read and finished before the descriptor, which stays the commit marker.
- **File index** (`files.jsonl.zst`, `layout.FileEntry`): one JSON line
  per entry of the tree as it was read, also for an incremental copy, in
  the order of the archive (`layout.ComparePaths`: a directory before what
  it holds, the names of a directory in byte order), the root `.` first:
  `path`, `type` (`dir`, `file`, `symlink`, `hardlink`, `fifo`), `size`,
  `mode` (07777 bits), `uid`, `gid`, `mtime` and `ctime` (nanoseconds),
  `inode` (absent for a regular file that changed less than three seconds
  before it was read: the next copy compares it by checksum, see §5.4),
  `nlink`, `link` (target of a symbolic link, first name of a
  hard link), `sha256` of a regular file's contents, `xattrs` (SHA-256 of
  the archived extended attributes), `layer` (the depth of the copy whose
  archive holds the entry: 0 for the full copy). A path or link that is
  not valid UTF-8 is stored base64-encoded as `pathBytes` / `linkBytes`.
  Readers refuse an index whose lines are not clean, ordered and
  consistent (`layout.ErrInvalidFileIndex`; fuzz-tested).
- **Incremental copy** (descriptor version 2, `volume.incremental`): its
  archive holds only the entries that are new or changed since its
  parent copy, each in full (a changed file is stored whole); its
  deletion list (`deletions.jsonl.zst`, `layout.Deletion`: `path`,
  `type`) the paths of the parent's tree that are gone or changed their
  type, in the same order. The descriptor names the parent backup, the
  SHA-256 of the parent's archive and of its file index (a parent that
  was replaced does not match), the copy's `depth` (1 for the first
  incremental copy after a full one), the change detection used and how
  many entries and content bytes were left to the parents. The parent of
  a copy of `<namespace>/<claim>` in backup `B` is the copy of the same
  claim in backup `incremental.parent`; the chain ends at a full copy.
- **Reading** verifies the format version (a higher one is refused), the
  size and SHA-256 of every chunk and of the whole data
  (`artifact.ErrCorrupt`).

Restoring by hand: `cat data.tar.zst.* | zstd -d | tar -x` (the chunk
names sort in order); the checksums are in `artifact.json`. An incremental
copy is restored by hand from its chain, full copy first: extract the full
copy, then for each incremental copy in turn remove the paths of its
deletion list (`zstd -dc deletions.jsonl.zst.* | jq -r .path`, `rm -rf`
each) and extract its archive over the tree (the times of directories
may then differ from the backup). kbo itself (restore, `kbo
storage download`) does it in one pass (package `internal/incremental`):
it reads the newest copy's file index and takes every entry from the
archive of the layer the index names, so that each file is written once,
and reads every archive of the chain to its end to verify every checksum.

## 4. Storage gateway

Package `internal/gateway`; the package comment lists the protocol.

- **Encryption** (`spec.encryption`, package `internal/store/crypt`): the
  gateway wraps its storage so that every object is stored as an age
  file, encrypted to the recipients of the identities and the extra
  recipients of the Secret, and decrypted with the identities on reading.
  Sizes reported by Get and Stat are the plaintext's (Stat reads the
  header); List reports stored sizes. Objects without the age header are
  read as they are, unless `encryption.readUnencrypted` is false
  (gateway environment `KBO_AGE_READ_UNENCRYPTED=false`): then reading one
  fails like an object that does not decrypt. The storage format of section 3 is unchanged inside
  the encryption.

- One gateway Deployment (one replica, strategy `Recreate`) and Service
  `kbo-gateway-<storage>` per BackupStorage, port 8443, TLS 1.3.
- It is the only pod with the storage's credentials (S3, Azure, GCS,
  SFTP: environment from the credentials Secret) or mount (NFS, PVC:
  mounted at `/storage`). It has no Kubernetes API access
  (`automountServiceAccountToken: false`).
- The manager keeps a Secret `kbo-gateway-<storage>` with a signing key
  (32 random bytes) and a self-signed certificate for the Service's DNS
  names. Clients trust exactly that certificate; it is re-issued 30 days
  before it expires or when its names change.
- **Tokens** (`gateway.Claims`): `access` (`r` read, `w` write only, `a`
  everything including delete), `prefix`, `expires`, `subject`; signed with
  HMAC-SHA256. The manager signs them; the gateway only verifies.
  - a backup agent gets `a` for its artifact directory; the agent of an
    incremental volume copy also `r` for the parent's copy of the claim
    (`backups/<parent>/volumes/<namespace>/<claim>`), whose file index it
    compares with;
  - a restore agent gets `r` for the artifact it reads (the volume restore
    of an incremental copy one `r` token per copy of its chain), and the
    manifests-restore agent a second token `w` for `restores/<restore>`;
  - the manager uses `a` without a prefix, valid for minutes.
- **Reader key**: the gateway Secret also holds `reader-token-key`, a
  second signing key. The gateway accepts tokens signed with it only for
  access `r`. The manager copies every storage's reader key and
  certificate into the shared Secret `kbo-read-access` of the operator
  namespace (keys `<storage>.reader-token-key`, `<storage>.tls.crt`;
  entries are removed with the storage, the Secret with the last one).
  Readers outside the operator (the MCP server's `list_backup_contents`)
  get only that Secret and sign `r` tokens limited to one artifact
  directory and at most one hour.
- A `PUT` carries the SHA-256 of its body as the trailer `X-Kbo-Sha256`;
  the gateway commits the object only when the bytes it received match.
- **Idle timeout**: an upload or download that makes no progress for 5
  minutes is aborted (a stalled upload with 408). The connection's
  deadline moves forward, at most once a second, whenever the gateway
  reads a piece of a body and before it writes at most 32 KiB of an
  object, so a client that reads slowly on purpose must take in 32 KiB
  per idle timeout, not the 256 KiB the gateway reads from its storage at
  once.
- **Bandwidth** (`spec.gateway.bandwidth`, environment `KBO_BANDWIDTH`
  in bytes per second): one token bucket (`internal/limit`) for every
  object body the gateway receives and sends, all requests together;
  listings, deletions and probes are not limited. A body is read, or
  written, a piece at a time (an eighth of a second at the rate, 1 KiB
  to 256 KiB), and the gateway waits for each piece outside the idle
  deadline, before it moves it. The CRD bounds the rate to at least
  1 MiB/s, which the manager's own requests, bounded to two minutes,
  share with the runs.
- The manager bounds each of its calls to a gateway to two minutes, so
  that a storage that hangs (an NFS server gone from a hard mount) holds
  no reconcile for longer.
- `/readyz` is the pod's readiness probe: 200 when the last storage probe
  (write, read back, delete a small object; list only for a read-only
  storage) succeeded. It needs no token and so says nothing more than
  `ready` or `not ready`. `/v1/status` returns the probe's error, to an
  admin token without a prefix only (the manager's).
- **Status of a gateway that is not ready**: the manager asks for
  `/v1/status` through the Service, as agents reach the gateway; a
  storage is ready only when that answers ready. While its probe fails,
  a gateway is not ready and its Service has no endpoint: the manager
  then asks the running gateway pod at its own address
  (`<pod IP>:8443`), still over TLS and with the certificate checked
  against the Service's name it is issued for, and reports the probe's
  error. A pod that answers before its first probe ended, or ready
  before its Service leads to it, is still starting. Agents and other
  readers keep using the Service, which leads only to a ready gateway:
  nothing reaches a gateway that is not ready but the manager's status
  call. (Publishing the Service's not-ready addresses would let every
  client reach such a gateway.)
- **NFS**: the manager creates a PersistentVolume
  `kbo-gateway-<storage>-<hash>` (`nfs` source, the spec's `mountOptions`,
  reclaim policy `Retain`, capacity nominal) and a pre-bound claim in the
  operator namespace; the hash covers server, path and options, so a change
  creates a new pair and the old one is removed. An inline `nfs` volume is
  not used: it cannot carry mount options, and nodes without the
  `mount.nfs` helper (a stock k3d node, for example) can only mount with
  an explicit version such as `nfsvers=4.1`.
- **S3** (`internal/store/s3`): `addressingStyle` `Auto` (the default)
  uses virtual-hosted addressing for known public endpoints and
  path-style otherwise; `Path` and `VirtualHosted` force one; multipart
  uploads with 16 MiB parts; an aborted upload leaves no object and no
  pending multipart upload; deleting a prefix also aborts the pending
  uploads below it, and the gateway aborts at its start those older than
  a day (the writer died, or could not reach the server to abort them);
  an object that fits in one part is sent as a
  single request.
- **Files** (`internal/store/fs`): all operations are confined to the root
  directory (`os.Root`); an object is written to a temporary file, synced
  and renamed; directories `0750`, files `0640`.
- **Azure Blob Storage** (`internal/store/azure`): block blobs in the
  container `spec.azure.container` of the account, below
  `spec.azure.endpoint` (default `https://<account>.blob.core.windows.net`);
  credentials are a shared key (`accountKey`) or a SAS token
  (`sasToken`), exactly one, which the controller checks. A stream is
  staged in blocks of 8 MiB, two in flight, and committed as a block list
  at the end; a stream that ends within the first block is one request.
  An upload that fails before the commit leaves no blob and an existing
  blob unchanged; its uncommitted blocks expire in the service after a
  week. Each request, the reading of a download's body included, runs
  within a try timeout of five minutes; a download that takes longer, as
  one slowed down by a bandwidth limit (§4, §6.2), is resumed where it
  broke off with a ranged request for the same blob version.
  `DeletePrefix` lists the blobs below the prefix and deletes them,
  eight at a time. Errors carry no SAS signature. Service error codes map
  to the store's errors (`BlobNotFound` → not found, `ContainerNotFound`
  → unavailable, authentication and authorization failures →
  unauthorized, throttling and server errors → unavailable).
- **Google Cloud Storage** (`internal/store/gcs`): the JSON API through
  Google's generated client (`google.golang.org/api/storage/v1`), at
  `spec.gcs.endpoint` when set (`/storage/v1/` appended to a URL without
  a path); credentials are the JSON key of a service account, and no
  other credential type is accepted (a credential configuration of
  another type can run a program or fetch a URL). A stream that ends
  within the first 16 MiB chunk is one request; a longer one a resumable
  upload in 16 MiB chunks, one chunk in memory, with a CRC32C of the
  whole object sent with the last chunk. The object appears only with
  that last chunk: a stream that fails or a context that ends stops the
  upload before it. Uploads are retried even though they are not
  conditional (every write replaces the object with the same bytes).
  A read asks for the object's generation and then reads exactly that
  generation. Other calls are retried at most four times (about 15 s,
  throttling, server errors and network failures only), so a storage
  that is gone is reported within one probe. A 404 of a listing or an
  upload means a missing bucket (unavailable), of an object a missing
  object. Telemetry of the client is turned off.
- **SFTP** (`internal/store/sftp`): files below `spec.sftp.path` (it
  must exist; relative paths start at the login directory) on one SSH
  connection that the gateway opens on first use, checks every 20 s
  (`keepalive@openssh.com`, closed after 15 s without an answer) and
  replaces when it broke; a call that may be repeated is repeated once on
  the new connection. The host key must be one of `spec.sftp.knownHosts`
  (known_hosts lines with patterns, hashed names, `[host]:port`,
  `@cert-authority` and `@revoked`, or bare keys); the client asks only
  for the host key algorithms the pinned keys can check, and nothing
  turns the check off. Login with the private key, then the password. An
  object is written to `<name>~<random>.tmp` (`~` is not allowed in keys,
  so it never collides with an object and is never listed), flushed with
  `fsync@openssh.com` when offered, and renamed with
  `posix-rename@openssh.com` (without the extension the old object is
  removed first); directories `0750`, files `0640` where the server
  allows it. The gateway removes temporary files older than a day at
  start, as for files.

## 5. Agents

### 5.1 Common contract

An agent is a container of a Job the manager creates. Configuration comes
from the environment:

| Variable | Meaning |
|---|---|
| `KBO_GATEWAY_URL` | `https://kbo-gateway-<storage>.<namespace>.svc:8443` |
| `KBO_GATEWAY_CA` | the gateway's certificate (PEM) |
| `KBO_GATEWAY_TOKEN` | token for `KBO_PREFIX` |
| `KBO_PREFIX` | the artifact directory the agent writes or reads |
| `KBO_SPEC` | JSON of the part of the spec the agent implements |
| `KBO_CHUNK_SIZE` | chunk size in bytes (optional) |
| `KBO_NODE_NAME` | the node the pod runs on (downward API) |
| `KBO_REPORT_TOKEN`, `KBO_REPORT_PREFIX` | manifests-restore: where the report goes |
| `KBO_BANDWIDTH` | the agent's share of the run's `spec.bandwidth`, bytes per second (optional) |
| `KBO_COMPRESSION` | the zstd level of what the agent stores: `Fastest`, `Default`, `Better` or `Best` (optional; `Default`) |

**Limits.** With `KBO_BANDWIDTH` every gateway client of the agent (its
own, a parent's, those of a chain) uses one token bucket
(`internal/limit`) for the bodies of its uploads and downloads, so both
directions together keep the rate. A body is read a piece at a time (an
eighth of a second at the rate, 1 KiB to 256 KiB) and each piece is
handed on when the bucket holds it: a throttled transfer moves a piece
several times a second, far more often than the gateway's idle timeout
(§4) needs. The smallest share the API allows, `64Ki` divided among 34
agents (parallelism 32, the snapshot and the export), is 1.9 KiB/s: a
piece of 1 KiB every half second, and 32 KiB written by the gateway in
17 s. The levels of `KBO_COMPRESSION` all write zstd frames with windows
of at most 8 MiB, so the storage format does not depend on them.

Before its first request an agent waits, at most 3 minutes, for the
gateway's `/readyz` to answer 200: a gateway restarts when its storage
changes and when kbo is upgraded (once no run uses the storage, §6.1),
and an agent started meanwhile would fail its part. A request that
breaks off later fails the agent (its Job retries the pod once).

An agent ends by writing an `agent.Result` as JSON to the termination
message (at most about 1.5 kB): `ok`, `skipped`, `message`, counters. Exit
status 0 for `ok` (including `skipped`), 1 otherwise. A skipped agent
found, by design, nothing it can do (for example a datastore outside the
cluster); the manager reports the part as `Skipped` with the message.
Logs are JSON lines on stderr (`log/slog`).

### 5.2 `etcd`

`KBO_SPEC`: `EtcdBackupSpec` with the resolved distribution (never `Auto`).

| Distribution | Pod | Source |
|---|---|---|
| `K3s`, `RKE2` with embedded etcd | node with `node-role.kubernetes.io/etcd=true`, host network, `hostPath` of the server directory read-only | `https://127.0.0.1:2379`, `tls/etcd/server-ca.crt`, `client.crt`, `client.key` below `/var/lib/rancher/<k3s\|rke2>/server` |
| `K3s` without the etcd label | node with `node-role.kubernetes.io/control-plane=true`, same mount | SQLite: `db/state.db` |
| `Kubeadm` | node of a `kube-system` pod labelled `component=etcd`, host network, `hostPath` `/etc/kubernetes/pki/etcd` | `https://127.0.0.1:2379`, `ca.crt`, `healthcheck-client.crt`, `healthcheck-client.key` |
| `External` | any node, pod network | `spec.etcd.endpoints`, Secret `tlsSecretRef` |

- The pod runs as user 0 with every capability dropped, a read-only root
  file system and the `RuntimeDefault` seccomp profile; user 0 is needed
  because the key files are readable by root only. `dnsPolicy` is
  `ClusterFirstWithHostNet`. It tolerates every taint.
- etcd: the snapshot stream of the maintenance API is piped straight into
  the artifact (no file on disk). The stream ends with the SHA-256 of
  everything before it; the agent verifies that trailer while it streams
  and fails on a mismatch. The stored file is the stream as received, as
  `etcdutl snapshot restore` expects it.
- SQLite: `VACUUM INTO` a file in an `emptyDir`, opened read-only with a
  busy timeout, then `PRAGMA integrity_check`, then the file is streamed
  into the artifact. The database directory is mounted, never the single
  file: the write-ahead log next to it holds the newest state.
- `Auto` (resolved by the manager, §6.2): k3s or RKE2 by the node's
  kubelet version (`+k3s`, `+rke2`), kubeadm by the etcd static pod. If
  none matches, the control plane is not reachable from the cluster (a
  managed service): the part is `Skipped` with a warning.

### 5.3 `manifests`

`KBO_SPEC`: `ManifestsBackupSpec`. The agent's ServiceAccount may `get`
and `list` every resource.

- Discovery of every resource that supports `list` and `get`, in its
  preferred version. Lists are paged (500 per page). The archive is
  written namespace by namespace, each resource listed in each namespace;
  with more than one selected namespace a list of one object first finds
  the resources that have objects at all, with more than eight a paged
  list of the whole cluster finds the namespaces that hold objects of
  each resource, and only those are listed (an export of 300 namespaces
  then makes a few thousand list calls, not namespaces × resources). A resource that
  cannot be listed (an unavailable aggregated API, for example) is a
  warning with its name, not a failure.
- **Never exported**, unless `includedResources` names the resource
  itself (a wildcard does not count): `events` (both groups), `nodes`,
  `componentstatuses` (read-only; also never restored from older
  backups), `leases`, `endpoints`, `endpointslices`, everything of the groups
  `metrics.k8s.io`, `custom.metrics.k8s.io` and `external.metrics.k8s.io`,
  `csinodes`, `csistoragecapacities`, `volumeattachments`,
  `certificatesigningrequests`, `ipaddresses`, `servicecidrs`,
  `resourceslices`, and kbo's own `backups` and `restores` (a backup is
  described by its index, not by an object in another backup).
- **Objects left out**: Pods, ReplicaSets, Jobs and ControllerRevisions
  that have a controller owner (their owner recreates them); the ConfigMap
  `kube-root-ca.crt`; APIServices labelled
  `kube-aggregator.kubernetes.io/automanaged`; FlowSchemas and
  PriorityLevelConfigurations annotated
  `apf.kubernetes.io/autoupdate-spec: "true"`; objects labelled
  `app.kubernetes.io/managed-by: kbo` and
  `app.kubernetes.io/component: volume-snapshot` (the VolumeSnapshots
  and temporary claims of a run in progress, §5.4).
- Filters: namespaces (`*` patterns), resource types
  (`<resource>.<group>`, `<resource>`, `*.<group>`, `*`), label selector,
  `includeClusterResources`; with `spec.applications` only the objects of
  their closures (§5.6).
- **Cleaning** (`internal/clean`, on unless `cleanup.enabled: false`), a
  superset of what a "neat" manifest view removes:
  - metadata: `uid`, `resourceVersion`, `generation`, `creationTimestamp`,
    `deletionTimestamp`, `deletionGracePeriodSeconds`, `selfLink`,
    `managedFields`, `ownerReferences`, `generateName` when a name is set;
    the finalizers `kubernetes.io/pvc-protection`,
    `kubernetes.io/pv-protection`, `foregroundDeletion` and `orphan`;
  - annotations: `kubectl.kubernetes.io/last-applied-configuration`,
    `deployment.kubernetes.io/revision`,
    `control-plane.alpha.kubernetes.io/leader`,
    `pv.kubernetes.io/bind-completed`,
    `pv.kubernetes.io/bound-by-controller`,
    `volume.kubernetes.io/selected-node`,
    `volume.kubernetes.io/storage-provisioner`,
    `volume.beta.kubernetes.io/storage-provisioner`, and the keys of
    `cleanup.removeAnnotations`; labels of `cleanup.removeLabels`; an empty
    `annotations` or `labels` map is dropped;
  - `status`, unless `cleanup.keepStatus`;
  - `creationTimestamp: null` in every nested `metadata` (templates);
  - Service: `clusterIP` and `clusterIPs` unless `None`,
    `healthCheckNodePort`, `ipFamilies` and `ipFamilyPolicy` when both were
    defaulted (single stack);
  - Pod (without a controller): `nodeName`, the projected
    `kube-api-access-*` volume and its mounts, `serviceAccount` (the
    deprecated twin of `serviceAccountName`), the two default tolerations
    for `not-ready` and `unreachable` with 300 seconds;
  - PersistentVolumeClaim: `volumeName` when the claim was provisioned
    dynamically (it has a storage-provisioner annotation);
  - PersistentVolume: `claimRef.uid` and `claimRef.resourceVersion`;
  - Job: `spec.selector` and the labels `controller-uid`,
    `batch.kubernetes.io/controller-uid` in the template, unless
    `manualSelector`;
  - Secret of type `kubernetes.io/service-account-token`: `data` and the
    annotation `kubernetes.io/service-account.uid`;
  - ServiceAccount: `secrets` entries (legacy token references);
  - Namespace: `spec.finalizers`.
  Cleaning never fails on an object it does not understand: unknown
  shapes are left as they are.
- **Archive** (`tar+zstd`): one YAML file per object,
  `cluster/<group>/<resource>/<name>.yaml` and
  `namespaces/<namespace>/<group>/<resource>/<name>.yaml` (the core group
  is `core`), sorted; last entry `index.json` with one record per object
  (`group`, `version`, `kind`, `resource`, `namespace`, `name`, `path`),
  whether cleaning was applied, the resources that failed to list, and the
  cluster's version.

### 5.4 `volume-backup` and `volume-restore`

Package `internal/agent/volume`. The claim is mounted at `/data`
(read-only for a backup).

- **Selection** (manager): bound claims with `volumeMode: Filesystem` in
  the selected namespaces, matching the label selector, without the
  annotation `kbo.kubebench.io/exclude: "true"` on the claim or its
  namespace, and never a claim that a BackupStorage of type `pvc` uses.
  A selected claim that holds nothing to copy (not bound, being deleted)
  is listed as `Skipped`; one that cannot be copied (a block volume, a
  `ReadWriteOncePod` claim in use that is read live) as `Failed`, with the
  reason, because the backup then lacks data its spec asked for. Exclude
  such a claim with the annotation to get a complete backup without it.
- **Method** (manager, `spec.volumes.snapshot`; recorded as `method` in
  the status item and in the descriptor's `volume.method`, `KBO_VOLUME_METHOD`):
  - `Snapshot`: the claim is read from a CSI snapshot (below);
  - `Live`: the claim itself is mounted next to the workload.

  `IfAvailable` (the default) uses `Snapshot` when the claim can be
  snapshotted and `Live` otherwise; `Always` fails a claim that cannot be
  snapshotted (`cannot snapshot the claim: <reason>`); `Never` is always
  `Live`. A claim can be snapshotted when its PersistentVolume is a CSI
  volume, the API server serves `snapshot.storage.k8s.io/v1`, a
  VolumeSnapshotClass exists for the volume's driver
  (`volumes.snapshotClassName`, which must be the driver's; else the
  driver's class annotated `snapshot.storage.kubernetes.io/is-default-class:
  "true"`, else its first by name) and the claim or its volume names a
  StorageClass. The method is decided once per volume, when its copy
  starts.
- **Snapshot** (manager): for a claim read from a snapshot,
  1. a VolumeSnapshot `kbo-snapshot-<hash>` (the hash covers the Backup's
     UID, namespace and claim) is created in the claim's namespace, with
     the class, the claim as source, the labels
     `app.kubernetes.io/managed-by: kbo`,
     `app.kubernetes.io/component: volume-snapshot` and
     `kbo.kubebench.io/backup`, the Backup as controller owner, and the
     StorageClass and size for step 3 as annotations;
  2. the volume is `InProgress` while the snapshot is not
     `readyToUse` (it counts against `parallelism`); the run's timeout
     bounds the wait;
  3. once it is ready, a claim of the same name is created from it
     (`dataSource` the VolumeSnapshot; the StorageClass; the larger of
     the volume's capacity, the claim's request and the snapshot's
     `restoreSize`; `ReadWriteOnce`; `Filesystem`; the same labels and
     owner; annotated `kbo.kubebench.io/exclude: "true"`, so that no
     other backup selects it), and the Job that mounts it read-only. The
     Job is not pinned to a node and does not tolerate taints; the
     identity is decided from the pods of the original claim, and
     `KBO_CLAIM` names the original claim;
  4. when the Job is done, successful or not, the temporary claim and
     the VolumeSnapshot are deleted before the volume's outcome is
     recorded.

  A snapshot that reports an error, disappears, or whose VolumeSnapshot
  or temporary claim is refused (forbidden, invalid) fails the volume with
  `Always`; with `IfAvailable` both objects are deleted, the volume goes
  back to `Pending` with `method: Live`, and a Warning Event
  `SnapshotUnavailable` on the Backup says why. A volume still waiting
  for its snapshot when the run times out fails with the timeout, and its
  objects are deleted. When the run finishes, and when the Backup is
  deleted (finalizer), every VolumeSnapshot and claim labelled with the
  component and the Backup and controlled by it is deleted, so that an
  interrupted clean-up leaves nothing behind; owner references let the
  garbage collector remove the rest. VolumeSnapshots are read from the
  API server (never cached); a cluster without the API, or an operator
  that may not list VolumeSnapshotClasses, is a reason for `Live`, not
  an error.
- **Placement**: a claim read live and in use by a pod pins the Job to
  that pod's node (node affinity) and makes it tolerate every taint; an
  unused claim and a temporary claim are placed by the scheduler (the
  volume's node affinity applies). A `ReadWriteOncePod` claim that is in
  use cannot be mounted a second time.
- **Hooks** (manager, `internal/controller/hooks.go`, unless
  `spec.volumes.hooks.enabled: false`): a running pod that uses selected
  claims declares commands in annotations:

  | Annotation | Default | Meaning |
  |---|---|---|
  | `kbo.kubebench.io/pre-backup` | none | shell command run before the pod's claims are copied or snapshotted |
  | `kbo.kubebench.io/post-backup` | none | shell command run after all of them were captured (copied, failed, or snapshotted and ready to use), whatever the outcome |
  | `kbo.kubebench.io/hook-container` | the first container | container the commands run in |
  | `kbo.kubebench.io/hook-timeout` | `5m` | bound of each command, a duration from `1s` to `24h` |
  | `kbo.kubebench.io/hook-on-error` | `Fail` | a failed pre-backup hook: `Fail` marks the pod's volumes `Failed` without copying them, `Continue` copies them with a warning |

  The manager runs a command as `/bin/sh -c <command>` through the
  `pods/exec` subresource (WebSocket, SPDY as a fallback), so the
  container needs a shell. The hooks are recorded when the run is
  planned (`status.volumes.hooks`: pod, UID, container, claims, timeout,
  on-error policy; per hook its phase `Pending`, `Running`, `Succeeded`,
  `Failed` or `Skipped`, exit code, times and message); the command is
  read from the pod when it runs and is never stored. A hook fails when
  its exit status is not 0, when it times out (a pre-backup hook also at
  the run's timeout) and when the pod is gone, replaced (another UID), no
  longer running or lost the annotation. A timeout ends the exec stream,
  not the command: the process goes on in the container until it ends by
  itself. A failed hook's message holds the reason and the end of its
  output (at most 2 KiB; the volume's message at most 1 KiB) and one
  `Warning` Event `HookFailed` is emitted per failed hook (also when a
  reconcile reads a stale status and records the failure again), with
  the action `PreBackupHook` or `PostBackupHook` and the pod as its
  related object, so that the event recorder does not fold the failures
  of different hooks into one Event; the output is never logged. Invalid annotations fail the pod's hooks when
  the run is planned (`invalid hook annotations: …`, with the Event of
  each of its hooks once the start of the run is stored), with the
  policy `Fail` when `hook-on-error` is the invalid one. A `Continue` failure and every
  failed post-backup hook count as warnings of the backup; a post-backup
  hook never fails a volume.
- **Order of hooks**: the pre-backup hook of a pod runs once, before the
  copy of the first of its claims starts: before its Job, or, for a claim
  read from a snapshot, before its VolumeSnapshot is created. A claim's
  copy waits for the pre-backup hooks of every pod that uses it. The
  post-backup hook runs once, after every claim of the pod is captured,
  also after a failed pre-backup hook, which may have done half its work;
  it is skipped only when the pre-backup hook never started. A claim is
  captured
  - with the method `Live`: when its copy ended (copied, failed, or
    failed at the run's timeout), because the Job reads the files the
    workload writes;
  - with the method `Snapshot`: as soon as its VolumeSnapshot is
    `readyToUse` and the Job that reads the temporary claim restored from
    it was created (step 3 of **Snapshot**); the copy then runs from the
    temporary claim while the application already goes on. A volume that
    fails before that (the snapshot reports an error, the run times out,
    `Always` and no snapshot) is captured when it fails; one that falls
    back to `Live` (`IfAvailable`) is captured when its live copy ended.

  So with snapshots the application is paused (between its two hooks)
  only for the time it takes to cut the snapshots, not for the copy:

  | Step | `Live` | `Snapshot` |
  |---|---|---|
  | 1 | pre-backup hook | pre-backup hook |
  | 2 | Job copies the claim | VolumeSnapshot created, waited for until `readyToUse` |
  | 3 | post-backup hook | temporary claim and Job created; post-backup hook |
  | 4 | | Job copies the temporary claim; both objects deleted |

  At most `parallelism` hooks of a run run at once. A run that ended
  early, or a Backup deleted while hooks are owed, still runs the
  post-backup hooks (the finalizer waits for them). Hooks run in the
  background; one that was running when the manager stopped is unknown to
  the next manager: a pre-backup hook then counts as failed (its outcome
  is unknown), a post-backup hook runs again. Hooks should therefore be
  idempotent.
- **Identity** (`runAs`):

  | | user | capabilities added | admitted by Pod Security level |
  |---|---|---|---|
  | `Root`, backup | 0 | `DAC_OVERRIDE` | privileged, baseline |
  | `Root`, restore | 0 | `CHOWN`, `DAC_OVERRIDE`, `FOWNER`, `FSETID` | privileged, baseline |
  | `Workload` | the user, group, supplemental groups (plus the workload's `fsGroup` as a supplemental group) and SELinux options of the pod that uses the claim; 65532 when no pod does | none | all levels |

  `Auto` is `Workload` in a namespace whose
  `pod-security.kubernetes.io/enforce` label is `restricted`, else `Root`.
  Always: `allowPrivilegeEscalation: false`, capabilities `drop: [ALL]`,
  read-only root file system, `RuntimeDefault` seccomp profile, no service
  account token. `fsGroup` is never set on these pods, so the kubelet never
  changes ownership in the volume.
- **Archive** (PAX tar): directories, regular files, symbolic links, hard
  links (second and later links to one inode become link entries), FIFOs;
  owner and group IDs (numeric), mode including setuid, setgid and sticky
  bits, modification time with nanoseconds, extended attributes as
  `SCHILY.xattr.*` records (except `security.selinux`). Sockets are
  skipped; device nodes are skipped with a warning. A file that cannot be
  read is a warning and is left out; a file that shrinks while it is read
  is padded with zeros to the size in its header, with a warning; one that
  grows is cut at that size. Other file systems mounted below the volume
  are not entered. The top-level directory `lost+found` is left out.
  Warnings do not fail the volume; the first 100 are kept in the
  descriptor and the count in the status.
- **Incremental copies** (`spec.volumes.incremental`): every copy, full
  or incremental, writes its file index (§3). With `mode: Auto` the
  manager plans, per claim, a parent when the run starts (status item
  `type`, `parent`, `depth`): the newest Backup that is restorable
  (`Completed` or `PartiallyFailed`, not being deleted), in the same
  storage, of the same schedule (label `kbo.kubebench.io/schedule`; a
  Backup of no schedule only on Backups of none), not imported, whose
  copy of the claim is `Completed`, has a type (it has a file index) and
  was made of the same claim: same `claimUID` and `volumeName` (its
  PersistentVolume), so that a claim created again under the same name
  starts with a full copy. A Backup with `deletionPolicy: Retain` is
  based only on Backups with `Retain` (kept data never depends on data
  that goes with its object). When the newest candidate's copy has
  `depth + 1 >= fullEvery` (`spec.volumes.incremental.fullEvery`, which a
  schedule sets from its `spec.fullEvery`, default 7), or there is none,
  the copy is full: a restore reads at most `fullEvery` copies. Only the
  newest candidate counts; an older, shallower one is not used.
  The agent gets the parent's directory (`KBO_PARENT_BACKUP`,
  `KBO_PARENT_PREFIX`, `KBO_PARENT_TOKEN`, read only) and
  `KBO_CHANGE_DETECTION`. It reads the parent's descriptor and file index
  next to its walk of the volume (both in archive order, merged like
  sorted lists) and archives an entry only when it is new or changed:
  - a regular file is unchanged when its size, modification time, mode,
    owner and extended attributes equal the parent's entry and its change
    time and inode do too. When those match but the change time or the
    inode differ (a tool that set the time back, a volume restored from a
    snapshot), the file is read and its SHA-256 compared: the
    modification time alone is never trusted. A file whose change time
    is less than three seconds before the agent examined it (for a
    snapshot: before the VolumeSnapshot object was created, passed as
    `KBO_SNAPSHOT_TIME`) is recorded without an inode: file systems keep
    change times in ticks (up to a second), so a write right after the
    read or the snapshot could leave the change time as it was, and the
    next copy reads such an entry and compares its checksum (the clock of
    the agent's node or the API server against the file system's, which
    for NFS is the server's). `changeDetection: Content`
    reads and compares every file whose metadata matches;
  - directories, symbolic links and FIFOs are unchanged when their
    metadata and link target are; a directory whose own attributes did
    not change is not archived, what it holds is compared entry by entry;
  - a further name of a file (hard link) is archived again when it is
    new, names another first name than before, or its file is archived
    again (a restore replaces a file by a new inode, which would split
    the names);
  - a path whose type changed is new, and the old entry is in the
    deletion list, as are all entries of the parent that the walk does
    not meet (deleted, renamed, or left out with a warning now).
  The index of the copy lists the whole tree; unchanged entries keep the
  parent's checksum and layer. The Result reports the parent, the depth
  and the content bytes not stored again (`bytesSaved`); its `files` and
  `bytes` (and so the status item's) count what the copy archived, for an
  incremental copy the new and changed entries only. A parent that
  cannot be used (missing, of another claim, without file index, an index
  that does not read to the end with its checksum) makes the agent start
  over with a full copy and a warning that says why; the status then
  records `type: Full`. Hooks and snapshots are unchanged: the agent reads
  the temporary claim of a snapshot the way it reads a live claim (a
  claim restored from a snapshot may have new inodes and change times,
  which costs a read and a checksum per file, not a larger copy).
- **Restore**: the target must be empty (ignoring `lost+found`) unless
  `overwrite`; with it, files of the backup replace files with the same
  path and other files stay. Extraction is confined to the target
  (`os.Root`): absolute paths, `..` and links that lead outside are
  refused. Ownership, mode, times and extended attributes are restored
  after the content; what the pod's identity may not set is a warning. A
  corrupt chunk fails the volume; what was extracted before stays and the
  status says so: a retry of the Job that finds the claim not empty
  (filled by the attempt that failed) fails the volume with the first
  attempt's reason instead of skipping it. An incremental copy is
  restored from its chain (`KBO_CHAIN`: the parents, full copy first, each with a read token, and
  `KBO_BACKUP`): the descriptors are checked first (each copy names the
  one before as its parent with matching checksums and the next depth,
  the first is full), then the tree the newest copy stands for is
  extracted in one pass from the copies its file index names (§3), with
  the same rules as a full copy (`overwrite`, confinement); every archive
  of the chain is read to its end and verified, and a file's contents are
  checked against the index. A parent that is missing, replaced or
  damaged fails the volume with a message that names its backup.
- **Restore of some paths** (`KBO_PATHS`, a JSON list of
  `spec.volumes.items[].paths`; `KBO_TARGET_PATH`): a path is relative
  to the root of the volume, a leading or trailing `/` is ignored, and
  one with an empty, `.` or `..` element (or a NUL byte) is refused,
  never cleaned (`layout.CleanSelectedPath`). It selects the entry at
  that path and everything below it. Before anything is written the
  agent reads the file index of the tree the copy (or chain) stands for:
  a selected path it does not hold fails the volume (`the backup holds
  nothing at "<path>": nothing was restored`), and the first name of a
  selected hard link is selected with it (the archive holds the
  contents under the first name). The chain then writes only the
  selected entries and the directories on the way to them
  (`incremental.Chain.WriteTarSelected`), still reading every archive
  and the index to their end, so every checksum is verified as for a
  whole volume; each path comes in its newest version, and a path the
  newest index lacks (deleted in the chain) is not there. A copy without
  a file index (written before kbo knew them) is filtered as it is read:
  a missing path then fails the volume after the others were restored,
  and a selected hard link whose first name is not selected is left out
  with a warning. Directories on the way that the target lacks are made
  with the attributes of the backup; those it has are left as they are.
  With `overwrite` a selected entry replaces the one that exists (as for
  a whole volume); without it the entry that exists stays and is
  counted (`skippedFiles` in the Result and the status item), and the
  target need not be empty. `KBO_TARGET_PATH` is a directory below the
  mount, made when missing, through which the extraction is confined
  like through the mount itself; a whole-volume restore into it needs
  it empty unless `overwrite`. No path element, of the target directory
  or below it, is reached through a symbolic link.

### 5.5 `manifests-restore`

Package `internal/agent/restore`. `KBO_SPEC`: `RestoreSpec` plus the
stage. Its ServiceAccount is bound to `cluster-admin` (creating RBAC
objects needs it); the binding exists only when the chart value
`rbac.restore` is true (the default).

- **Stages**: `pre-volumes` (Namespaces, CustomResourceDefinitions,
  StorageClasses, PersistentVolumes, PersistentVolumeClaims),
  `post-volumes` (everything else) and `all`. The manager runs
  `pre-volumes`, then the volume restores, then `post-volumes`, so that
  workloads start on restored data.
- **Order** inside a stage: namespaces, CustomResourceDefinitions (then
  wait until each is `Established`), StorageClasses, PersistentVolumes,
  PersistentVolumeClaims, ServiceAccounts, Secrets, ConfigMaps,
  LimitRanges, ResourceQuotas, PriorityClasses, cluster and namespaced
  RBAC, Services, then the rest by resource name, workloads
  (Deployments, StatefulSets, DaemonSets, Jobs, CronJobs) after them,
  admission webhook configurations and APIServices last.
- **Selection**: the namespace filter and `namespaceMapping` of the spec;
  the namespaces `kube-system`, `kube-public`, `kube-node-lease` and the
  operator namespace only when `includedNamespaces` names them. Cluster
  resources by `clusterResources`: `Auto` restores Namespaces, the
  CustomResourceDefinitions of restored custom resources and statically
  provisioned PersistentVolumes bound to restored claims; `All` everything
  that passes the resource filter; `None` only Namespaces.
  Dynamically provisioned PersistentVolumes are never restored.
- **kbo's own objects**, every kind of the group `kbo.kubebench.io`
  (BackupStorages and BackupSchedules; Backups and Restores are never
  exported) and the CustomResourceDefinitions `*.kbo.kubebench.io`, are
  exported like any object but restored only when `includedResources`
  names their resource type itself (`backupschedules.kbo.kubebench.io`,
  `backupschedules`, `customresourcedefinitions`; a wildcard does not
  count), with the cluster-resource policy that selects them. They
  belong to the operator that runs the restore, as it is configured
  now: a storage or a schedule from a backup describes the cluster as it
  was (a schedule brought back onto a read-only storage fails every
  run), and the definitions of an older kbo would replace the current
  ones with `Update`. A kbo object that `manifests.includedObjects` names
  counts as one whose type is named, for that object alone (a named
  cluster-scoped object needs only `Auto`, below); the definitions of
  kbo's kinds are not restored as what it needs, only when they are
  named themselves.
- **Named objects** (`manifests.includedObjects`: `group`, where `core`
  is the core group and empty any group; `kind`, in any case;
  `namespace`, before the mapping; `name`): an object is restored when
  it is named and passes the namespace filter, the resource filter and
  the label selector; with what it needs (its Namespace, the definition
  of a custom resource, the statically provisioned volume of a claim)
  as above. Only the Namespaces of named objects, or named Namespaces,
  are restored. A named cluster-scoped object is restored with
  `clusterResources` `Auto` or `All`, not `None`. Naming an object of a
  system namespace or the operator namespace counts as naming the
  namespace. A named object the filters leave out is reported as
  `skipped` with the reason, in the stage of its group; a reference
  that matches nothing in the archive's index as `failed` (`the backup
  holds no such object`, the report's `resource` is the kind as named),
  once, in the first stage of the run.
- Every object is cleaned again (§5.3) whatever the backup did, gets the
  label `kbo.kubebench.io/restore: <restore>`, and with a namespace
  mapping its `metadata.namespace`, the `namespace` of RoleBinding and
  ClusterRoleBinding subjects, of a PersistentVolume's `claimRef` and
  the annotation `meta.helm.sh/release-namespace` are rewritten. A
  mapping that would move the storage of a Helm release is refused
  (§5.6).
- **Existing objects**: `Skip` leaves them; `Update` applies the backed-up
  object with server-side apply (field manager `kbo`, forced).
- A refused object is counted as failed with the API server's message and
  does not stop the run. The report (`layout.Report`) lists the outcome
  per object, failures first, at most 20 000 entries. A report that
  cannot be written (a read-only storage) is a warning, and the agent's
  result says why (`the report could not be written: the storage is
  read-only`); the manager keeps it in `status.manifests.message`, and
  in `status.message` of a Restore that failed nothing.

### 5.6 Applications

Package `internal/application`. `spec.applications` of a Backup (and of
a BackupSchedule's template) names up to 16 applications; each is a
workload (`kind`: `Deployment`, `StatefulSet`, `DaemonSet`, `CronJob` or
`Job`, with `namespace` and `name`) or a Helm release
(`helmRelease: {namespace, name}`), never both (CEL). With applications
the manifests and volumes parts store only the **union of their
closures**:

- **Closure of a workload**: the object; the ConfigMaps and Secrets its
  pod template names (volumes, projected volumes, CSI
  `nodePublishSecretRef`, `envFrom`, `env[].valueFrom`,
  `imagePullSecrets`, of containers, init containers and ephemeral
  containers; for a CronJob the template of its `jobTemplate`); its
  ServiceAccount (`default` when none is named) and that account's
  `imagePullSecrets`; the RoleBindings of any namespace with the account
  as a subject and the Roles they refer to; the claims its pods mount, and
  for a StatefulSet the existing claims of its `volumeClaimTemplates`
  (`<template>-<statefulset>-<ordinal>`, whatever the number of
  replicas); the Services of its namespace whose non-empty selector
  matches the labels of its pod template, the Ingresses of the namespace
  that route to one of them (with their TLS Secrets) and the HTTPRoutes of
  any namespace whose `backendRefs` name one of them, when these APIs are
  served; the HorizontalPodAutoscalers whose `scaleTargetRef` is the
  workload; the PodDisruptionBudgets and NetworkPolicies of the namespace
  whose selector matches its pod labels (an empty selector matches every
  pod). With `includeClusterResources` (default true) also the
  ClusterRoleBindings with the account as a subject, the ClusterRoles of
  these and of the RoleBindings, the PersistentVolumes of its claims, and
  the PriorityClass (unless a reserved `system-` one) and RuntimeClass of
  its pod template. Never Pods, ReplicaSets, ControllerRevisions,
  Endpoints, EndpointSlices, Events or Leases, and never the roles and
  bindings the API server makes itself (label
  `kubernetes.io/bootstrapping: rbac-defaults`, such as `cluster-admin`,
  `edit`, `view` and `system:*`): every application shares them, and a
  restored copy would overwrite them for all.
- **Namespaces**: with `includeClusterResources` the closure of every
  application also holds the Namespace objects of the namespaces its
  objects are in, so that a restore recreates them with their labels and
  annotations (for example the Pod Security level).
- **Closure of a Helm release**: every object, in any namespace, whose
  annotations `meta.helm.sh/release-name` and
  `meta.helm.sh/release-namespace` name the release (cluster-scoped ones
  only with `includeClusterResources`); the release's storage in its
  namespace: the Secrets labelled `owner=helm,name=<release>` of type
  `helm.sh/release.v1` (and ConfigMaps with these labels, for the
  ConfigMap driver), every revision, so that `helm list`, `upgrade` and
  `rollback` work after a restore; and the closure of every workload of
  the release. CustomResourceDefinitions installed from a chart's
  `crds/` directory carry no Helm annotations and are not part of it.
  A resource type that cannot be listed while looking for the release's
  objects is a warning.
- **Filters**: the closure is computed from the cluster as it is, without
  the filters; then the filters of each part decide what of it is stored.
  An object of the union is exported only when the manifests part would
  export it without applications too (namespace filter, resource filter
  with its never-exported types, label selector,
  `includeClusterResources`, the objects left out of §5.3); a claim of
  the union is copied only when the volumes part would select it without
  applications (§5.4: namespace filter, label selector, exclusion
  annotations, bound, not a backup destination). Applications only ever
  narrow a selection. The datastore part is not affected: an application
  backup normally sets `etcd.enabled: false`.
- **Who reads what**: the manifests agent resolves the whole closure with
  its own permissions (`KBO_APPLICATIONS`: the applications as JSON),
  listing every readable type once for Helm releases. The manager reads
  only workloads and claims (it may `get` and `list` Deployments,
  StatefulSets, DaemonSets, Jobs and CronJobs) and plans exactly the
  claims of the union: the claims of a closure follow from workloads and
  claims alone, so both arrive at the same claims, and hooks, snapshots
  and incremental copies work on them as on any other selection. The
  resolution is deterministic: the same cluster gives the same closure.
- **Missing applications**: a workload that does not exist, or a release
  with neither a storage Secret nor an annotated object, fails the
  manifests part with a message naming it. The manager fails the volumes
  part for a missing workload; a release of which it sees no workload and
  no claim fails it only when the manifests part is off (the manager may
  not read Secrets; the manifests part decides whether the release
  exists). A workload or claim type the manager cannot list while looking
  for a release's objects fails the volumes part too, instead of leaving
  the release's claims out. An export that stores no object of the applications at all
  (the filters left nothing) fails too; an application of which nothing
  is stored is a warning. A volumes part without a claim in the union
  completes with a message saying so.
- **Status**: `status.applications` has one entry per application, in the
  order of the spec: `application` (`Deployment shop/web`,
  `HelmRelease shop/web`), `objects` (stored objects per kind, for
  example `ConfigMap=1, Deployment=1, Secret=2`, from the manifests
  agent, cut to 150 bytes in its result) and `claims` (planned claims of
  the application).
- **Restore**: nothing is special about the restore of an application
  backup: its filters and `namespaceMapping` work as for any backup, and
  the Namespace objects of the closure are restored like any other (an
  application backup without `includeClusterResources` has none, and its
  namespaces are created bare). A `namespaceMapping`
  that would move the storage of a Helm release (a Secret or ConfigMap
  `sh.helm.release.v1.*` the filters select) to another namespace is
  refused before anything is applied: Helm keeps the namespace inside the
  release record and in the manifests of every revision. Objects that
  move get their `meta.helm.sh/release-namespace` annotation rewritten
  to the new namespace.

## 6. Controllers

Package `internal/controller`. The manager caches kbo's kinds and, in
every namespace, the Jobs labelled `app.kubernetes.io/managed-by=kbo`;
pods, claims, volumes, namespaces, nodes, VolumeSnapshots and
VolumeSnapshotClasses are read from the API server when needed, not
cached.

### 6.1 BackupStorage

1. Validate the references (credentials Secret with both keys, CA bundle
   key, claim; for Azure exactly one of `accountKey` and a well-formed
   `sasToken`; for GCS a `serviceAccountKey` of the type
   `service_account`; for SFTP a `password` or a `privateKey` without a
   passphrase, and `knownHosts` with a key for the server). A missing
   one: `Ready=False`, reason `SecretNotFound` or `ClaimNotFound`; an
   unusable one `SecretInvalid` or `KnownHostsInvalid`.
2. Ensure the gateway Secret, the storage's entries in `kbo-read-access`
   (§4), the NFS volume pair, the Deployment and the Service. The pod template carries a checksum of everything it depends
   on, so a change of credentials restarts the gateway. The Deployment's
   annotation `kbo.kubebench.io/template-hash` is a hash of the pod
   template the operator wrote, the one that runs.
3. **Gateway updates wait for runs.** A restart of the gateway breaks
   every transfer in flight, and no agent resumes one (agents of 0.6.0
   and later wait for a restarting gateway before their first request;
   older ones do not). So a new pod template (a new version of kbo, a
   changed spec, Secret or CA bundle, a renewed certificate) waits while
   runs use the storage:
   - The runs: the storage's Backups that have not finished (`Pending`,
     `InProgress`; a `Deleting` Backup is no run), the unfinished Restores
     of its Backups, and its agent Jobs that have not ended (label
     `kbo.kubebench.io/storage`, which Jobs of every version carry), also
     those of a run that ended or is gone.
   - Only a gateway that serves keeps its template: the Deployment exists
     and has an available pod. The first gateway of a storage is created
     at once, and one whose pod is gone or not ready (its storage fails
     the probe, for example with credentials that were revoked) is updated
     at once. A pod that crashes is restarted as usual, with the template
     that runs.
   - While the update waits, the Deployment keeps the pod template that
     runs and its template hash; the rest of it is applied, which
     restarts no pod. A Deployment without the annotation (written by an
     earlier version) counts as changed. A certificate due for renewal
     stays while it is valid for more than an hour, since clients trust
     only the certificate in the gateway's Secret; one that had to be
     replaced rolls out at once. The import scan (5.) waits too, because
     the gateway that runs may read another prefix, bucket or key than
     the spec names.
   - The condition `GatewayUpToDate` is `False` with reason
     `WaitingForRuns`, and the status message of a ready storage is
     `A gateway update waits for <n> runs: <kind> <name>, …. It rolls out
     when no run uses the storage any more, at the latest at <time>` (five
     runs named at most). A Normal Event `WaitingForRuns` is recorded when
     the update begins to wait, and `GatewayUpdated` when it rolls out.
     The storage looks at its runs every 10 seconds while an update waits.
   - The bound: the longest `spec.timeout` of the runs that use the
     storage, at least the default of 6h, counted from when the update
     began to wait (the condition's `lastTransitionTime`, which survives a
     restart of the operator). Every run that used the storage then ends
     within its timeout; one that has not is stuck. At the bound the
     update rolls out with a Warning Event `GatewayUpdateForced`. A
     storage that has a run at every look gets its update at the bound
     as well.
   - Runs that start meanwhile use the gateway that runs. Its protocol
     (§4) is the same from 0.4 on: paths, methods, the checksum trailer,
     error codes, tokens and the JSON documents. Later versions changed
     only what a gateway does inside (the reader key, its bandwidth
     limit, stricter checks of claims, downloads written in smaller
     pieces), so agents and the operator of this version work with a
     gateway of 0.4 or later. A gateway of 0.4 has no reader key:
     read tokens (`kbo-read-access`, the MCP server) are refused until it
     is updated.
4. `Ready` follows the Deployment's availability; when it is not ready the
   message is the gateway's probe error (`/v1/status` of the running pod,
   §4: `The storage cannot be used: …`, reason `StorageUnavailable`) or
   the pod's waiting reason (for example a failed mount). A `Warning`
   Event with the reason is emitted when a ready storage stops being
   ready, and when the reason changes to one other than a starting
   gateway (`GatewayNotReady`), also for a storage that was never ready.
5. **Import**: every `syncPeriod` (default 10m, `0s` off), and at once
   when the storage is ready after its spec changed or after another
   problem, list `backups/`; for
   every directory with an index and without a Backup
   object, create the Backup from the index (its `storageRef` set to this
   storage, label `kbo.kubebench.io/imported: "true"`) and set its status
   from the index. `status.backups` counts the indexes. A Backup the
   scan imported (label `imported`, `deletionPolicy: Retain`, this
   `storageRef`) whose directory or index the storage no longer holds
   (the cluster that took it deleted it) is deleted with an
   `ImportRemoved` Event; with `Retain` that touches no data, and Backups
   this cluster took are never removed so. An index that is
   an age file (it starts with the age header) read by a storage without
   `spec.encryption` is an encrypted backup read without its key: the
   storage is then `Ready=False` with reason `EncryptionKeyMissing`
   (`The storage holds encrypted backups (<n> found), but this
   BackupStorage has no key: set spec.encryption with the key that
   encrypted them`) until a scan finds none or the spec changes, instead
   of failing each import on the ciphertext.
6. Deletion: the finalizer deletes the Backup objects that reference the
   storage, without touching stored data, removes the storage's entries
   from `kbo-read-access`, then lets the owned objects go.
   Deleting a BackupStorage never deletes data.

### 6.2 Backup

1. New: resolve the storage. Missing or not ready: `Pending` with the
   reason, retried. Read-only storage: `Failed`. An index with the same
   name already in the storage: `Failed` (nothing is overwritten).
2. Plan: resolve the etcd distribution, list the claims (§5.4; with
   applications only those of their closures, §5.6) with their
   UID and PersistentVolume, choose the parent of each incremental copy
   (§5.4). Record the plan in the status, set `InProgress`. The status
   lists every volume and must fit in one object (etcd stores at most
   1.5 MiB by default): a plan that leaves less than 256 bytes per
   volume still to be copied and 512 per pod with hooks below 1.25 MiB
   fails the run at once (`the run selects <n> volumes: …`; roughly 2 000
   to 3 000 volumes, depending on the length of their names), and a
   status that would grow beyond 1.25 MiB is stored with the messages of
   its volumes and hooks cut to 128 bytes (the index keeps them whole).
3. Run: the etcd and manifests Jobs at once, the volumes
   `parallelism` at a time, each after the pre-backup hooks of the pods
   that use its claim (a volume read from a snapshot first waits for its
   snapshot); post-backup hooks once their pod's claims are captured: the
   copy ended, or the snapshot is ready to use (§5.4). The volume part
   ends when its claims and its hooks ended. A Job has `backoffLimit: 1`, an
   `activeDeadlineSeconds` from the backup's timeout and
   `ttlSecondsAfterFinished` of one day; its owner is the Backup. Its pod
   has the resources of its part (`spec.etcd`, `spec.manifests` or
   `spec.volumes` `.resources`, else the manager's `--agent-resources`),
   the run's `priorityClassName` (else `--agent-priority-class-name`) and
   `KBO_COMPRESSION` from `spec.compression`. With `spec.bandwidth` the
   agent gets a share in `KBO_BANDWIDTH` and in the annotation
   `kbo.kubebench.io/bandwidth` of the Job and its pod (a quantity): the
   limit divided by the number of the run's agents that can still run at
   the same time when the Job is created, from the status: one for the
   snapshot and one for the export while they are not final, plus the
   smaller of `parallelism` and the volumes not final. That number never
   grows during a run, so every running agent holds at most limit/n
   while at most n agents run: together they stay within the limit, and
   later agents get larger shares. Results
   come from the termination message of the Job's last pod; a pod that
   died without one fails the part with the pod's reason (OOMKilled,
   deadline exceeded, a rejected pod with the admission message).
4. Finish when every part is final: write the index through the gateway,
   set the phase, `completionTime`, `expiresAt` (start + `ttl`), sizes and
   conditions, emit an Event, delete the succeeded Jobs and any that
   still run (a finished run reads no Job; failed ones stay for
   inspection). The index (and
   `status.formatVersion`) has format 2 when an incremental volume copy
   completed, else 1. Before the index,
   the VolumeSnapshots and temporary claims of the run that still exist
   are deleted (§5.4), and so is what a failed part stored before it
   failed (best effort). `Failed` (no part completed) removes what was
   stored; when the storage cannot be reached then, the finished run
   removes it once the storage is ready again, and `status.path` is
   cleared when nothing is left. An index that cannot be written is
   tried again every few seconds until the run's timeout, then the run
   is `Failed`.
   While the storage cannot be reached during a run (the index of the
   run cannot be looked for, see below), nothing new starts: no Job and
   no pre-backup hook; the Jobs that run are still read and the
   post-backup hooks they owe still run. At the timeout the run is
   `Failed`. The manager never resumes a run blind: when the index of the
   run is already in the storage (a datastore restored from a snapshot
   taken during the run), the run takes the status of that index. Its
   Jobs that still run in the snapshot are deleted then: the kubelet
   finds their pods again and would run the agents once more (their
   writers would refuse the finished artifacts anyway, §3).
5. `ttl` expired: the Backup object is deleted.
6. Deletion (finalizer): the run's VolumeSnapshots and temporary claims
   are deleted; a run in progress deletes its Jobs that have not finished
   and waits, at most two minutes, for their pods to end, so that no
   agent writes into the directory after it was deleted; then, with `deletionPolicy: Delete`, the directory of
   the backup is deleted through the gateway first; this waits while the
   storage is not ready. It is skipped when the storage is gone, being
   deleted or read-only, or when the Backup carries the annotation
   `kbo.kubebench.io/skip-data-deletion: "true"`.
7. **Chains** (the rule that keeps incremental copies restorable): a
   Backup's data is not deleted while another Backup object of the same
   storage depends on it, that is lists it as the `parent` of a volume
   copy that is not `Failed` or `Skipped` (a copy in progress included),
   unless that Backup's run is `Failed` (it holds no data, whatever its
   copies were left at when the run ended early). Its deletion then waits in phase `Deleting` with the message
   `incremental volume copies of Backup <names> are based on this
   backup's data; it is deleted when they are gone` and a `DeletionWaits`
   Event (of type `Normal` when every dependent is being deleted as well,
   as when retention deletes a whole chain; `Warning` otherwise), and goes on when the last dependent object is gone (a deleted
   Backup wakes its parents). This covers `kubectl delete`, `ttl` (an
   expired parent goes when its dependents have) and retention (§6.3).
   Children never wait for their parents, so nothing waits in a circle.
   The rule holds for every Backup with `deletionPolicy: Delete`, also
   when its data would be kept this time (the skip annotation, a storage
   that is gone, being deleted or read-only): its object is what holds
   back the deletion of its own parents, which its dependents need as
   well. Only `deletionPolicy: Retain` never waits: a `Retain` Backup is
   based only on `Retain` Backups (§5.4), so data that is kept never
   depends on data that goes. The dependents are listed from the API
   server, not from the manager's cache, and a run stores its plan (the
   parents) before it starts a Job; when the Job starts, a parent that is
   gone or being deleted by then makes the copy a full one. So a parent
   is either seen as needed by its deletion, or not read at all. A
   dependent that itself goes with its data kept by the skip annotation
   no longer holds its parents back: its kept data then cannot be
   restored once a parent is deleted. Dependencies are those of
   the Backup objects of this cluster; a backup imported elsewhere (with
   `Retain`) does not hold back the deletion here, and its restore then
   fails with a message that names the missing parent.

### 6.3 BackupSchedule

Cron (five fields or descriptors) in `timeZone`. At a scheduled time one
Backup is created from the template, labelled
`kbo.kubebench.io/schedule: <name>`; it is not owned by the schedule, so
deleting a schedule keeps its backups. Missed times (manager down,
schedule suspended) run once, for the latest missed time, unless
`startingDeadlineSeconds` has passed. `Forbid` skips a run while a Backup
of the schedule is in progress. Every Backup of the schedule gets
`spec.volumes.incremental.fullEvery` from the schedule's `spec.fullEvery`
(default 7), whatever the template says. After every finished Backup the
retention (`internal/retention`) deletes what no rule keeps; a Backup
that a kept or running Backup depends on (the `parent` of one of its
volume copies, and so on up the chain) is kept as well, whatever its
phase, so retention never deletes data a kept backup needs. With
`keepLast: N` a schedule therefore holds up to `N + fullEvery - 1`
Backups.

### 6.4 Restore

`Pending` until the Backup is restorable and its storage ready; then the
stages of §5.5 with the volume restores in between. For an incremental
volume copy the manager follows the parents through the descriptors in
the storage, not through Backup objects (an imported Backup finds its
chain although the objects of its parents were never imported or expired;
a chain that is broken fails the volume with the backup it misses), and
gives the agent a read token per copy of the chain (§5.4). Volumes are the
completed volume entries of the Backup's status whose namespace is
selected (a system namespace or the operator's only when named in
`includedNamespaces`, `volumes.items` or, without items, by a claim in
`manifests.includedObjects`); with `manifests.includedObjects` only
those of the claims it names. With `volumes.items` they are exactly the
items, each planned under its target, `<mapped namespace>/<targetClaim
or claim>` (`sourceNamespace`, `sourceClaim` in the status when they
differ): an item whose namespace the filter leaves out is `Skipped`,
one whose claim the backup did not copy completely is `Failed` (`the
backup holds no completed copy of claim …`), and a plan in which two
items restore into one claim (two namespaces mapped onto one) fails
the run before it starts. The Job runs in the target's namespace,
mounts the target claim and gets `KBO_PATHS` and `KBO_TARGET_PATH` of
its item, and read tokens for the copy of the source claim and its
chain only. The target claim must exist (after `pre-volumes`), must not be
being deleted, must not be a block volume and must not be in use by a
pod; otherwise the volume is `Failed` with the reason. A claim (or
target directory) that holds files while `volumes.overwrite` is not
set is the one case of `Skipped` for a whole-volume restore (the agent
reports it, §5.4).
`Completed`, `PartiallyFailed` or `Failed` like a Backup.
Jobs get resources, priority class and bandwidth as in §6.2: the
object restore from `spec.manifests.resources` and the whole
`spec.bandwidth`, since it never runs beside a volume agent; a volume
agent from `spec.volumes.resources` and the limit divided by the smaller
of `parallelism` and the volumes not final; an item of `volumes.items`
planned `Skipped` or `Failed` is final from the start and takes no share.

## 7. Command line tool

`kbo storage` reads a storage directly (`--s3-endpoint`, `--s3-bucket`,
`--s3-region`, `--s3-addressing-style`, `--s3-ca-file`, credentials from
`AWS_ACCESS_KEY_ID`, `AWS_SECRET_ACCESS_KEY` and `AWS_SESSION_TOKEN`; or
`--azure-account`, `--azure-container`, `--azure-endpoint` with
`AZURE_STORAGE_KEY` or `AZURE_STORAGE_SAS_TOKEN`; or `--gcs-bucket`,
`--gcs-endpoint`, `--gcs-credentials-file` (default
`GOOGLE_APPLICATION_CREDENTIALS`); or `--sftp-host`, `--sftp-port`,
`--sftp-path`, `--sftp-user`, `--sftp-private-key`, the required
`--sftp-known-hosts` and `KBO_SFTP_PASSWORD`; or `--dir`; exactly one of
them; `--prefix`). With `--age-identity <file>` it decrypts a
storage with `spec.encryption` with those identities, and
`--encrypted-only` then refuses unencrypted objects like
`readUnencrypted: false`. Without `--age-identity` an encrypted index
(an age file) is reported as an encrypted backup, with the flag to pass,
not as an invalid index:

- `list` — the backups with phase, time and size;
- `show <backup>` — its parts and volumes;
- `verify <backup>` — read every chunk and check every checksum, also of
  the file indexes and deletion lists; for an incremental volume copy also
  find its chain in the storage and read the whole tree from it;
- `download <backup> etcd|manifests|volume/<namespace>/<claim> -o <file>`
  — the verified, decompressed data: the snapshot file or the tar archive.
  A volume is always the whole tree: for an incremental copy the chain is
  merged into the archive a full copy would be (`internal/incremental`);
  when a parent is missing the command fails, names the chain as far as
  it was found and the parent it misses;
- `keygen` — print a new post-quantum age identity, with its public key
  as a comment; it reads no storage.

It is how a datastore snapshot reaches a control-plane node when the
cluster is gone.

## 8. Security model

| Pod | Namespace | Kubernetes API | Storage | Privileges |
|---|---|---|---|---|
| manager | operator | kbo kinds, Jobs everywhere, gateway objects, read of pods, claims, volumes, namespaces, nodes, `pods/exec` for hooks; VolumeSnapshots and temporary claims in the claims' namespaces, read of VolumeSnapshotClasses | through the gateway, short-lived admin tokens | non-root, restricted |
| gateway | operator | none | credentials or mount | non-root, restricted |
| etcd agent | operator | none | token for one directory | user 0 without capabilities, host network, one `hostPath` (read-only) |
| manifests agent | operator | read everything | token for one directory | non-root, restricted |
| manifests-restore agent | operator | `cluster-admin` | read token, report token | non-root, restricted |
| volume agents | the claim's | none | token for one directory; incremental copies also read tokens for the directories of the same claim's copies they are based on | §5.4 |
| MCP server | operator (chart) | read kbo kinds (writes with `allowWrite`), `get` on Secret `kbo-read-access` | read tokens it signs with a reader key, one artifact directory | non-root, restricted |

- The operator namespace needs the `privileged` Pod Security level for the
  etcd agent; every other pod there meets `restricted`.
- A token is visible to whoever may read pods in the agent's namespace. It
  is limited to one artifact directory of one backup and expires one hour
  after the run's timeout; it cannot be revoked earlier.
- The operator reads an agent's result (termination message) only from a
  pod whose controller is the agent's Job, never from any pod that only
  carries the Job's name label.
- Whoever may create a Backup can copy every Secret and volume of the
  cluster to a storage; whoever may create a BackupStorage chooses where.
  Both are cluster-scoped kinds: grant them like `cluster-admin`.
- Hooks: the manager may exec into any pod, but runs only the command a
  pod's own annotations declare, in that pod, during a backup that
  selects one of its claims. Whoever may annotate a pod can thereby have
  a command run in it without the `pods/exec` right; it runs with the
  pod's identity, which they control already. The chart value
  `rbac.hooks: false` withholds `pods/exec` (every hook then fails).

## 9. Distribution and tests

- Chart `charts/kbo`; `deploy/kubernetes/kbo.yaml` is rendered from it
  (`make manifests`) and creates the namespace with its Pod Security
  labels. CRDs are generated by controller-gen into `config/crd` and
  copied into the chart.
- Unit tests next to the code; every `store.Store` implementation passes
  `store/storetest`: the Azure, GCS and SFTP stores against emulators in
  Docker (images pinned by digest; skipped without Docker or with
  `KBO_TEST_DOCKER=0`; host ports within `KBO_TEST_PORTS`, such as
  `23820-23829`, when it is set), plain and encrypted. Controllers are
  tested with a fake client and the status subresource.
- End-to-end tests (`test/e2e`, `make e2e`) run on k3d with an S3 server
  and an NFS server in containers: backup and restore of a workload with
  a `local-path` volume to each destination type, hooks (order, `Fail`
  and `Continue`), the SQLite and the
  embedded etcd datastore, schedule and retention, import into a second
  cluster. `make e2e-incremental` (`test/e2e/incremental.sh`) runs a
  schedule with incremental copies: a full copy, two incremental ones with
  changes in between that must be much smaller, a restore whose tree must
  equal the live volume, `kbo storage verify` and `download` of the chain,
  retention deleting an old chain while keeping the parent of the newest
  backup, and a parent's deletion waiting for its dependent.
  `make e2e-selective-restore` (`test/e2e/selective-restore.sh`) backs
  up an application in full and incrementally, damages two files and
  deletes a ConfigMap, restores the ConfigMap alone and the two files
  from the chain in place and into another claim, and checks the
  checksums, that every other file keeps its inode and time, that a
  missing object and a path deleted in the chain are reported, a
  restore without overwrite, and the full copy of a deleted file; the
  object is restored at the smallest bandwidth, and the two files by two
  volume agents that share `512Ki` equally.
  `make e2e-limits` (`test/e2e/limits.sh`) backs up 200 MiB at `10Mi`
  and restores it at `10Mi`, checking the rate at the gateway and that
  the agent pods carry their share, priority class and resources; three
  agents of one backup share `30Mi` equally, and less than `64Ki` is
  refused.
  `make e2e-snapshots` (`test/e2e/snapshots.sh`) installs the
  snapshot API, its controller and the CSI hostpath driver and backs up a
  CSI claim from a snapshot next to a `local-path` claim read live, then
  checks that timeouts and deletions leave no VolumeSnapshot or claim.
  `make e2e-drill` (`test/e2e/drill.sh`, about 13 minutes) is a
  disaster-recovery drill: PostgreSQL with freeze hooks and a writer, a
  file writer, RBAC, an Ingress and custom resources; a schedule with
  incremental copies to an encrypted storage; the cluster deleted; a new
  cluster imports the backups and restores everything from the newest
  incremental backup (the rows, the files and the objects must equal the
  final state, the database passes amcheck) and an older backup into
  another namespace (exactly the rows written before its freeze).
  `make e2e-destinations` (`test/e2e/destinations.sh`) runs emulators of
  Azure Blob Storage and Google Cloud Storage (with a stand-in token
  endpoint for its service account key) and an SFTP server on the
  cluster's network: one storage of each and an encrypted SFTP storage
  back up and restore a namespace with a claim, `kbo storage verify`
  checks each backup, a wrong host key pin keeps a storage from being
  ready, and deleting the backups deletes their data.
  `make e2e-upgrade` (`test/e2e/upgrade.sh`) installs an older release
  (`KBO_UPGRADE_FROM`, default v0.4.0) built from its tag, takes backups
  to S3 and NFS, plain and encrypted, upgrades with `helm upgrade
  --reuse-values` during a slow backup of the older release, which
  finishes on its old gateway while the storage shows the waiting
  update, and checks the old backups,
  the switch to incremental copies, the old binary's refusal of format 2,
  agents waiting for a restarting gateway, metrics and the alert rules in
  a Prometheus.
  `make e2e-chaos` (`test/e2e/chaos.sh`) injects faults into backups and
  restores in progress (killed manager, leader and gateway pods, S3 down
  for a while and past the timeout, the NFS server off the network, a
  full export, a deleted Job or Backup, a stopped node, wrong credentials,
  a damaged chunk, a stopped API server) and checks that no backup claims
  data that does not verify, no restore claims data it did not restore,
  every run ends, nothing is left behind, owed post-backup hooks run and
  the next run works.
  `make e2e-kubeadm` (`test/e2e/kubeadm.sh`) runs on a kind cluster,
  which kubeadm sets up (a static-pod etcd with kubeadm's PKI): a
  `local-path` claim backed up and restored with its namespace, a
  datastore backup detected as kubeadm and read by `etcdutl`, and the
  kubeadm datastore restore of `docs/deployment.md` run in the nodes,
  after which the stored snapshot must be unchanged.
