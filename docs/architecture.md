# Architecture

kbo is one Go binary, `kbo`, in one image. In the cluster it runs as the
**manager** (the controllers), one **storage gateway** per BackupStorage,
and short-lived **agents** as Jobs that take or restore one part of a
backup. The property that shapes everything: the gateway is the only pod
that holds a storage's credentials or mounts it, and every other pod
reaches the storage through it with a token for one directory.

```
  BackupStorage   Backup   BackupSchedule   Restore      (kbo.kubebench.io, cluster-scoped)
        │            │            │             │
        ▼            ▼            ▼             ▼
  ┌──────────────────────────────────────────────────────┐
  │ manager (Deployment, operator namespace)              │
  │ storage · backup · schedule · restore controllers     │
  │ signs tokens · issues the gateway certificate         │
  └───────┬──────────────────────────┬────────────────────┘
          │ creates                  │ creates Jobs
          ▼                          ▼
  ┌────────────────────┐   ┌────────────────────────────────────────┐
  │ kbo-gateway-<name> │   │ agents                                  │
  │ Deployment+Service │◄──┤ etcd ············ control-plane node     │
  │ HTTPS :8443        │   │ manifests ······· operator namespace     │
  │ TLS 1.3, tokens    │   │ manifests-restore operator namespace     │
  └─────────┬──────────┘   │ volume-backup ··· namespace of the claim │
            │ credentials  │ volume-restore ·· namespace of the claim │
            │ or mount     └────────────────────────────────────────┘
            ▼
  S3-compatible bucket │ Azure container │ GCS bucket │ SFTP directory
  NFS export │ PersistentVolumeClaim
  <prefix>/backups/<backup>/{kbo-backup.json, etcd/, manifests/, volumes/}
```

The implementation contract is [`design.md`](design.md); section numbers
below (§n) refer to it.

## Commands

| Command | Runs as | Purpose |
|---|---|---|
| `kbo manager` | Deployment `kbo` in the operator namespace | the controllers |
| `kbo gateway` | Deployment `kbo-gateway-<storage>` in the operator namespace | the storage gateway |
| `kbo agent etcd` | Job on a control-plane node, operator namespace | datastore snapshot |
| `kbo agent manifests` | Job, operator namespace | manifest export |
| `kbo agent volume-backup` | Job in the namespace of the claim | archive one volume |
| `kbo agent volume-restore` | Job in the namespace of the claim | fill one volume |
| `kbo agent manifests-restore` | Job, operator namespace | apply manifests |
| `kbo storage …` | any machine | list, show, verify and download backups without a cluster; make an encryption key |
| `kbo mcp` | any machine, or the Deployment `kbo-mcp` of the chart (`mcp.enabled`) | kbo's tools for AI assistants over the Model Context Protocol ([mcp.md](mcp.md)) |
| `kbo version` | | print the version |

The operator namespace is the namespace the manager runs in (`kbo-system`
in the chart and the manifests). Secrets and claims that kbo objects name
are read from it.

## Packages

| Package | Responsibility |
|---|---|
| `api/v1alpha1` | The four kinds, their defaults, validation markers, labels, annotations and condition types |
| `cmd/kbo` | The commands; flag parsing, logging and the start of the manager, the gateway and the agents |
| `internal/controller` | The reconcilers, the pods they create, the datastore plan, volume selection and agent identity, the gateway's certificate and tokens, the reading of agent results |
| `internal/gateway` | The gateway's HTTP protocol, server, client and HMAC tokens |
| `internal/limit` | The token bucket that bounds the transfers of an agent or a gateway (`spec.bandwidth`, `spec.gateway.bandwidth`) |
| `internal/agent` | The result an agent writes to its termination message |
| `internal/agent/etcd` | The etcd snapshot stream and the SQLite copy |
| `internal/agent/manifests` | Discovery, paged listing, the archive of cleaned objects and its index |
| `internal/agent/volume` | The PAX archive of a volume with its file index, incremental copies against a parent's index, and the confined extraction |
| `internal/incremental` | Chains of incremental volume copies: finding and checking them, and writing the tree of the newest copy as one tar archive |
| `internal/agent/restore` | The restore plan, object order, namespace mapping, apply and the report |
| `internal/application` | The closures of the applications of a Backup (`spec.applications`) |
| `internal/clean` | Cleaning of exported objects (general and per kind) |
| `internal/filter` | Namespace and resource-type filters |
| `internal/retention` | Which backups of a schedule are kept |
| `internal/artifact` | Writing and reading an artifact: SHA-256, zstd, chunks, descriptor |
| `internal/layout` | The storage format: paths, index, descriptor, report, file index and deletion list, format versions |
| `internal/store` | The `Store` interface and key rules; `fs` (a directory, confined with `os.Root`), `s3` (S3 API), `azure` (Azure Blob Storage), `gcs` (Google Cloud Storage), `sftp` (an SFTP server, with the known hosts check), `crypt` (age encryption of every object, in the gateway) and `storetest` (the conformance tests, and the emulator containers of the integration tests) |
| `internal/mcpserver` | The tools of `kbo mcp` |
| `internal/version` | Build metadata stamped by the linker |

## Manager

At start the manager reads its flags (`--namespace`, `--image` and the
others in [configuration.md](configuration.md#manager-flags)), asks the
API server for its version, and starts four controllers with leader
election (lease `kbo-manager` in the operator namespace). It caches
kbo's own kinds, the Jobs labelled `app.kubernetes.io/managed-by=kbo` in
every namespace, and the Deployments, Services, Secrets and claims of the
operator namespace. Pods, claims, volumes, namespaces and nodes elsewhere
are read from the API server when needed. It serves `/healthz` and
`/readyz` on port 8081 and the controller metrics on port 8080.

The manager starts every gateway and agent with its own image
(`--image`).

### BackupStorage

1. Check the references: the credentials Secret with `accessKeyId` and
   `secretAccessKey`, the CA bundle key, the claim.
2. Ensure the gateway Secret `kbo-gateway-<storage>` (a 32-byte signing
   key, a reader key that signs read tokens only and a self-signed
   certificate for the Service's names) and the storage's entries in the
   Secret `kbo-read-access` (reader key and certificate, for the MCP
   server), for NFS a PersistentVolume and a pre-bound claim, the
   Deployment and the Service.
   The pod template carries a hash of everything the gateway depends on,
   so a changed Secret restarts it. While runs use the storage, a new
   pod template waits for them (at most their longest timeout, 6h by
   default), so that no transfer in flight breaks; the condition
   `GatewayUpToDate` and the status message show the wait.
3. `Ready` follows the gateway's readiness, which follows its storage
   probe (write, read back and delete a small object every minute; list
   only, for a read-only storage). When it is not ready the status
   message is the probe's error, which the operator asks the gateway
   pod for at its own address (its Service has no endpoint then), or the
   pod's waiting reason.
4. Every `syncPeriod` list the backups in the storage and create a Backup
   object, labelled `kbo.kubebench.io/imported`, for every complete one
   the cluster does not know; delete the imported objects whose index is
   gone (never data). Encrypted backups read without a key make the
   storage not ready (`EncryptionKeyMissing`).
5. On deletion, delete the Backup objects that use the storage without
   touching their data.

### Backup

```
Pending ─► plan ─► InProgress ─► etcd Job ┐
 (waits for                      manifests Job ├─► index written ─► Completed
  its storage)                   volume Jobs ┘    (commit marker)    PartiallyFailed
                                 (parallelism)                      Failed
```

1. Wait until the storage is ready. A read-only storage, or an index with
   the same name in the storage, fails the backup: nothing is
   overwritten.
2. Plan: resolve the datastore (k3s, RKE2, kubeadm or external; a node
   and its mounts) and select the claims; with
   `spec.volumes.incremental.mode: Auto` choose for each claim the earlier
   copy its copy is based on (the newest restorable one of the same claim,
   storage and schedule, unless its chain reached `fullEvery`); record the
   plan in the status.
3. Run the etcd and manifests Jobs at once and the volume Jobs
   `parallelism` at a time. A CSI claim is first snapshotted: the volume
   Job reads a temporary claim restored from the VolumeSnapshot, and both
   are deleted when it is done (`spec.volumes.snapshot`). The Job of an
   incremental copy also gets a read token for its parent's copy, whose
   file index it compares with. Each Job has `backoffLimit: 1`, a deadline
   from the backup's `timeout` and a TTL of one day.
4. When every part is final, write the index through the gateway, set the
   phase, sizes, `expiresAt` and conditions, emit an Event and delete the
   Jobs that succeeded. A backup in which no part completed removes what
   was stored.
5. When `ttl` has passed, delete the Backup object; its finalizer deletes
   the data (`deletionPolicy: Delete`), but not while the incremental
   copies of another Backup depend on it: the deletion then waits in
   `Deleting` until they are gone.

### BackupSchedule

At each scheduled time the controller creates a Backup
`<schedule>-<yyyymmddhhmmss>` (UTC) from the template, labelled
`kbo.kubebench.io/schedule`. A missed run starts once, unless
`startingDeadlineSeconds` has passed; `Forbid` skips a run while a backup
of the schedule is in progress. Every Backup gets the schedule's
`fullEvery`. After every finished backup the retention deletes what no
rule keeps and no kept backup depends on.

### Restore

```
Pending ─► pre-volumes ─► volume-restore Jobs ─► post-volumes ─► Completed
(backup     namespaces,     one per selected       everything       PartiallyFailed
 restorable, CRDs, Storage-  claim that exists      else, workloads  Failed
 storage     Classes, PVs,   and is not in use      last
 ready)      claims
```

The manifests-restore agent runs twice: `pre-volumes` creates what the
volumes need, then the volume agents fill the claims, then `post-volumes`
applies the rest, so that workloads start on restored data. Each stage
writes a report to `restores/<restore>/report-<stage>.json` in the
storage. For an incremental volume copy the controller follows its
parents through their descriptors in the storage and gives the volume
agent a read token for each copy of the chain; the agent extracts the
newest tree in one pass.

## Agents

An agent is the single container of a Job. It reads its work from the
environment (`KBO_GATEWAY_URL`, `KBO_GATEWAY_CA`, `KBO_GATEWAY_TOKEN`,
`KBO_PREFIX`, `KBO_SPEC` and others, design §5.1), logs JSON lines to
stderr, and ends by writing an `agent.Result` to its termination message.
Exit status 0 means success or a deliberate skip.

| Agent | Where | Identity | Kubernetes API |
|---|---|---|---|
| `etcd` | a control-plane node (embedded etcd, kubeadm, SQLite) or any node (external etcd) | user 0, no capabilities, read-only `hostPath`, host network for a local etcd | none |
| `manifests` | operator namespace | non-root, `restricted` | `get` and `list` on everything |
| `volume-backup` | the claim's namespace, on the node of the pod that uses the claim | root with `DAC_OVERRIDE`, or the workload's user and groups | none |
| `volume-restore` | the claim's namespace | root with `CHOWN`, `DAC_OVERRIDE`, `FOWNER`, `FSETID`, or the workload's identity | none |
| `manifests-restore` | operator namespace | non-root, `restricted` | `cluster-admin` |

[security.md](security.md#what-each-pod-may-do) explains each privilege.

## Storage gateway

The gateway serves a small HTTP protocol over TLS 1.3 on port 8443
(`internal/gateway/protocol.go`): `PUT`, `GET`, `HEAD` and `DELETE` of an
object, `DELETE` of a tree, a one-level list, `/v1/status`, `/healthz` and
`/readyz`. Every `/v1` request carries a bearer token; a `PUT` carries the
SHA-256 of its body as the trailer `X-Kbo-Sha256`, and the object is
committed only when the received bytes match. At most 16 uploads run at
once; an upload or download that makes no progress for 5 minutes is
aborted.

Behind it, `internal/store/s3` speaks the S3 API (multipart uploads of 16
MiB parts, nothing left behind by an aborted upload),
`internal/store/azure` the Blob API (blocks of 8 MiB committed at the
end), `internal/store/gcs` the JSON API of Google Cloud Storage
(resumable uploads in 16 MiB chunks), and `internal/store/sftp` SFTP
over one SSH connection with a pinned host key (a temporary file renamed
into place). `internal/store/fs` writes to a directory (NFS export or
claim, mounted at `/storage`): every path is confined with `os.Root`, an
object is written to a temporary file, synced and renamed, directories
are `0750` and files `0640`. Every one of them passes the same
conformance tests (`internal/store/storetest`). With `spec.encryption`,
`internal/store/crypt` wraps any of them: every object is stored as an
age file and decrypted on reading, so the layout below is the same
inside the encryption.

## Storage layout

Format versions 1 and 2 (2 only for incremental volume copies and the
index of a backup with one), below the `prefix` of a BackupStorage:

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

An artifact is one zstd stream cut into chunk objects of at most 1 GiB
(`.00000`, `.00001`, …). `artifact.json` lists the chunks with their sizes
and SHA-256 and the SHA-256 of the whole data, and is written after the
last chunk. The index holds the Backup object as it was when the run
finished; a backup exists for readers once its index exists. Readers
refuse a higher format version and check every checksum. A volume
artifact also lists its file index (every entry of the tree, one JSON
line each) and, for an incremental copy, its deletion list and parent;
those streams are stored like the data.

Without kbo, the chunks concatenated in name order are a plain zstd
stream:

```bash
cat data.tar.zst.* | zstd -d | tar -x
```

## Build and distribution

`make build` builds a static binary (`CGO_ENABLED=0`) with the version,
commit and date from git; the `Dockerfile` cross-compiles it for the
target platform onto a distroless non-root base with the license text.
The chart `charts/kbo` installs the CRDs, the RBAC of the manager and the
two agent ServiceAccounts, the manager Deployment and a metrics Service;
`deploy/kubernetes/kbo.yaml` is the chart rendered with its defaults plus
the namespace. [deployment.md](deployment.md) covers installing,
[releasing.md](releasing.md) the release workflow.
