# Troubleshooting

This page starts with the checks that answer most questions, then lists
problems by area. Each entry quotes the message as kbo writes it into a
status, a condition, an Event or an agent result. `<name>` marks a part
that varies, and `…` text that comes from the API server, the storage or
another program.

Commands assume the operator runs in `kbo-system` with the release name
`kbo`, as in [deployment.md](deployment.md#install).

## First checks

### The objects

```bash
kubectl get kbst,kbb,kbs,kbr -o wide      # storages, backups, schedules, restores
kubectl get kbo -o wide                   # the same, through the category
```

`-o wide` adds the `Message` column and, for Backups, the phase of each
part (`Etcd`, `Manifests`, `Volumes`). The message of a Backup or Restore
joins the messages of its failed parts (`datastore: …`, `manifests: …`,
`volumes: <n> of <m> failed`); the details are in the status:

```bash
kubectl get backup <backup> -o yaml
# one line per claim: phase, method, type and message
kubectl get backup <backup> -o jsonpath='{range .status.volumes.items[*]}{.namespace}/{.name}{"\t"}{.phase}{"\t"}{.method}{"\t"}{.type}{"\t"}{.message}{"\n"}{end}'
# the hooks of every pod: pre-backup and post-backup phase and message
kubectl get backup <backup> -o jsonpath='{range .status.volumes.hooks[*]}{.namespace}/{.pod}{"\t"}{.preBackup.phase}{"\t"}{.postBackup.phase}{"\t"}{.preBackup.message}{"\n"}{end}'
```

### Describe and Events

```bash
kubectl describe backupstorage <storage>
kubectl describe backup <backup>
kubectl describe restore <restore>
kubectl get events -A --field-selector type=Warning --sort-by=.lastTimestamp
```

kbo's kinds are cluster-scoped, so their Events are stored in the
namespace `default`; `kubectl describe` finds them. kbo records `Started`,
`Completed`, `Failed` and `PartiallyFailed` for runs, `HookFailed`,
`SnapshotUnavailable`, `Expired` and `DeletionWaits` for Backups,
`Created`, `Pruned`, `SkippedRun` and `MissedRun` for schedules, and
`Ready`, the storage's problem reasons, `Imported` and `ImportFailed` for
storages.

### The operator's log

```bash
kubectl -n kbo-system logs deploy/kbo --since=1h
kubectl -n kbo-system logs deploy/kbo --previous        # after a restart
kubectl -n kbo-system get lease kbo-manager -o jsonpath='{.spec.holderIdentity}{"\n"}'
```

The Deployment is named after the release (`kbo`), its container
`manager`. It logs JSON lines; with more than one replica only the
holder of the lease `kbo-manager` acts. At start it logs
`starting manager` with its version and image. For more detail set the
chart value `config.logLevel=debug`.

### The gateways

Every BackupStorage has a Deployment `kbo-gateway-<storage>` in the
operator namespace, labelled
`app.kubernetes.io/component=gateway` and
`kbo.kubebench.io/storage=<storage>`:

```bash
kubectl -n kbo-system get deploy,pods -l app.kubernetes.io/component=gateway -o wide
kubectl -n kbo-system logs deploy/kbo-gateway-<storage>
```

A gateway probes its storage every minute and logs `storage probe
failed` with the error, and `storage probe succeeded` when it recovers.
It never logs credentials or tokens.

### Agent Jobs and pods

Every backup and restore runs its agents as Jobs named
`kbo-<component>-<hash>`: the datastore, manifests and manifests-restore
agents in the operator namespace, volume agents in the claim's
namespace. A Job retries its pod once. The Jobs that succeeded are
deleted when the run ends; a failed one stays for 24 hours, so that its
logs can be read. Labels and annotations on the Jobs and their pods:

| Key | Value |
|---|---|
| `app.kubernetes.io/managed-by` | `kbo` |
| `app.kubernetes.io/name` | `kbo` |
| `app.kubernetes.io/component` | `etcd`, `manifests`, `volume-backup`, `volume-restore` or `manifests-restore` |
| `kbo.kubebench.io/backup` | the Backup (backup Jobs, VolumeSnapshots and temporary claims) |
| `kbo.kubebench.io/restore` | the Restore (restore Jobs) |
| `kbo.kubebench.io/storage` | the BackupStorage |
| `kbo.kubebench.io/volume` (annotation) | `<namespace>/<claim>` on volume Jobs |
| `batch.kubernetes.io/job-name` | the Job, on its pods (set by Kubernetes) |

```bash
kubectl get jobs,pods -A -l kbo.kubebench.io/backup=<backup> -o wide
kubectl get jobs,pods -A -l kbo.kubebench.io/restore=<restore> -o wide
kubectl -n <namespace> logs job/<job>
```

### Termination messages

An agent reports its result as JSON in the termination message of its
container `agent`; the operator copies the message into the status. Read
it directly when a status is not clear:

```bash
kubectl -n <namespace> get pod <pod> \
  -o jsonpath='{.status.containerStatuses[?(@.name=="agent")].state.terminated.message}{"\n"}'
```

`{"ok":true,…}` is a finished agent, `"skipped":true` one that found
nothing to do and says why, `{"ok":false,"message":…}` a failed one. The
operator reads the result only from pods its Job controls.

## Installation and upgrades

### The kinds are unknown

**Symptom.** `kubectl get kbo` answers `error: the server doesn't have a
resource type "kbo"`; the KubeBench plugin says `kbo is not installed on
this cluster`.

**Cause.** The CRDs are missing, usually after an install with
`crds.create=false`. Right after an install, kubectl's discovery cache
may also predate the CRDs: a category such as `kbo` does not refresh
it.

**Fix.** Run `kubectl get backupstorages`: when it works, the cache is
refreshed and `kubectl get kbo` works too. Otherwise apply
`kbo-crds.yaml` of the release before every install and upgrade, or
install with `crds.create=true` (the default).

### The manager does not start

**Symptom.** The pod restarts; its log ends with
`kbo manager: ask the API server for its version: …`, or, when it runs
outside the chart, `kbo manager: --namespace (or POD_NAMESPACE) is
required` or `kbo manager: --image (or KBO_IMAGE) is required`.

**Cause.** The manager cannot reach the API server (a network policy,
a proxy), or it was started without its namespace or image.

**Fix.** Allow the manager to reach the API server; set `HTTPS_PROXY`
and `NO_PROXY` with the chart value `extraEnv` where a proxy is in the
way. Outside the chart pass `--namespace` and `--image`
([cli.md](reference/cli.md#kbo-manager-internal)).

### Images cannot be pulled

**Symptom.** A storage is `Unavailable` with
`The storage gateway does not start: ErrImagePull: …` or
`ImagePullBackOff: …`, or a part shows
`the agent's pod waits: ImagePullBackOff: …`.

**Cause.** The nodes cannot pull `ghcr.io/shavell/kbo`, or a pull secret
is missing. Volume agents run in the claim's namespace and look for the
pull secrets there.

**Fix.** Mirror the image and set `image.repository` (and
`image.digest`); set `imagePullSecrets` and create a Secret of the same
name in every namespace with claims to back up or restore.

### The datastore agent is refused by Pod Security

**Symptom.** The `etcd` part is `Failed` with
`the agent's pod was refused: Error creating: pods "kbo-etcd-…" is forbidden: violates PodSecurity "<level>:latest": …`,
about 20 seconds after the run started.

**Cause.** The datastore agent needs host network and a read-only
`hostPath` on a control-plane node, which only the `privileged` level
admits. The operator namespace enforces `baseline` or `restricted`
([security.md](security.md#pod-security-levels)).

**Fix.** `kubectl label namespace kbo-system
pod-security.kubernetes.io/enforce=privileged --overwrite`. Where that
is not allowed, set `spec.etcd.enabled: false` in every Backup (or use
`distribution: External`); then `restricted` is enough.

### Hooks fail after a Helm upgrade with --reuse-values

**Symptom.** Every hook is `Failed` with
`exec in pod <namespace>/<pod>: …` and a `forbidden` message about
`pods/exec`; the Backup has `HookFailed` Events.

**Cause.** The manager's ClusterRole lacks `get` and `create` on
`pods/exec`. The 0.5 chart, which brought hooks, left that rule out
after `helm upgrade --reuse-values` from 0.4.x, whose values have no
`rbac.hooks`; or the chart was installed with `rbac.hooks=false`.

**Fix.** Upgrade to chart 0.6.0 or later, where an unset `rbac.hooks`
means `true`, or pass `--set rbac.hooks=true`. With Helm 3.14 or newer
prefer `--reset-then-reuse-values`
([deployment.md](deployment.md#upgrades)).

### Backups fail while kbo is upgraded

**Symptom.** A run that was in progress during the upgrade is
`PartiallyFailed`, and a part says
`…: storage unavailable: gateway: <method> "https://kbo-gateway-<storage>.kbo-system.svc:8443/…": dial tcp …: connect: connection refused`,
or `the storage gateway is not ready after 3m0s: …`.

**Cause.** The gateway restarted during the run. Agents of 0.6.0 and
later wait up to 3 minutes for their gateway; agents of older versions
do not, and no agent resumes a transfer that broke off. An operator of
0.7.0 or later keeps a gateway while runs use its storage
([A gateway update waits](#a-gateway-update-waits)), so this happens
only when the upgrade went to an older version, when the wait reached
its bound (a Warning Event `GatewayUpdateForced` on the BackupStorage),
or when the gateway's pod restarted for another reason (it crashed, its
node went away).

**Fix.** Take the backup again, or start the restore again. Before an
upgrade to a version older than 0.7.0, let running backups and restores
finish first (`kubectl get kbo`).

### An older kbo cannot read the storage

**Symptom.** `ImportFailed` Events or `kbo storage` errors with
`the backup uses storage format <n>; this version of kbo reads up to format <m>`.

**Cause.** A newer kbo wrote the backup, for example an incremental
copy (format 2).

**Fix.** Use a kbo at least as new as the one that wrote the backups.
Going back to an older version is not supported once a newer one wrote
a format it cannot read.

## Storages

A storage that cannot be used is `Unavailable`; only a new storage
whose gateway is being created shows `Pending` first, for one look of
the operator (about 15 seconds), and then `Unavailable` with
`The storage gateway is starting` until its gateway is ready. The message is
also in the `Ready` condition. A Warning Event with it is recorded when
a ready storage stops being ready, and when the storage gets a problem
of its own (any reason but `GatewayNotReady`), also when it was never
ready.

A gateway whose probe fails runs but stays `0/1` ready. The operator
asks its pod for the probe's error directly, so the storage says
`The storage cannot be used: <probe error>` (reason
`StorageUnavailable`) from the first probe on, whether the probe fails
from the gateway's start (wrong credentials, a missing bucket) or
later. The gateway's log has the same error:

```bash
kubectl get backupstorage <storage> -o wide
kubectl -n kbo-system logs deploy/kbo-gateway-<storage> | grep 'storage probe failed' | tail -1
```

The status says `The storage gateway is starting` only while the
gateway pod does not run or does not answer yet.

### A gateway update waits

**Symptom.** The storage is `Ready`, and its message (also in the
condition `GatewayUpToDate=False`, reason `WaitingForRuns`) is
`A gateway update waits for <n> runs: Backup <name>, Restore <name>, Job <namespace>/<name>. It rolls out when no run uses the storage any more, at the latest at <time>`.
A Normal Event `WaitingForRuns` was recorded when the wait began.
Changes of the storage (new credentials, keys, CA bundle,
`spec.gateway.bandwidth`, resources, …) do not take effect yet, and the
gateway runs the old image after an upgrade.

**Cause.** A new version of kbo or a change of the BackupStorage or of a
Secret it names changes the gateway's pod, and replacing the pod would
break the transfers of the runs that use the storage: its Backups and
Restores that have not finished, and its agent Jobs that have not ended.
The new pod waits until none is left, at the latest for the longest
`spec.timeout` of the runs (6h by default), counted from when the wait
began. Runs that start meanwhile use the gateway that runs, and keep the
update waiting too.

**Fix.** Nothing; the update rolls out by itself (Normal Event
`GatewayUpdated`), and the storage is briefly not `Ready` while the new
pod starts. To see what it waits for:

```bash
kubectl get backups,restores
kubectl get jobs -A -l kbo.kubebench.io/storage=<storage>
```

To update sooner, let the runs finish, or delete a stuck run's Backup or
Restore (deleting a Backup deletes its data, unless it has the
annotation `kbo.kubebench.io/skip-data-deletion: "true"`). At the bound,
the update rolls out although runs use the storage, with a Warning Event
`GatewayUpdateForced`; such a run may then fail as described in
[Backups fail while kbo is upgraded](#backups-fail-while-kbo-is-upgraded).
A gateway whose storage fails its probe, or whose pod is not ready, is
updated at once: it has no transfer to protect.

### A Secret is missing or incomplete

**Symptom.** The storage message is one of:

- `Secret kbo-system/<secret> with the S3 credentials does not exist`
- `Secret kbo-system/<secret> has no key "accessKeyId"` (or
  `"secretAccessKey"`)
- `Secret kbo-system/<secret> with the CA bundle does not exist`
- `PersistentVolumeClaim kbo-system/<claim> does not exist`
- `Secret kbo-system/<secret> with the Azure credentials does not exist`
  (or `GCS credentials`, `SFTP credentials`)
- `Secret kbo-system/<secret> must have exactly one of the keys "accountKey" and "sasToken"`
- `Secret kbo-system/<secret>: the Azure SAS token: want a query string with "sv" and "sig", …`
- `Secret kbo-system/<secret>: GCS service account key: type "authorized_user", want "service_account"`
  (a key of another credential type; create a key of a service account)
- `Secret kbo-system/<secret> has neither the key "password" nor the key "privateKey"`
- `Secret kbo-system/<secret>: SFTP private key: it is protected by a passphrase; store it without one`
- `spec.sftp.knownHosts: knownHosts holds no usable key for <host>`
  (reason `KnownHostsInvalid`: no line matches the host and port, for
  example a line for `host` while the port is not 22, which needs
  `[host]:2222`)

**Cause.** Secrets and claims that a BackupStorage names are read from
the operator namespace only.

**Fix.** Create them in `kbo-system` with the keys named in
[configuration.md](configuration.md#backupstorage). The storage picks
them up without a restart.

### The gateway does not start

**Symptom.** `The storage gateway does not start: <reason>: <message>`,
for example `FailedMount: …` for an NFS export or
`cannot be scheduled: …` for a claim; or the storage stays at
`The storage gateway is starting` while the gateway pod restarts. (A
pod that runs without restarts but is not ready has a failing probe,
and the storage shows its error: see [Storages](#storages).)

**Cause.** The pod cannot mount the export or the claim, cannot be
placed, or exits at start. A gateway that exits logs why, for example
`kbo gateway: storage directory: …: permission denied` when it cannot
create the prefix directory.

**Fix.** Read the gateway's log and `kubectl -n kbo-system describe pod
-l kbo.kubebench.io/storage=<storage>`, then see the NFS and claim
entries below.

### S3: access denied, wrong bucket or endpoint

**Symptom.** The storage stays `Unavailable` with
`The storage cannot be used: <error>` (reason `StorageUnavailable`,
[above](#storages)), and the gateway's log has `storage probe failed`
with the same error, one of:

- `write: storage access denied: … (AccessDenied)`
  (also `InvalidAccessKeyId`, `SignatureDoesNotMatch`, `ExpiredToken`)
- `write: storage unavailable: bucket "<bucket>" does not exist`
- `write: storage unavailable: …: no such host`
- `write: storage unavailable: …: x509: …`
- `list: …` on a `readOnly` storage

**Cause.** The probe writes, reads and deletes one small object below
`<prefix>/kbo-probe/` (a read-only storage only lists). The credentials
lack a permission, the bucket does not exist (kbo never creates it),
the endpoint or region is wrong, or the server's certificate is not
trusted. `no such host` for `<bucket>.<endpoint>` means virtual-hosted
addressing that the server does not support.

**Fix.** Grant list, get, put and delete on the bucket below the prefix
(and `s3:ListBucketMultipartUploads` and abort, so that interrupted
uploads are cleaned up); create the bucket; set `addressingStyle: Path`
for servers without virtual-hosted buckets; trust a private certificate
authority with `caBundleSecretRef` instead of `insecureSkipTLSVerify`.

### Azure, GCS or SFTP: the probe fails

**Symptom.** The storage stays `Unavailable` with
`The storage gateway is starting`, and the gateway's log has
`storage probe failed` with one of these errors:

- `storage access denied: AuthenticationFailed (HTTP 403)`: a wrong
  shared key, or a SAS token that expired or whose signature does not
  match; `AuthorizationPermissionMismatch`: a SAS token without one of
  the permissions read, add, create, write, delete and list.
- `storage unavailable: container "<container>": ContainerNotFound (HTTP 404)`:
  the container does not exist (kbo never creates it) or the account
  or endpoint is wrong.
- `storage unavailable: bucket "<bucket>" does not exist`: the GCS
  bucket does not exist or the endpoint is wrong.
- `storage access denied: auth: "invalid_grant" …`: the token endpoint
  refused the service account key (a deleted or disabled key);
  `storage access denied: … (HTTP 403)`: the account lacks a permission
  on the bucket.
- `storage access denied: ssh: handshake failed: the host key ssh-ed25519 SHA256:… of <host>:22 is not in knownHosts`:
  the server presented another key than the pinned one. Check the new
  fingerprint with the server's administrators before you change
  `knownHosts`: a changed host key is also what an attacker in the
  middle looks like.
- `storage access denied: <host>:22 refused the login: …`: a wrong
  password or a key the server does not accept for the user.
- `storage unavailable: the directory "<path>" does not exist on <host>:22`:
  create `spec.sftp.path` on the server, or fix it (relative paths start
  at the login directory, absolute ones at the directory a locked-in
  user sees as `/`).
- `storage access denied: …: permission denied`: the SFTP user may not
  write to the directory.

**Fix.** As the message says; the storage becomes ready at the next
probe, at most a minute after the change. A changed Secret restarts the
gateway.

### NFS: mount fails or writes are refused

**Symptom.** `The storage gateway does not start: FailedMount: …`, or
the storage stays `Unavailable` with
`The storage cannot be used: write: storage access denied: …: permission denied`
(the gateway logs it as `storage probe failed`). When the prefix
directory does not exist yet, the gateway instead restarts and logs
`kbo gateway: storage directory: …: permission denied`.

**Cause.** Nodes without the `mount.nfs` helper (a stock k3d node) mount
only with an explicit version. The gateway runs as user and group
`65532`; with `root_squash` and a directory owned by root it cannot
write.

**Fix.** Add `mountOptions: ["nfsvers=4.1"]` (or `nfsvers=3,nolock`).
Make the export writable for `65532` (own the directory, or
`all_squash,anonuid=65532,anongid=65532`), or set
`spec.gateway.runAsUser` and `runAsGroup` to an owner the export
accepts ([deployment.md](deployment.md#nfs)).

### NFS: files named .nfs… stay after a deletion

**Symptom.** After a Backup was deleted, or a run failed, its directory
on the export still holds files named `.nfs<hex>`; the manager's log
shows `delete stored data: …` and the Backup object stays until the
directory is gone.

**Cause.** NFS clients keep a file that is deleted while still open
under such a name until it is closed. The gateway may still hold files
of the run open.

**Fix.** None needed: the operator retries until the gateway closed
the files and the directory is empty. Do not remove them by hand while
the gateway runs.

### A claim as storage: permission denied

**Symptom.** A `pvc` storage stays `Unavailable` with
`The storage cannot be used: write: storage access denied: …: permission denied`
(the gateway logs it as `storage probe failed`), or, when the
prefix directory does not exist yet, restarts and logs
`kbo gateway: storage directory: …: permission denied`.

**Cause.** The gateway sets `fsGroup` to its group, but volume types
without `fsGroup` support (`hostPath` volumes, for example) keep the
directory's owner, and the gateway (`65532`) may not write to it.

**Fix.** Give the volume's root directory to `65532`, or set
`spec.gateway.runAsUser`, `runAsGroup` and `fsGroup` to its owner.

### Encryption keys are refused

**Symptom.** The storage message is
`Secret kbo-system/<secret> with the encryption keys does not exist`,
`Secret kbo-system/<secret> with the encryption keys: has no key "identity"`,
or `Secret kbo-system/<secret> with the encryption keys: age identities: …`
(also `age recipients: …` and `age keys: …`).

**Cause.** The Secret is missing, its key `identity` is empty, a line is
not an age key, or post-quantum (`AGE-SECRET-KEY-PQ-1…`, `age1pq1…`) and
classic X25519 keys are mixed.

**Fix.** Create the identity with `kbo storage keygen` and the Secret
as in [deployment.md](deployment.md#encryption); keep all keys of one
storage in one family.

### Encrypted backups cannot be read

**Symptom.** One of:

- an `ImportFailed` Event
  `Backup <backup> cannot be imported: cannot decrypt the object backups/<backup>/kbo-backup.json: identity did not match any of the recipients: …`
  (with several identities: `no identity matched any of the recipients`);
- the storage is `Unavailable` with reason `EncryptionKeyMissing` and
  `The storage holds encrypted backups (<n> found), but this BackupStorage has no key: set spec.encryption with the key that encrypted them`,
  and `ENCRYPTED` is empty;
- `cannot decrypt the object <key>: the object is not encrypted, and this storage reads only encrypted objects`;
- `kbo storage list` shows `encrypted: pass --age-identity with the key that encrypted it`
  in its `NOTE` column, and `show`, `verify` and `download` fail with
  `backup <backup> is encrypted: pass --age-identity <file> with the key that encrypted it`.

**Cause.** The identity is not one the backups were encrypted to; the
BackupStorage has no `spec.encryption` although the backups are
encrypted, so its gateway returns their ciphertext (an age file); the
storage has `encryption.readUnencrypted: false` and holds objects
written before encryption was turned on (or planted by someone who may
write to the storage); `kbo storage` was run without `--age-identity`.

A storage without `spec.encryption` checks the indexes of the backups
it would import (those this cluster has no Backup object for) at each
scan. When one is an age file, the storage is not ready until the key
is set or no such backup is left: backups to it wait, as for any
storage that is not ready, rather than write unencrypted backups next
to encrypted ones. Before 0.6.2 such a storage was `Ready`, and each
backup failed its import with
`invalid backup index: invalid character 'a' looking for beginning of value`.

**Fix.** Add the old identity as a second line of `identity`. Give the
BackupStorage the `encryption.secretRef` of the storage that wrote the
backups; the storage scans again as soon as its gateway restarted with
the key. Set `readUnencrypted: false` only once every backup is
encrypted. Pass `--age-identity <file>` to `kbo storage`.

### kbo storage refuses --encrypted-only

**Symptom.** `kbo storage <command>: --encrypted-only needs --age-identity`,
then the usage text; exit status 2.

**Cause.** Without keys nothing is decrypted, so nothing could be
refused.

**Fix.** Pass both: `--age-identity kbo-age.txt --encrypted-only`
([cli.md](reference/cli.md#kbo-storage)).

## Backups

### The Backup stays Pending

**Symptom.** The phase is `Pending` with
`BackupStorage <storage> does not exist` or
`BackupStorage <storage> is not ready: <message>`, and after
`spec.timeout` the Backup is `Failed` with
`gave up after <timeout>: …`.

**Cause.** A run starts only on a `Ready` storage.

**Fix.** Fix the storage first (see [Storages](#storages)); the run
starts as soon as it is ready.

### The Backup fails at once

**Symptom.** `Failed` with one of:

- `BackupStorage <storage> is read-only`
- `BackupStorage <storage> is being deleted`
- `a backup named <backup> already exists in the storage; nothing was written`

**Cause.** A read-only storage takes no backups. A directory of that
name already holds a finished backup: another cluster's in the same
prefix, or one whose object was deleted with its data kept.

**Fix.** Use a writable storage; give every cluster its own `prefix`;
choose another name.

### The run selects too many volumes

**Symptom.** `Failed` at once with
`the run selects <n> volumes: their status would exceed the size of an object the API server stores; select fewer volumes per Backup (spec.volumes namespaces or labelSelector)`.

**Cause.** The status lists every claim, and etcd stores objects of at
most about 1.5 MiB: roughly 2 000 claims or more do not fit (measured:
1 000 fit, 5 000 do not). Below that, when messages are long, kbo cuts
the messages of volumes and hooks to 128 bytes so the status still
fits.

**Fix.** Split the cluster into several Backups or schedules by
namespace or label selector.

### The storage became unreachable during the run

**Symptom.** The Backup stays `InProgress`; the manager logs
`the storage cannot be reached; the run waits`. At the timeout the
Backup is `Failed` with
`the storage could not be reached before the run's timeout: …`, or
`the index could not be written before the run's timeout: …` when the
storage went away (or filled up) after the last copy.

**Cause.** While the storage cannot be reached, nothing new starts. The
run still reads its Jobs and runs the post-backup hooks it owes, so no
workload stays quiesced, and looks at the storage every 10 seconds.
Every call of the operator to a gateway ends after 2 minutes, also on a
hung NFS mount.

**Fix.** Bring the storage back before the timeout and the run
continues. A failed run's chunks are removed once the storage is ready
again (its `status.path` is cleared then).

### A part timed out or lost its agent

**Symptom.** A part or claim is `Failed` with
`the run reached its timeout before this part finished`,
`the agent's Job disappeared before it reported a result`,
`the agent finished without reporting a result` or
`the agent's pod is gone and its result with it`.

**Cause.** `spec.timeout` (6 hours by default) ended the run, or the Job
or pod was deleted (by hand, or a node was lost). A `spec.bandwidth`
makes a run longer: at `10Mi`, 100 GiB stored take about three hours.

**Fix.** Raise `spec.timeout` for large volumes or a low bandwidth; look
at the node; take the backup again.

### An agent pod is out of memory or cannot start

**Symptom.** `the agent's pod failed: OOMKilled`,
`the agent's pod failed: exit status <n>`,
`the agent's pod waits: cannot be scheduled: …` or
`the agent's pod did not start: …`.

**Cause.** The agent's memory limit (1 GiB by default) is too small, for
example for a manifest export of hundreds of thousands of objects in
one namespace; or the pod cannot be placed (a volume agent must run on
the node of a `local-path` volume, which may be down).

**Fix.** Raise `agents.resources` in the chart, or the `resources` of
the part in the Backup or Restore (`spec.etcd`, `spec.manifests`,
`spec.volumes`); bring the node back.

### An agent pod names a PriorityClass that does not exist

**Symptom.** A part or a claim is `Failed` with
`the agent's pod was refused: Error creating: pods "kbo-…" is forbidden: no PriorityClass with name <class> was found`.

**Cause.** The run's `spec.priorityClassName`, or the chart's
`agents.priorityClassName` when the run sets none, names a class that
does not exist.

**Fix.** Create the PriorityClass, or name one that exists, and take the
backup again.

### Datastore part skipped

**Symptom.** `Etcd` is `Skipped` (the Backup still `Completed`, with a
warning) with
`no datastore found: the cluster is neither k3s, RKE2 nor set up with kubeadm, so its control plane is not reachable from inside (a managed service, for example)`,
or
`this k3s server has neither embedded etcd nor a SQLite database (/host/server/db/state.db): its datastore is external and is backed up with the database's own tools`.

**Cause.** A managed control plane, or a k3s server with an external SQL
database, has no datastore kbo can reach.

**Fix.** Expected. Set `spec.etcd.enabled: false` to drop the warning,
and back up an external database with its own tools.

### Datastore part failed

**Symptom.** `Etcd` is `Failed` with
`no node matches spec.etcd.nodeSelector`,
`no node carries the label node-role.kubernetes.io/etcd=true`,
`no node carries the label node-role.kubernetes.io/control-plane=true`,
`no etcd pod in kube-system and no node with the label node-role.kubernetes.io/control-plane`
or `no etcd endpoint can be used: <endpoint>: …`.

**Cause.** No node carries the labels kbo looks for (or matches
`spec.etcd.nodeSelector`), no etcd member answers, or the certificates
of an `External` etcd do not fit. A distribution set explicitly (not
`Auto`) fails instead of skipping.

**Fix.** Check the node labels and `spec.etcd`; for `External`, check
the endpoints and the Secret with `ca.crt`, `tls.crt` and `tls.key`.
kubeadm is detected by the etcd static Pod (`component=etcd`,
`tier=control-plane` in `kube-system`), as on kind (`make e2e-kubeadm`).

### An application cannot be found

**Symptom.** The manifests and volumes parts are `Failed` with
`<Kind> <namespace>/<name> does not exist`; the manifests part is
`Failed` with
`HelmRelease <namespace>/<name> does not exist: no release Secret and no object of the release found`
(the volumes part then completes without a claim, and the Backup is
`PartiallyFailed`); or the manifests part is `Failed` with
`the closures of the applications hold <n> objects, and the filters of spec.manifests select none of them`.

**Cause.** A missing application, or filters that leave the selection
empty, fail the part instead of storing an empty backup.

**Fix.** Check the names in `spec.applications` and the filters; see
[the application backup guide](guides/application-backup.md).

### A claim is skipped or failed

**Symptom.** A claim's item shows one of:

- `Skipped`: `the claim is not bound to a volume`,
  `the claim is being deleted`
- `Failed`: `block volumes are not supported`,
  `the claim no longer exists`,
  `the claim is ReadWriteOncePod and in use by pod <pod>: it cannot be mounted a second time`

**Cause.** Only bound `Filesystem` claims are copied, and a live copy
mounts the claim a second time.

**Fix.** Annotate claims you want left out with
`kbo.kubebench.io/exclude: "true"`; read a `ReadWriteOncePod` claim
from a snapshot (`spec.volumes.snapshot`) where its driver supports it.

### A volume agent is refused by Pod Security

**Symptom.** A claim is `Failed` with
`the agent's pod was refused: Error creating: pods "kbo-volume-backup-…" is forbidden: violates PodSecurity "restricted:latest": …`.

**Cause.** `runAs: Root` needs the `baseline` level. `runAs: Auto`
chooses the workload's identity only when the namespace has the label
`pod-security.kubernetes.io/enforce: restricted`; a default level set
cluster-wide in the admission configuration is not seen.

**Fix.** Label the namespace with its level, or set
`spec.volumes.runAs: Workload` ([security.md](security.md#volume-agents)).

### Volumes have warnings

**Symptom.** The claim is `Completed` with `warnings` above 0, and the
Backup counts them.

**Cause.** Files that could not be read (with the workload's identity
the agent reads only what the workload can), files that changed during
a live copy, sockets and device nodes. Warnings do not fail a volume.

**Fix.** The first 100 are in the volume's `artifact.json` in the
storage. The agent also logs each one as
`problem with an entry of the volume` with the path, but the Job of a
completed claim is deleted when the run ends, so read its log
(`kubectl -n <namespace> logs job/<job>`) while the run lasts. Use
`runAs: Root`, a snapshot, or a pre-backup hook where they matter.

### Hooks fail

**Symptom.** A hook is `Failed` with a message and one `HookFailed`
Event
`The <pre-backup|post-backup> hook of pod <namespace>/<pod> failed: <reason>`.
Common reasons:

- `exit code <n>`, followed by `; output: ` and the end of the output
- `timed out after <duration>` or `stopped at the run's timeout`
- `the pod is not running (phase <phase>)`,
  `the pod no longer exists`,
  `the pod was replaced by another of the same name after the run was planned`
- `invalid hook annotations: …` (when the run is planned, for each
  hook of the pod), for example
  `kbo.kubebench.io/hook-timeout must be between 1s and 24h0m0s, not <duration>`
  or `kbo.kubebench.io/hook-container names no container of the pod: "<name>"`
- `exec in pod <namespace>/<pod>: …` (see
  [the Helm upgrade entry](#hooks-fail-after-a-helm-upgrade-with---reuse-values))
- `the operator restarted while the hook ran; whether it did its work is unknown`

With `hook-on-error: Fail` (the default) the pod's claims then fail with
`the pre-backup hook of pod <pod> failed (hook-on-error is Fail): …`;
with `Continue` they are copied and carry
`copied although the pre-backup hook of pod <pod> failed (hook-on-error is Continue)`.

**Cause.** Hooks run with `/bin/sh -c` in the first container (or
`hook-container`); a container without a shell, a command that fails or
runs longer than `hook-timeout` (5 minutes by default) fails the hook.
A pre-backup hook interrupted by an operator restart counts as failed;
an interrupted post-backup hook runs again. A hook that timed out is
failed, but its command goes on in the container until it ends by
itself: a freeze that never ends keeps the application frozen.

**Fix.** Run the command by hand with
`kubectl exec <pod> -c <container> -- /bin/sh -c '<command>'`; raise
`kbo.kubebench.io/hook-timeout`; bound long work inside the command;
see [the database consistency guide](guides/database-consistency.md).

### Snapshots are not used

**Symptom.** With `snapshot: Always` a claim is `Failed` with
`cannot snapshot the claim: <reason>`; with `IfAvailable` it is read
live and the Backup has a `SnapshotUnavailable` Event
`Volume <namespace>/<claim> is read live: <reason>`. Reasons include:

- `it is not a CSI volume` (`local-path` and `hostPath` volumes)
- `the VolumeSnapshot API (snapshot.storage.k8s.io/v1) is not served`
- `no VolumeSnapshotClass is for its driver <driver>`
- `VolumeSnapshotClass <class> does not exist`
- `it has no StorageClass to provision a claim from the snapshot with`
- `the operator may not list VolumeSnapshotClasses`
- `the VolumeSnapshot failed: …`

A claim waiting for its snapshot shows
`waiting for VolumeSnapshot <name> to be ready to use`.

**Cause.** The claim's driver or the cluster cannot take or restore a
snapshot.

**Fix.** Install the snapshot API, its controller and a
VolumeSnapshotClass for the driver
([deployment.md](deployment.md#volume-snapshots)), or use
`IfAvailable` or `Never` for claims of other provisioners.

### Copies are full instead of incremental

**Symptom.** With `incremental.mode: Auto` a claim's `type` is `Full`.

**Cause.** A copy is incremental only on the newest completed copy of
the same claim (same UID and PersistentVolume) in the same storage, by a
Backup of the same schedule (or of none) that was not imported; and
every `fullEvery`-th copy is full. A Backup with `deletionPolicy:
Retain` builds only on Backups that retain their data too. When the
parent cannot be read, the agent makes a full copy with the warning
`the parent copy in backup <parent> cannot be used, so this is a full copy: …`.

**Fix.** Expected in these cases; see
[the schedules and retention guide](guides/schedules-and-retention.md).

## Schedules and retention

### The schedule does not run

**Symptom.** The `Ready` condition is `False` with the reason
`InvalidSchedule` and the message `schedule "<expression>": …` or
`time zone "<zone>": …`; or Warning Events
`The run of <time> was skipped: backup <backup> is still in progress`
(`SkippedRun`) or
`The run of <time> was missed by more than <n> seconds` (`MissedRun`).

**Cause.** The expression or time zone cannot be read; with
`concurrencyPolicy: Forbid` a run is skipped while the previous one
runs; a run later than `startingDeadlineSeconds` (after an operator
outage) is dropped.

**Fix.** Use five cron fields or a descriptor (`@daily`, `@every 6h`)
and an IANA zone name; make runs shorter than the interval; unset
`startingDeadlineSeconds` to always start a missed run once.

### Retention keeps more backups than keepLast

**Symptom.** More Backups than `keepLast`; older ones are `Deleting`
with `incremental volume copies of Backup <backups> are based on this backup's data; it is deleted when they are gone`
(`DeletionWaits` Events).

**Cause.** A backup that a kept backup's incremental copy depends on is
kept too: `keepLast: N` holds up to `N + fullEvery - 1` backups. Failed
backups are kept by `keepFailed` (3) and never count for the keep
rules.

**Fix.** Expected. Lower `fullEvery` to shorten the chains.

### A Backup stays in Deleting

**Symptom.** `Deleting` with
`waiting for BackupStorage <storage> to delete the stored data; set the annotation kbo.kubebench.io/skip-data-deletion=true to delete the object without it`.

**Cause.** The data is deleted through the storage's gateway, which is
not ready.

**Fix.** Fix the storage, or, when the storage is gone for good,
`kubectl annotate backup <backup> kbo.kubebench.io/skip-data-deletion=true`.

## Restores

### The Restore stays Pending or fails at once

**Symptom.** `Pending` with `Backup <backup> does not exist`,
`Backup <backup> is not finished` or
`BackupStorage <storage> is not ready: …` (then
`gave up after <timeout>: …`);
or `Failed` with `Backup <backup> failed: there is nothing to restore`
or `Backup <backup> is being deleted`.

**Cause.** Only `Completed` and `PartiallyFailed` Backups on a ready
storage can be restored.

**Fix.** Wait for the backup or the import; fix the storage; choose
another backup.

### A volume is not restored

**Symptom.** A claim is `Failed` with
`the claim does not exist: restore it with the manifests or create it first`,
`the claim is in use by pod <pod>: stop the workload before restoring into its volume`,
`the claim is being deleted` or `block volumes are not supported`;
or `Skipped` with
`the volume is not empty (it holds "<entry>") and overwrite is not set`.

**Cause.** A volume is filled only when its claim exists, no pod uses
it, and it is empty.

**Fix.** Restore the manifests too, or create the claim; scale the
workload to zero first; set `spec.volumes.overwrite: true` to restore
into a volume that holds files.

### A volume restore broke off

**Symptom.** A claim is `Failed` with
`the restore failed and the claim holds part of the backup: …`, or with
a gateway error such as `…: connection refused`.

**Cause.** The storage or the gateway went away during the transfer; a
transfer that broke off is not resumed, and the claim holds part of the
data.

**Fix.** Empty the claim (or set `overwrite: true`) and start a new
Restore.

### An incremental copy cannot be restored

**Symptom.** A claim is `Failed` with
`broken chain: the copy is incremental, and the copy of backup <parent> it depends on cannot be read from the storage: …`
or `the copy cannot be read from the storage: …`.

**Cause.** A copy of the chain is missing or damaged in the storage,
for example after data was deleted outside kbo.

**Fix.** Restore from a backup whose chain is complete; check one with
`kbo storage verify <backup>` ([cli.md](reference/cli.md#kbo-storage)).

### Objects fail to restore

**Symptom.** The manifests part is `PartiallyFailed`, and the Restore's
message is
`manifests: <n> of <m> objects failed; the first: <resource> <name>: <message>`.

**Cause.** The API server refused those objects: a missing CRD or
namespace, an admission webhook, a quota, an immutable field, or missing
rights when `rbac.restore` is `false`. Existing objects are skipped
(`existingResourcePolicy: Skip`), which is not a failure.

**Fix.** The report of each stage lists every object with its outcome,
failures first: `restores/<restore>/report-<stage>.json` in the storage.
Fix the cause and restore again with `existingResourcePolicy: Skip`.

### A completed restore has warnings

**Symptom.** The Restore is `Completed` with `warnings` above 0 and the
message
`manifests: the report could not be written: the storage is read-only`
(in `status.manifests.message` too), or another reason after
`the report could not be written: `.

**Cause.** Each stage writes its report to
`restores/<restore>/report-<stage>.json` in the storage. A `readOnly`
storage, as in a disaster recovery, takes no report: each stage counts
a warning. The objects and volumes are restored all the same.

**Fix.** None needed on a read-only storage; the outcome of each object
is then only in the counts of `status.manifests`. Restore from a storage
that is not read-only to keep the reports.

### componentstatuses fail to restore

**Symptom.** A Restore with `clusterResources: All` is `PartiallyFailed`
with `manifests: <n> of <m> objects failed; the first: componentstatuses …`.

**Cause.** Backups taken before kbo 0.6.0 hold the read-only
`componentstatuses`, which the API server refuses to create; restores
of kbo 0.5 and earlier tried.

**Fix.** Restore with kbo 0.6.0 or later, which leaves them out of
older backups. The objects carry no state: nothing is lost.

### A Helm release cannot be mapped

**Symptom.** The manifests part is `Failed` with
`the namespace mapping would move the storage of Helm releases (<releases>): Helm keeps a release's namespace inside it, so the release would not work in the new namespace; restore these namespaces without a mapping`.

**Cause.** A release's storage Secrets name its namespace inside their
data.

**Fix.** Restore those namespaces without `namespaceMapping`, or into
another cluster ([migrate a cluster](guides/migrate-cluster.md)).

### Restored files have other group permissions

**Symptom.** After a restore, files have group write permission or the
group of the pod's `fsGroup`, although the backup recorded others.

**Cause.** kbo restores owners and modes as they were and never sets
`fsGroup` on its agents. When the workload's pod sets `fsGroup`, the
kubelet changes the group and mode of every file of a volume type that
supports it each time it mounts the volume.

**Fix.** Set `fsGroupChangePolicy: OnRootMismatch` in the workload's
pod security context, which also starts large volumes faster.

## Import into another cluster

### Backups do not appear

**Symptom.** `kubectl get backups -l kbo.kubebench.io/imported=true`
lists nothing, or fewer backups than the storage holds.

**Cause.** The scan runs every `syncPeriod` (10 minutes by default;
`0s` turns it off). It finds backups only below the same `prefix`. It
skips backups without an index (unfinished, or still running in the
other cluster), backups whose expiry has passed, and names that a
Backup object in this cluster already has. `status.backups` changes
only at a scan.

**Fix.** Check `spec.prefix`; wait for the next scan or lower
`syncPeriod`; list what the storage holds with `kbo storage list`.

### Import failed

**Symptom.** An `ImportFailed` Event on the BackupStorage:
`Backup <backup> cannot be imported: <error>`, for example
`the index records the phase "<phase>"`,
`the backup uses storage format <n>; this version of kbo reads up to format <m>`
or a decryption error.

**Cause.** The backup cannot be restored, was written by a newer kbo, or
cannot be decrypted with this storage's keys.

**Fix.** Upgrade kbo; give the storage the identity the backups were
encrypted to
([Encrypted backups cannot be read](#encrypted-backups-cannot-be-read)).

## MCP server and KubeBench plugin

### kbo mcp refuses to start

**Symptom.** `kbo mcp: serving over HTTP needs a bearer token of at least 16 characters (--token-file or $KBO_MCP_TOKEN)`
or `kbo mcp: kubeconfig: …`.

**Fix.** Give a token of at least 16 characters; check `--kubeconfig`
and `--context` ([cli.md](reference/cli.md#kbo-mcp)).

### Clients are refused

**Symptom.** HTTP 401 with `a valid bearer token is required`.

**Fix.** Send `Authorization: Bearer <token>`; with the chart, read it
from the Secret `kbo-mcp`, key `token` ([mcp.md](mcp.md)).

### Tools are missing or cannot read contents

**Symptom.** The assistant has no tool to take a backup or restore; or
`list_backup_contents` answers
`this server does not read storages; only the parts of the backup can be listed`.

**Cause.** The writing tools exist only with `--allow-write`
(`mcp.allowWrite`); listing objects and files needs
`--storage-contents` (`mcp.storageContents`) and a server inside the
cluster, because the gateways are reachable only there.

**Fix.** Enable them where the risks in [mcp.md](mcp.md#security) are
acceptable.

### The plugin shows nothing or no buttons

**Symptom.** `kbo is not installed on this cluster`, or
`The list could not be loaded` with an error; or no "New backup",
delete or suspend actions.

**Cause.** The cluster does not serve `kbo.kubebench.io`; the role of
the person signed in may not read kbo's kinds; actions appear only with
write access. The plugin needs KubeBench 0.8 or later.

**Fix.** Install kbo or its CRDs; grant the role; enable "Backups" in
KubeBench's Extensions view
([kubebench-plugin/README.md](../kubebench-plugin/README.md)).

## Local test clusters

### The NFS test server does not start

**Symptom.** `make e2e` (or another suite that uses NFS) fails with
`FAIL: storage nfs is not ready`, and the NFS server container
(`kbo-e2e-nfs`) exits.

**Cause.** The test runs the kernel's NFS server in a privileged
container, which needs the host's `nfsd` module. Hosts that do not load
it on demand (many CI runners) fail.

**Fix.** `sudo modprobe nfsd` on the host before the test.

### A locally built image is not used

**Symptom.** Gateway and agent pods wait with `ErrImagePull` on a k3d
cluster.

**Fix.** `k3d image import <image> -c <cluster>` and install with
`--set image.pullPolicy=Never`, as `make e2e` does
([deployment.md](deployment.md#k3s-and-k3d)).

## Collecting information for a bug report

Run these against the affected cluster and attach the output:

```bash
kubectl version
helm -n kbo-system list
kubectl -n kbo-system get deploy kbo -o jsonpath='{.spec.template.spec.containers[0].image}{"\n"}'
kubectl get kbo -o wide
kubectl get backupstorage <storage> -o yaml
kubectl get backup <backup> -o yaml
kubectl describe backup <backup>
kubectl get jobs,pods -A -l app.kubernetes.io/managed-by=kbo -o wide
kubectl get events -A --field-selector type=Warning --sort-by=.lastTimestamp
kubectl -n kbo-system logs deploy/kbo --since=2h >manager.log
kubectl -n kbo-system logs deploy/kbo-gateway-<storage> --since=2h >gateway.log
kubectl -n <namespace> logs job/<job> >agent.log
kbo storage show <backup> <storage flags>
kbo storage verify <backup> <storage flags>
```

For a restore, use `kubectl get restore <restore> -o yaml` and the
label `kbo.kubebench.io/restore=<restore>` instead.

Do not share:

- Secrets: the storage credentials, the encryption Secret (its
  `identity` decrypts every backup), `kbo-gateway-<storage>` and
  `kbo-read-access` (their keys sign tokens that read every backup),
  `kbo-mcp`;
- the YAML of agent Jobs and pods (`-o yaml`): their environment holds
  gateway tokens (`KBO_GATEWAY_TOKEN`, `KBO_PARENT_TOKEN`,
  `KBO_REPORT_TOKEN`, `KBO_CHAIN`);
- downloaded manifest archives and datastore snapshots, which hold
  every Secret of the cluster, and volume archives.

Hook messages in a Backup's status hold the end of the hook's output:
check them before you share the status. kbo's logs hold no credentials,
tokens or stored data.
