# Security model and hardening

This page is for administrators who run kbo. It describes what kbo
protects, what it trusts, and how to deploy it tightly. To report a
vulnerability, see [SECURITY.md](../SECURITY.md).

## What kbo holds

A backup is a copy of the cluster. The manifests hold every Secret the
manifests agent can read, which by default is every Secret of the
cluster; the datastore snapshot holds the whole cluster state, Secrets
included; volume archives hold whatever the applications stored. Unless
the BackupStorage has `spec.encryption`, **whoever can read the storage
can read the cluster's Secrets and data**, and whoever can write to it
can change what a restore brings back — and a restore applies objects
with `cluster-admin` rights, so write access to a storage you restore
from is as good as `cluster-admin` on the cluster you restore into.

- The storage credentials (S3 keys, an Azure shared key or SAS token, a
  GCS service account key, an SFTP password or private key) live in a
  Secret of the operator namespace and in the environment of one gateway
  pod.
- The gateway's signing key and TLS key live in the Secret
  `kbo-gateway-<storage>` of the operator namespace. Whoever reads it can
  mint tokens for that storage.
- The gateways' reader keys (they sign read tokens only) and certificates
  live in the Secret `kbo-read-access` of the operator namespace. Whoever
  reads it can read every backup of every storage, but cannot write or
  delete anything.
- Agents and the operator never log credentials, tokens or stored data.

## Threat model

| Threat | What kbo does | What remains |
|---|---|---|
| A user with namespace rights reads backups of other namespaces | All kinds are cluster-scoped; only who may create them can start a backup or a restore | Grant the kinds like `cluster-admin` |
| A compromised workload pod reaches the storage | No workload pod holds storage credentials; agents in workload namespaces hold a token for one directory of one backup | That token is readable by whoever may read pods in the namespace, until it expires |
| A stolen agent token is used against other backups | A token is signed for one prefix, one access level and an expiry; the gateway refuses everything outside (keys are checked segment by segment: `backups/a` never covers `backups/ab`, and `..` and empty segments are refused, also when percent-encoded) | Within its prefix and lifetime it works: see [the gateway and its tokens](#the-gateway-and-its-tokens) |
| A namespace user tampers with the backup of their own claims | A volume agent's token covers only its claim's copy; the operator reads an agent's result only from a pod its Job controls | The volume agent's token (access `a`) is in the Job's environment, valid for the run's `timeout` plus one hour (7 hours by default) even when the copy took a minute: whoever may read pods in that namespace can delete or overwrite that claim's copy in that time, and the Backup still says `Completed`. Whoever may create pods there can also give a pod of their own an owner reference to the Job and report a made-up result. Use storage versioning or object lock to keep copies recoverable |
| Data is altered in the storage or in transit | Every chunk and every part carries a SHA-256 that every read checks; uploads are committed only when their SHA-256 matches | The checksums live next to the data: someone with write access to the storage can replace a whole backup consistently, descriptors included, and neither a restore nor `kbo storage verify` notices. Encryption helps only with `encryption.readUnencrypted: false` and while the recipients' public keys stay with the administrators (age proves who may decrypt, not who wrote) |
| A malicious backup is restored | Namespaced objects only by default (`clusterResources: Auto` adds Namespaces, CRDs and bound PersistentVolumes); existing objects are skipped | The restore applies what the backup holds with `cluster-admin`: RoleBindings, privileged pods, a Namespace whose Pod Security labels admit them, webhooks with `clusterResources: All`. Restore only from storages whose writers you trust like cluster administrators, and review an imported backup's manifests (`kbo storage download`) before restoring it |
| Data from the storage exhausts a reader | Descriptors, indexes and objects have size limits; zstd frames that ask for a window above 64 MiB are refused | A large but well-formed archive still costs the time to read it, up to the run's timeout |
| A namespace user stalls a Backup of the whole cluster | Hook commands run only in the pod that declares them, with a timeout | A pre-backup hook counts toward the run's volume `parallelism` (default 2) while it runs, and may last up to 24 hours (`hook-timeout`): pods of one namespace with slow pre-backup hooks can hold every slot until the run times out, so the volumes of other namespaces fail. Where namespace users are not trusted, turn hooks off (`rbac.hooks=false`) or back up their namespaces in Backups of their own |
| A malicious archive escapes its volume on restore | Extraction is confined to the target with `os.Root`; absolute paths, `..` and links that lead outside are refused. The paths and the target directory of a selective restore are refused, never cleaned, when they hold an empty, `.` or `..` element, and no element is reached through a symbolic link | — |
| A restore overwrites live objects or data | Existing objects are skipped and non-empty volumes are left alone unless the Restore says otherwise; a restore of some paths leaves the files that exist, and never touches the files it was not asked for | `existingResourcePolicy: Update` and `volumes.overwrite` do what they say |
| The KubeBench plugin lists what a backup holds | It cannot: the manifests and file indexes are read only through the gateway with a token, and no token or reader key is handed to a browser. The plugin takes typed objects and paths | Listing a backup needs the MCP server (`list_backup_contents`) or `kbo storage` |
| A partial backup looks complete | The index is written last; parts that failed or were skipped are reported in the status and the index | — |
| The storage is unreachable or full | The gateway's probe fails, the BackupStorage turns `Unavailable` with the error, and Backups wait in `Pending` | — |

## Who can do what

Whoever may create a **Backup** can copy every Secret and volume of the
cluster to a storage; whoever may create a **BackupStorage** chooses
where that storage is, can import backups from it and can name any Secret
of the operator namespace as its credentials, CA bundle or age keys;
whoever may create a **Restore** can apply any object of a backup with
the restore agent's `cluster-admin` rights. Whoever may create pods or
Jobs in the operator namespace can run them as the manifests agent (reads
every Secret) or the restore agent (`cluster-admin`), and whoever may
read Secrets there holds every gateway's signing key. All four kinds are cluster-scoped: grant
`create` on them only to cluster administrators, and only read access
(`get`, `list`, `watch`) to others who need to see backup status.

## What each pod may do

| Pod | Namespace | Kubernetes API | Storage | Privileges |
|---|---|---|---|---|
| manager | operator | its kinds; Jobs everywhere; Deployments, Services, Secrets and claims of the operator namespace; create and delete PersistentVolumes (NFS); create and delete VolumeSnapshots and claims in any namespace (volumes read from a snapshot), read VolumeSnapshotClasses; read pods, claims, namespaces, nodes and events; `get` and `list` on Deployments, StatefulSets, DaemonSets, Jobs and CronJobs (the claims of a backup's applications); `get` and `create` on `pods/exec` for hooks (chart value `rbac.hooks`) | through the gateway, admin tokens valid 10 minutes | non-root `65532`, `restricted` |
| gateway | operator | none (`automountServiceAccountToken: false`) | the credentials or the mount | non-root (`spec.gateway.runAsUser`), `restricted` |
| etcd agent | operator | none | a token for its directory | user 0, every capability dropped, read-only `hostPath` on a control-plane node, host network for a local etcd; `privileged` level |
| manifests agent | operator | `get` and `list` on every resource, Secrets included | a token for its directory | non-root, `restricted` |
| manifests-restore agent | operator | `cluster-admin` (chart value `rbac.restore`) | a read token for the manifests, a write-only token for its report | non-root, `restricted` |
| volume agents | the claim's | none | a token for one volume's directory; an incremental copy also a read token for its parent's copy of the same claim, and its restore a read token for each copy of its chain | see below |
| MCP server (chart, `mcp.enabled`) | operator | read kbo's kinds (with `mcp.allowWrite` also create and delete Backups and Restores, patch BackupSchedules); `get` on the Secret `kbo-read-access` with `mcp.storageContents` | read tokens it signs with a reader key, for one part of one backup, valid 10 minutes | non-root, `restricted` |

Every pod kbo creates has `allowPrivilegeEscalation: false`, every
capability dropped (only the volume agents add a few back), a read-only
root file system and the `RuntimeDefault` seccomp profile. The datastore
agent runs as user 0 because the etcd key files and the SQLite database
are readable by root only; it needs no capability for that.

### Hooks

The manager may run commands in any pod (`pods/exec`), but it runs only
the commands a pod declares in its own `kbo.kubebench.io/pre-backup` and
`post-backup` annotations, in that pod, while a backup copies one of its
claims. The command runs with the container's identity. Whoever may
change a pod's annotations (or its Deployment's template) can therefore
have a command run in that pod without holding `pods/exec` themselves —
in a pod whose image and identity they already control. The command is
not stored; its output is not logged, but the end of a failed hook's
output (at most 2 KiB) is in the Backup's status, which every reader of
Backups sees, which the backup's `index.json` in the storage keeps and
which a Backup imported from that storage into another cluster carries:
hooks should not print secrets. A failing hook's output is text a
workload chose: it reaches every reader of the Backup, the KubeBench
plugin and the MCP server's `get_backup`. To turn hooks off for the
whole cluster, install the chart with `rbac.hooks=false`.

### Volume agents

| `runAs` | User | Capabilities added | Admitted by Pod Security level |
|---|---|---|---|
| `Root`, backup | 0 | `DAC_OVERRIDE` | `privileged`, `baseline` |
| `Root`, restore | 0 | `CHOWN`, `DAC_OVERRIDE`, `FOWNER`, `FSETID` | `privileged`, `baseline` |
| `Workload` | the user, group, supplemental groups (plus the workload's `fsGroup`) and SELinux options of the pod that uses the claim; `65532` when no pod does | none | all levels |

`Auto` (the default) uses `Workload` in a namespace whose
`pod-security.kubernetes.io/enforce` label is `restricted`, else `Root`.
It reads only that namespace label: a level that the API server's
admission configuration enforces by default, cluster-wide, is not seen,
so in such a cluster label the namespaces or set `runAs: Workload`.
As root the agent reads every file and restores every owner; with the
workload's identity it reads what the workload can read, and files it
cannot read or owners it cannot set are warnings. `fsGroup` is never set
on these pods, so the kubelet never changes ownership in a volume. A
volume agent pod has no ServiceAccount token.

A restore as root brings back what the archive says, setuid and setgid
bits of root-owned files included; device files are never created, and
file capabilities (`security.capability`) and `trusted.*` attributes
fail without `SETFCAP` and `SYS_ADMIN`, which the agent does not have.
An archive from a storage someone else can write to can therefore put a
setuid-root program into a volume; it matters where a workload mounts
that volume and may gain privileges (`allowPrivilegeEscalation`).
Namespace users with `pods/exec` can run commands in a running volume
agent: in a `baseline` namespace that gives them nothing their own pods
could not have, apart from the agent's token, which they can read from
the pod anyway (see below).

### Pod Security levels

| Namespace | Needs |
|---|---|
| operator namespace | `privileged` for the datastore agent; with `spec.etcd.enabled: false` in every Backup, or `distribution: External`, `restricted` is enough |
| namespaces with claims to back up or restore | `baseline` for `runAs: Root`; `restricted` works with `runAs: Workload` (what `Auto` picks there) |

The plain manifests label the operator namespace `enforce: privileged`,
`warn: restricted`, `audit: restricted`, so anything beyond the datastore
agent that would not meet `restricted` shows up as a warning.

## The gateway and its tokens

The manager keeps a Secret `kbo-gateway-<storage>` with a 32-byte
signing key and a self-signed certificate for the gateway Service's DNS
names, valid for two years and re-issued 30 days before it expires or
when its names change. Clients trust exactly that certificate; the
gateway accepts TLS 1.3 only.

A token is `base64url(claims) "." base64url(HMAC-SHA256(claims))` with
these claims:

| Claim | Meaning |
|---|---|
| `a` | Access: `r` read, list and stat; `w` write only (no reading back); `a` everything, delete included |
| `p` | Prefix: the token is valid only for keys below it, and cannot list or touch anything outside |
| `e` | Expiry, Unix seconds |
| `s` | Subject, for the gateway's log (`backup/<backup>/etcd`, …) |

The manager signs; the gateway only verifies. Tokens are issued as
follows:

- a backup agent: `a` for its own artifact directory, for the run's
  `timeout` plus one hour;
- a restore agent: `r` for the artifact it reads; the manifests-restore
  agent also `w` for `restores/<restore>`;
- the manager itself: `a` without a prefix, for 10 minutes.

Every gateway Secret also holds a second key, `reader-token-key`. The
gateway accepts a token signed with it only when its access is `r`, so
that key cannot sign a write or a deletion. The manager copies each
storage's reader key and certificate into the Secret `kbo-read-access`
(keys `<storage>.reader-token-key` and `<storage>.tls.crt`); the MCP
server, the only reader outside the operator, may get that one Secret and
signs `r` tokens for the directory of the part it lists, valid for 10
minutes. The reader keys themselves are not limited to a prefix or a
time: whoever holds them reads every backup in full, Secrets and
datastore snapshots included. `mcp.storageContents` is therefore off by
default; turn it on only where the MCP server is protected like a
component that may read every Secret of the cluster.

Tokens are passed to agents as environment variables of their Jobs, so
whoever may read Pods or Jobs in the agent's namespace can see them
while they are valid. Volume agents run in the workload's namespace:
give `get` on Pods and Jobs there only to people you would trust with
that backup's data. A token cannot be revoked: it stays valid until it
expires, also after its agent ended. A backup agent's token allows
deleting and overwriting its own copy (the agent clears its directory
before it writes), so a namespace user who reads it can destroy that
claim's copy until the token expires; object versioning or object lock
on the storage is what keeps such a copy recoverable. A restore into a
mapped namespace hands the agents in the target namespace read tokens
for the copies of the source namespace.

The gateway compares signatures in constant time, accepts only TLS 1.3,
bounds request headers (15 s) and stalled transfers (5 minutes without
progress) and runs at most 16 uploads at once. It does not bound the
size of one upload: a token holder can fill the storage below its
prefix. Its error messages name the key and the storage's own error;
only token holders see them, and `/readyz` says only ready or not.

## Storage credentials and transport

- **S3**: the credentials Secret is mounted as environment of the
  gateway only. Use an `https://` endpoint; for a private certificate
  authority use `caBundleSecretRef`, not `insecureSkipTLSVerify`. Give the
  credentials access to the bucket and prefix of this cluster only, and
  enable the object store's own encryption at rest and versioning or
  object lock if it offers them.
- **Azure Blob Storage**: the Secret's `accountKey` or `sasToken` is
  environment of the gateway only (`AZURE_STORAGE_KEY`,
  `AZURE_STORAGE_SAS_TOKEN`). A shared key opens every container of the
  account: prefer a SAS token limited to the container, to the
  permissions read, add, create, write, delete and list (read and list
  for a `readOnly` storage), to HTTPS (`spr=https`) and to a date by
  which you replace it. The signature of a SAS token is removed from
  every error the gateway reports or logs. Keep the default `https://`
  endpoint; `http://` is for an emulator.
- **Google Cloud Storage**: the service account's JSON key is
  environment of the gateway only (`KBO_GCS_CREDENTIALS`). Only keys of
  the type `service_account` are accepted: other credential
  configurations can make a client run a program or fetch a URL. Give
  the account a role on this bucket alone (Storage Object User; Storage
  Object Viewer for a `readOnly` storage), not on the project, and
  rotate its key as you would any other.
- **SFTP**: the password and the private key are environment of the
  gateway only (`KBO_SFTP_PASSWORD`, `KBO_SFTP_PRIVATE_KEY`); the private
  key cannot have a passphrase. The server's host key is checked against
  `spec.sftp.knownHosts` on every connection and cannot be skipped, so a
  server that cannot prove a pinned key never gets the credentials or
  the data: pin a key whose fingerprint you checked with the server's
  administrators, not merely one `ssh-keyscan` printed. Give the user
  its own directory, ideally locked into it by the server, and no shell.
  Files are created with mode `0640` and directories `0750` where the
  server allows it.
- **Encryption** (`spec.encryption`): the gateway encrypts every object
  with age to the configured public keys before it is stored; the
  storage, and anyone who reads it, sees only ciphertext. The identities
  are a Secret of the operator namespace mounted into the gateway alone;
  agents never get them. Keep a copy of an identity outside the cluster,
  or a recovery recipient: losing every identity loses every encrypted
  backup.
- **NFS**: the export is mounted by the kubelet on the gateway's node,
  through a PersistentVolume kbo creates. NFS as configured here has no
  encryption or user authentication: anyone on the network path can read
  the traffic, and the export's access rules (hosts, squashing) are the
  only protection. Restrict the export to the cluster's nodes.
- **Encryption and integrity**: age authenticates each object for the
  holders of an identity, but anyone who knows a recipient (public key)
  can encrypt an object that decrypts. Keep the public keys with the
  administrators, not next to the storage. An encrypted storage reads
  objects without the age header as they are, for backups made before
  encryption was turned on; whoever may write to the storage can use
  that to put a plaintext object, such as a backup's manifests, in place
  of an encrypted one. Set `encryption.readUnencrypted: false` once the
  storage holds only encrypted backups, and verify outside the cluster
  with `kbo storage verify --age-identity … --encrypted-only`.
- **In the cluster**: agents and the manager talk to the gateway over TLS
  1.3 with the gateway's own certificate; a NetworkPolicy can limit port
  8443 of the gateway pods (label `app.kubernetes.io/component: gateway`)
  to pods of kbo. The chart ships no NetworkPolicy.

## The MCP server

The chart's MCP server (`mcp.enabled`) serves plain HTTP inside the
cluster behind a bearer token (the Secret `<release>-mcp`, 40 random
characters, compared in constant time). Anyone who can watch pod traffic
on an unencrypted network path, or who can read that Secret, acts with
its rights: with `mcp.allowWrite` that includes starting restores, which
apply objects with `cluster-admin`; with `mcp.storageContents` the pod
holds the reader keys of every storage. Reach it only through an
authenticating, TLS-terminating proxy, limit its Service with a
NetworkPolicy, and keep `allowWrite` and `storageContents` off unless
needed.

What the tools return includes text that others wrote: hook output and
agent messages in the status, object names from the manifests, file
names from the volumes of any workload. A model can take such text for
instructions. The server tells the client to treat it as data, but only
a client that never runs a write tool without the user's confirmation is
safe with `allowWrite`.

## Logging

Agents, the gateway and the manager log no credentials, tokens, keys,
hook commands or hook output, and never the data they copy. The gateway
logs each request's method, key, status, size and the token's subject.
The manager does not expose client-go's verbosity flags, so request and
response bodies of the Kubernetes API (which carry agent tokens in Job
specs and Secret data) are never logged, whatever `config.logLevel` is.
Keys in the gateway's log and in the status name namespaces and claims.

## Secrets in backups

- The manifests contain Secrets as the API returns them (base64, not
  encrypted). Only the `data` of service-account token Secrets is
  removed, because the cluster recreates it.
- Leave Secrets out with `excludedResources: [secrets]` when another
  system already holds them; a restore then needs them from there.
- The datastore snapshot contains Secrets as etcd stores them: encrypted
  only when the API server's encryption at rest is configured, and then
  readable only with that encryption key, which is not in the backup
  ([backup-contents.md](backup-contents.md#what-else-could-be-backed-up)).

## Outbound connections (no tracking)

kbo has no telemetry, analytics, crash reporting or update check.
Nothing about your cluster is sent anywhere you did not configure.

| Destination | When | How to avoid it |
|---|---|---|
| the S3, Azure Blob Storage or GCS endpoint, the SFTP server or the NFS server of a BackupStorage | from the gateway, for every probe, backup, restore and import scan | — (that is the product) |
| the `token_uri` of a GCS service account key | from the gateway of a GCS storage, about once an hour for an access token | — (needed to authenticate) |
| an external etcd | from the datastore agent, with `distribution: External` | do not use it |
| the container registry of the image | when a node pulls `ghcr.io/shavell/kbo` | mirror the image and set `image.repository` |

## Hardening checklist

**Access**

- [ ] Grant `create`, `update` and `delete` on the four kbo kinds only to
      cluster administrators.
- [ ] Limit who may read Secrets in the operator namespace, and Pods and
      Jobs where agents run.
- [ ] Set `rbac.restore: false` when restores are rare, and bind the
      restore agent's ServiceAccount to `cluster-admin` only for a
      restore.
- [ ] Let nobody else create pods or Jobs, or read Secrets, in the
      operator namespace.
- [ ] Set `rbac.hooks=false` where namespace users are not trusted to
      run commands in their own pods through the operator, or to hold up
      a cluster-wide Backup with slow hooks.
- [ ] Keep `mcp.enabled`, `mcp.allowWrite` and `mcp.storageContents`
      off unless needed; put the MCP server behind TLS and a
      NetworkPolicy.

**Storage**

- [ ] Use a dedicated bucket or export per environment and a `prefix` per
      cluster; credentials scoped to it.
- [ ] Use `https://` endpoints and `caBundleSecretRef` for private CAs;
      never `insecureSkipTLSVerify` outside tests.
- [ ] Turn on the storage's encryption at rest, versioning or object
      lock, and access logging where available: agent tokens cannot be
      revoked, and versioning is what undoes a copy deleted or
      overwritten with one.
- [ ] With `spec.encryption`, set `readUnencrypted: false` once every
      backup is encrypted, and keep the public keys private.
- [ ] Restore only from storages whose writers you trust like cluster
      administrators.
- [ ] Restrict NFS exports to the cluster's nodes and squash to the
      gateway's user.
- [ ] Use `readOnly: true` on clusters that only restore.
- [ ] Run `kbo storage verify` on a schedule outside the cluster, and
      test a restore regularly.

**Cluster**

- [ ] Keep the operator namespace for kbo alone: it must allow
      `privileged` for the datastore agent.
- [ ] Turn off the datastore snapshot (`etcd.enabled: false`) where you
      do not need it; the namespace can then enforce `restricted`.
- [ ] Enforce `restricted` in application namespaces where possible; the
      volume agents then run with the workload's identity.
- [ ] Pin the image by digest (`image.digest`) and verify its signature
      ([releasing.md](releasing.md#verifying-a-release)).
- [ ] Add a NetworkPolicy that admits only kbo's pods to port 8443 of
      the gateways.

See [deployment.md](deployment.md) for the install-specific details and
[configuration.md](configuration.md) for every setting.
