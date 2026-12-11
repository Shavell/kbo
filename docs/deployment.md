# Deploying kbo

kbo installs as an operator Deployment in its own namespace with four
CustomResourceDefinitions and the RBAC of the operator and its agents.
It then starts a storage gateway for every BackupStorage (S3-compatible
object storage, Azure Blob Storage, Google Cloud Storage, SFTP, NFS or a
volume) and the agents of every backup and restore as Jobs. This page
covers installing it, describing storages, taking and scheduling backups,
restoring, recovering a cluster, upgrading and uninstalling. To try kbo on a local cluster
first, follow [Getting started](getting-started.md).

| Where | How | Section |
|---|---|---|
| Any Kubernetes cluster | Helm chart (OCI or `.tgz`) or plain manifests | [Install](#install) |
| k3s and k3d | the same, with notes on the datastore and `local-path` volumes | [k3s and k3d](#k3s-and-k3d) |
| kubeadm | the same, with notes on etcd | [kubeadm](#kubeadm) |
| A rebuilt cluster | install, import, restore | [Disaster recovery](#disaster-recovery) |

Every release on [GitHub](https://github.com/Shavell/kbo/releases)
carries the chart, `kbo.yaml`, `kbo-crds.yaml`, the `kbo` binaries and
the KubeBench plugin; the image is `ghcr.io/shavell/kbo`
([what a release contains](releasing.md#what-a-release-contains)).

## Requirements

Requires Kubernetes 1.29+ and, for the chart, Helm 3.8+ (OCI support).
The image runs on linux/amd64 and linux/arm64.

- **Pod Security.** The datastore agent runs in the operator namespace
  as user 0 with a read-only `hostPath` on a control-plane node and, for
  etcd, host network. That namespace must therefore allow the
  `privileged` Pod Security level. Every other pod there meets
  `restricted`. Volume agents run in the namespace of each claim and are
  admitted by `baseline` (as root) or `restricted` (with the workload's
  identity); see [volume agents](security.md#volume-agents).
- **Control-plane access.** A datastore snapshot needs a control plane
  that runs in the cluster (k3s, RKE2, kubeadm) or an etcd reachable over
  the network. On a managed control plane the snapshot is skipped with
  the reason, and manifests and volumes are still backed up.
- **NFS.** Nodes that run an NFS storage gateway need an NFS client, as
  for every NFS volume.
- **Network.** The gateway of a storage connects to it from its pod: an
  object storage endpoint, an SFTP server (and, for Google Cloud
  Storage, the token endpoint of the service account key). A
  NetworkPolicy or proxy must let it through.
- **Volume snapshots** (optional). Claims of a CSI driver are copied
  from a snapshot when the cluster serves the VolumeSnapshot API and has
  a VolumeSnapshotClass for the driver; see
  [Volume snapshots](#volume-snapshots).

## Install

### Helm

```bash
kubectl create namespace kbo-system
kubectl label namespace kbo-system pod-security.kubernetes.io/enforce=privileged
helm install kbo oci://ghcr.io/shavell/charts/kbo --version 0.7.0 --namespace kbo-system
# or the chart attached to the release / in this repository:
helm install kbo ./kbo-0.7.0.tgz --namespace kbo-system
helm install kbo charts/kbo --namespace kbo-system

kubectl -n kbo-system rollout status deploy/kbo
```

A cluster that enforces no Pod Security level by default (the usual case)
also accepts `--create-namespace` without the label; the label makes the
requirement explicit and survives a later default. Every value is
described in [configuration.md](configuration.md#helm-chart-values) and
in [charts/kbo/README.md](../charts/kbo/README.md).

### Plain manifests

```bash
kubectl apply -f https://github.com/Shavell/kbo/releases/download/v0.7.0/kbo.yaml
kubectl -n kbo-system rollout status deploy/kbo
```

`kbo.yaml` is the chart rendered with its defaults, plus the namespace
`kbo-system` with the Pod Security labels (`enforce: privileged`,
`warn` and `audit: restricted`). [deploy/kubernetes/README.md](../deploy/kubernetes/README.md)
lists its objects.

### Check the installation

```bash
kubectl get crd | grep kbo.kubebench.io      # four CRDs
kubectl -n kbo-system logs deploy/kbo | head  # "starting manager" with version and image
kubectl get backupstorages                    # none yet
```

`kubectl get kbo` lists the objects of all four kinds. Right after the
install it may answer `the server doesn't have a resource type "kbo"`:
kubectl's discovery cache predates the CRDs, and a category does not
refresh it. Any command that names a kbo kind, such as the last one
above, does.

## k3s and k3d

- **Datastore.** With `distribution: Auto` (the default) kbo recognises
  k3s by the kubelet version (`+k3s`). A server started with
  `--cluster-init` uses embedded etcd: the agent runs on a node labelled
  `node-role.kubernetes.io/etcd=true` with host network and reads the
  client certificate from `/var/lib/rancher/k3s/server/tls/etcd`. A
  single server without etcd keeps its state in SQLite
  (`/var/lib/rancher/k3s/server/db/state.db`): the agent mounts that
  directory read-only on the control-plane node, copies the database
  with `VACUUM INTO` and checks the copy with `PRAGMA integrity_check`. A
  k3s server with an external database (MySQL or PostgreSQL) has no file
  to copy: the part is skipped with the reason, and that database is
  backed up with its own tools.
- **Volumes.** Volumes of the `local-path` provisioner
  (`rancher.io/local-path`, the default StorageClass of k3s) are
  directories on one node. The volume agent runs on the node of the pod
  that uses the claim, and an unused claim is placed by the volume's node
  affinity.
- **NFS on k3d.** A stock k3d node has no `mount.nfs` helper, so it can
  mount an NFS export only with an explicit version option:
  `nfsvers=4.1`, or `nfsvers=3,nolock` for NFSv3. The same holds for any
  node without the helper.
- **Images on k3d.** A locally built image is imported with
  `k3d image import <image> -c <cluster>` and installed with
  `--set image.pullPolicy=Never`, as `make e2e` does.

RKE2 servers are handled like k3s with embedded etcd, with the paths
below `/var/lib/rancher/rke2/server`.

## kubeadm

On clusters set up with kubeadm, etcd runs as a static Pod
(`component=etcd` in `kube-system`) on each control-plane node. kbo runs
the agent on the node of such a Pod, with host network, reaches etcd at
`https://127.0.0.1:2379` and reads `ca.crt`, `healthcheck-client.crt` and
`healthcheck-client.key` from `/etc/kubernetes/pki/etcd` (read-only). The
agent tolerates every taint, including the control-plane taint.

- **Detection.** With `distribution: Auto` (the default) kbo recognises
  kubeadm by that etcd Pod, and a Backup's `status.cluster.distribution`
  says `kubeadm`. Nothing else is needed: the operator namespace allows
  the `privileged` Pod Security level ([Requirements](#requirements)),
  and the agent runs as user 0 without capabilities, which may read the
  key files (`0600`, owned by root).
- **Check.** `kubectl get backup <name> -o jsonpath='{.status.etcd}'`
  shows the snapshot's phase, `Etcd`, the etcd version and the node;
  `kbo storage download <backup> etcd -o snapshot.db` and
  `etcdutl snapshot status snapshot.db` read it.
- **Volumes on kind.** kind's default StorageClass `standard` is the
  `local-path` provisioner (`rancher.io/local-path`), handled as on k3s.
- **Images on kind.** A locally built image is loaded with
  `kind load docker-image <image> --name <cluster>` and installed with
  `--set image.pullPolicy=Never`.

`make e2e-kubeadm` (`test/e2e/kubeadm.sh`) runs all of this, and the
datastore restore below, on a kind cluster (kind v0.33.0, Kubernetes
v1.37.0 with etcd 3.7.0; kind sets its nodes up with kubeadm) with one
control-plane node and one worker.

For an etcd outside the cluster, set `distribution: External`, the
`endpoints` and a Secret with `ca.crt`, `tls.crt` and `tls.key`
([configuration.md](configuration.md#backup)).

## Storage

A BackupStorage is a destination. kbo starts a gateway for it
(`kbo-gateway-<name>` in the operator namespace) and the storage becomes
`Ready` when the gateway's probe can write, read back and delete a small
object:

```bash
kubectl get backupstorage                 # TYPE, TARGET, PHASE, BACKUPS
kubectl get backupstorage s3 -o wide      # MESSAGE: why it is not ready
kubectl describe backupstorage s3         # the Ready condition and Warning Events
```

A gateway whose probe fails is not ready; the storage then shows the
probe's error, for example for wrong credentials
`The storage cannot be used: write: storage access denied: … (InvalidAccessKeyId)`,
and records it in a Warning Event `StorageUnavailable`. The gateway's
log has it too, as `storage probe failed`
([troubleshooting](troubleshooting.md#storages)).

Several clusters can share one destination with a `prefix` each. Every
field is listed in [configuration.md](configuration.md#backupstorage).

### S3-compatible object storage

```yaml
apiVersion: v1
kind: Secret
metadata:
  name: s3-credentials
  namespace: kbo-system
stringData:
  accessKeyId: 'your-access-key-id'
  secretAccessKey: 'your-secret-access-key'
---
apiVersion: kbo.kubebench.io/v1alpha1
kind: BackupStorage
metadata:
  name: s3
spec:
  prefix: clusters/production
  s3:
    endpoint: https://s3.example.com
    bucket: backups
    region: eu-central-1
    addressingStyle: Path
    credentialsSecretRef:
      name: s3-credentials
```

- The bucket must exist. kbo has been tested against several S3-compatible
  servers. Self-hosted servers usually need `addressingStyle: Path`.
- The credentials need, on the bucket and the prefix: list
  (`s3:ListBucket`), read (`s3:GetObject`), write (`s3:PutObject`),
  delete (`s3:DeleteObject`) and abort multipart uploads
  (`s3:AbortMultipartUpload`). A `readOnly` storage needs list and read
  only. With `s3:ListBucketMultipartUploads` as well, the gateway also
  aborts uploads that an interrupted writer left pending: those below a
  backup that is deleted or a part that is written again, and at its
  start those older than a day.
- A private certificate authority goes into a Secret key named by
  `caBundleSecretRef`; `insecureSkipTLSVerify` is for tests.
- Uploads are multipart with 16 MiB parts. Every upload in progress
  buffers parts in the gateway's memory, which is why the gateway has a
  `1Gi` memory limit by default (`gateway.resources`,
  `spec.gateway.resources`).

### NFS

```yaml
apiVersion: kbo.kubebench.io/v1alpha1
kind: BackupStorage
metadata:
  name: nfs
spec:
  nfs:
    server: nfs.example.com
    path: /exports/backups
    mountOptions: ["nfsvers=4.1"]
```

- kbo creates a PersistentVolume `kbo-gateway-<storage>-<hash>` with the
  `nfs` source, the mount options and reclaim policy `Retain`, and a claim
  bound to it in the operator namespace. Changing server, path or options
  creates a new pair and removes the old one.
- The gateway runs as user and group `65532`. The export must let that
  user create directories and files: own the directory by `65532`, or
  squash all users to it (`all_squash,anonuid=65532,anongid=65532`), or
  set `spec.gateway.runAsUser` and `runAsGroup` to an owner the export
  accepts. With `root_squash` and a directory owned by root, writes fail
  and the storage stays `Unavailable`; the gateway's log has the probe's
  error.
- Without the `mount.nfs` helper on the node (a stock k3d node, for
  example) give an explicit version: `nfsvers=4.1`, or
  `nfsvers=3,nolock`. A failed mount shows as the gateway pod's waiting
  reason in the BackupStorage message.
- NFS has no transport encryption or authentication of its own in this
  configuration; keep the export on a trusted network
  ([security.md](security.md#storage-credentials-and-transport)).

### PersistentVolumeClaim

```yaml
apiVersion: kbo.kubebench.io/v1alpha1
kind: BackupStorage
metadata:
  name: shared
spec:
  pvc:
    claimName: backups
```

The claim must exist in the operator namespace; a volume of a shared
file system (`ReadWriteMany`) lets the gateway move between nodes. The
gateway sets `fsGroup` to its group so that it can write to volumes that
support it. A claim that a BackupStorage uses is never itself backed up.

### Azure Blob Storage

```yaml
apiVersion: v1
kind: Secret
metadata:
  name: azure-credentials
  namespace: kbo-system
stringData:
  # Exactly one of the two keys:
  sasToken: 'sv=2025-01-05&spr=https&se=2027-12-31T00%3A00%3A00Z&sr=c&sp=racwdl&sig=…'
  # accountKey: 'your-account-key'
---
apiVersion: kbo.kubebench.io/v1alpha1
kind: BackupStorage
metadata:
  name: azure
spec:
  prefix: clusters/production
  azure:
    account: kbobackups
    container: backups
    credentialsSecretRef:
      name: azure-credentials
```

- The container must exist. `endpoint` defaults to
  `https://<account>.blob.core.windows.net`; set it for another cloud
  (`https://<account>.blob.core.usgovcloudapi.net`,
  `https://<account>.blob.core.chinacloudapi.cn`) or a private endpoint
  under another name.
- Prefer a SAS token limited to the container: a container SAS (or an
  account SAS for the Blob service, containers and objects) with the
  permissions read, add, create, write, delete and list (`racwdl`); a
  `readOnly` storage needs read and list (`rl`). A shared key
  (`accountKey`) opens the whole account. A SAS expires: put a new one
  into the Secret in time, and the gateway restarts with it.
- Uploads go in blocks of 8 MiB, two at a time, and become the blob
  only when the list of blocks is committed: a failed or cancelled upload
  leaves no blob and an older one unchanged. The blocks of an upload that
  never committed are invisible and dropped by the service after a week.
- With soft delete or versioning on the account, the blobs of a deleted
  backup stay as deleted blobs or versions for the account's retention,
  and are billed until then. An immutability policy on the container
  makes the deletes of retention fail.
- Tested against the blob service emulator; accounts with a
  hierarchical namespace have not been tested.

### Google Cloud Storage

```bash
kubectl -n kbo-system create secret generic gcs-credentials \
  --from-file=serviceAccountKey=kbo-backups-key.json
```

```yaml
apiVersion: kbo.kubebench.io/v1alpha1
kind: BackupStorage
metadata:
  name: gcs
spec:
  prefix: clusters/production
  gcs:
    bucket: kbo-backups
    credentialsSecretRef:
      name: gcs-credentials
```

- The bucket must exist. The service account needs, on the bucket, to
  create, read, list and delete objects (`storage.objects.create`,
  `get`, `list`, `delete`: the role Storage Object User); a `readOnly`
  storage needs read and list (Storage Object Viewer).
- Only the JSON key of a service account (`"type": "service_account"`)
  is accepted: other credential configurations can make a client run a
  program or fetch a URL, and are refused. The gateway gets its access
  tokens from the key's `token_uri`.
- `endpoint` is for a private endpoint or an emulator; `/storage/v1/` is
  appended when the URL has no path.
- Uploads are resumable uploads in 16 MiB chunks, one chunk in the
  gateway's memory per upload. An object appears only when its last chunk
  is committed; a session that never finished expires after a week.
- Deleted objects stay in the bucket's soft-delete retention (7 days by
  default) and are billed until then; a retention policy or object hold
  makes the deletes of retention fail.
- Tested against a GCS emulator, with a service account key whose token
  endpoint is a stand-in.

### SFTP

```bash
ssh-keyscan -p 22 files.example.com                 # the host key line
ssh-keyscan -p 22 files.example.com | ssh-keygen -lf -   # its fingerprint
kubectl -n kbo-system create secret generic sftp-credentials \
  --from-file=privateKey=kbo-backup-key            # and/or --from-literal=password=…
```

```yaml
apiVersion: kbo.kubebench.io/v1alpha1
kind: BackupStorage
metadata:
  name: sftp
spec:
  prefix: clusters/production
  sftp:
    host: files.example.com
    port: 22
    path: /backups
    username: kbo
    credentialsSecretRef:
      name: sftp-credentials
    knownHosts: |
      files.example.com ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAA…
```

- `knownHosts` is required and always checked: the gateway refuses a
  server that cannot prove one of its keys, and the storage stays not
  ready with `the host key … is not in knownHosts` in the gateway's log.
  `ssh-keyscan` only shows what a server presents; compare the
  fingerprint with one the server's administrators give you before you
  pin it. The lines are those of an OpenSSH `known_hosts` file: hashed
  names, wildcards, `!` negation, `[host]:2222` for another port,
  `@cert-authority` for host certificates and `@revoked`. A bare key
  (`ssh-ed25519 AAAA…`) stands for the server whatever its name.
- `path` must exist and be writable by the user. A path without a
  leading `/` is relative to the login directory; on a server that locks
  users into a directory, an absolute path starts there.
- The gateway logs in with the private key first, then with the
  password (password authentication). A private key must not have a
  passphrase: it is in a Secret already.
- Every object is written under a temporary name
  (`<name>~<random>.tmp`), flushed to disk where the server offers
  `fsync@openssh.com`, and renamed into place with
  `posix-rename@openssh.com`, which replaces an older object in one
  step. A server without that extension gets the older object removed
  first. Files get the mode `0640` and directories `0750` where the
  server allows it; temporary files older than a day are removed when
  the gateway starts.
- The gateway keeps one SSH connection, checks it every 20 seconds and
  opens a new one when it broke.

### Encryption

Any storage can encrypt what it holds. The storage gateway encrypts every
object with age before it leaves the cluster and decrypts it on reading;
the keys stay in the gateway pod, as the storage credentials do, and the
storage only ever sees ciphertext. Agents and the backup format do not
change.

```bash
kbo storage keygen >kbo-age.txt          # a post-quantum age identity, with its public key as a comment
kubectl -n kbo-system create secret generic kbo-age --from-file=identity=kbo-age.txt
```

```yaml
apiVersion: kbo.kubebench.io/v1alpha1
kind: BackupStorage
metadata:
  name: s3
spec:
  s3:
    endpoint: https://s3.example.com
    bucket: backups
    credentialsSecretRef:
      name: s3-credentials
  encryption:
    secretRef:
      name: kbo-age
```

`kubectl get backupstorage -o wide` shows `Encrypted`. Keep a copy of the
identity outside the cluster: **without it no encrypted backup can be
read**, by kbo or anyone else. Two ways to make that safe:

- the key `recipients` of the same Secret lists more public keys, one per
  line, that can decrypt every object; keep the matching identity of one
  of them offline as a recovery key;
- to change keys, add the new identity as a second line of `identity`,
  let the backups made with the old one expire, then remove the old line.

Objects written before encryption was turned on stay readable. Whoever
may write to the storage can make such an object without any key, for
example replace a backup's manifests with plaintext ones that a restore
would apply: once every backup the storage holds is encrypted, set
`encryption.readUnencrypted: false`, and an unencrypted object is an
error instead of data (`kbo storage --encrypted-only` does the same
outside the cluster). All keys
of one storage must be of one family: post-quantum (`AGE-SECRET-KEY-PQ-1…`,
`age1pq1…`, what `kbo storage keygen` writes) or classic X25519
(`AGE-SECRET-KEY-1…`, `age1…`). The `kbo storage` commands read an
encrypted storage with `--age-identity kbo-age.txt`; every stored object is
also an ordinary age file (`age --decrypt -i kbo-age.txt …`).

See also: [Encrypt a storage](guides/encryption.md): recovery keys,
rotation and reading backups outside the cluster.

## First backup

```yaml
apiVersion: kbo.kubebench.io/v1alpha1
kind: Backup
metadata:
  name: first
spec:
  storageRef:
    name: s3
```

```bash
kubectl apply -f backup.yaml
kubectl get backup first -o wide -w        # phase of etcd, manifests and volumes
kubectl wait backup/first --for=condition=Complete --timeout=1h
kubectl describe backup first              # messages per part and per claim
```

Without filters a Backup takes the datastore snapshot, every object of
every namespace and the data of every bound filesystem claim.
`Completed` means every enabled part succeeded or was skipped by design;
`PartiallyFailed` means the backup is stored and restorable but a part or
a claim failed (the status says which and why); `Failed` means nothing
usable was stored.

- A claim that cannot be copied (a block volume, a `ReadWriteOncePod`
  claim in use that is read live) makes the backup `PartiallyFailed`. To
  leave it out on purpose, annotate it (or its namespace):
  `kubectl annotate pvc <claim> -n <namespace> kbo.kubebench.io/exclude=true`.
- A claim of a CSI driver with a VolumeSnapshotClass is copied from a
  snapshot (see [Volume snapshots](#volume-snapshots)); any other claim
  is copied from the live file system. A live copy of a running
  database's files is not consistent, and stopping its writes is not
  always enough: InnoDB, for one, keeps writing its files under a global
  read lock. Let a [pre-backup hook](#application-hooks) write a dump
  into the volume, or freeze the database only for a snapshot; the
  [database consistency guide](guides/database-consistency.md) shows
  both.
- The agents' Jobs stay for a day when they fail; their logs explain
  more: `kubectl -n kbo-system logs job/<job>` (the volume Jobs run in the
  claim's namespace).

## Back up one application

A Backup can be limited to applications: a workload with what it needs
to run, or a Helm release with everything it installed and its release
history ([configuration.md](configuration.md#applications)).

```yaml
apiVersion: kbo.kubebench.io/v1alpha1
kind: Backup
metadata:
  name: shop-before-upgrade
spec:
  storageRef:
    name: s3
  etcd:
    enabled: false          # a datastore snapshot always holds the whole cluster
  applications:
    - helmRelease: {namespace: shop, name: shop}
```

```bash
kubectl apply -f shop-before-upgrade.yaml
kubectl wait backup/shop-before-upgrade --for=condition=Complete --timeout=1h
kubectl get backup shop-before-upgrade -o jsonpath='{.status.applications}'
# [{"application":"HelmRelease shop/shop","claims":1,
#   "objects":"ConfigMap=1, Deployment=1, PersistentVolume=1, PersistentVolumeClaim=1, Secret=2, Service=1, ServiceAccount=1"}]
```

A workload is named by kind, namespace and name; a StatefulSet brings the
claims of all its replicas:

```yaml
spec:
  storageRef:
    name: s3
  etcd:
    enabled: false
  applications:
    - {kind: StatefulSet, namespace: db, name: postgres}
    - {kind: CronJob, namespace: db, name: vacuum}
```

The filters still narrow the selection: with
`manifests.excludedResources: [secrets]` the Secrets of the applications
are left out, with `volumes.enabled: false` their claims. A schedule
takes applications in its template like any other field.

To restore, delete nothing by hand beyond what is broken and create a
Restore of the backup as usual (see [Restore](#restore)); for a release,
`helm list`, `helm upgrade` and `helm rollback` work afterwards because
its storage Secrets are restored with it. A `namespaceMapping` that
would move a release's storage to another namespace is refused: Helm
keeps the namespace inside the release. Restore such a release into its
own namespace, for example in another cluster.

See also: [Back up and restore one application](guides/application-backup.md).

## Application hooks

A pod can ask for a command to run in it before its volumes are copied
and another after, for example to flush and lock a database and unlock
it again, or to write a dump into the volume. Put the annotations on the
pod (in a Deployment or StatefulSet: on the pod template):

```yaml
spec:
  template:
    metadata:
      annotations:
        kbo.kubebench.io/pre-backup: "pg_dump -U app app > /var/lib/postgresql/data/dump.sql"
        kbo.kubebench.io/post-backup: "rm -f /var/lib/postgresql/data/dump.sql"
        kbo.kubebench.io/hook-container: postgres   # default: the first container
        kbo.kubebench.io/hook-timeout: 10m          # default: 5m
        kbo.kubebench.io/hook-on-error: Fail        # or Continue
```

- The manager runs each command with `/bin/sh -c` in the named
  container (it needs a shell), with the container's own user and
  rights, through the API server's `pods/exec`. Only running pods that
  use a claim the backup copies take part.
- The pre-backup hook runs once before the first of the pod's claims is
  copied or snapshotted; the post-backup hook once after all of them
  ended, also when a copy failed and when the pre-backup hook failed.
  For a claim read from a [snapshot](#volume-snapshots) "ended" means
  that its VolumeSnapshot is ready to use: the post-backup hook does not
  wait for the copy, which reads the temporary claim restored from the
  snapshot (see [Hooks and snapshots](#hooks-and-snapshots)).
- A pre-backup hook that fails (a non-zero exit status, its timeout, the
  pod gone) fails the pod's volumes without copying them, unless
  `hook-on-error` is `Continue`: then they are copied and the backup
  counts a warning. A failed post-backup hook is a warning.
- A timeout ends kbo's wait, not the command: it goes on in the
  container until it ends by itself. Bound long work, such as a freeze,
  inside the command.
- What happened is in the Backup's status, with the exit code and the
  end of the output of a failed hook, and in `Warning` Events
  `HookFailed`. Invalid annotations (a `hook-timeout` out of range, a
  `hook-container` the pod does not have) fail the pod's hooks when the
  run is planned, with `invalid hook annotations: …` in the status and
  a `HookFailed` Event for each of the pod's hooks:

  ```bash
  kubectl get backup <backup> -o jsonpath='{.status.volumes.hooks}' | jq
  ```

- Write hooks so that running them twice does no harm: when the manager
  restarts during a post-backup hook, the hook runs again.
- `spec.volumes.hooks.enabled: false` on a Backup skips every hook of
  that run; the chart value `rbac.hooks: false` withholds `pods/exec`
  from the manager, and every hook then fails.

## Volume snapshots

A claim whose volume is provided by a CSI driver that supports snapshots
is copied from a snapshot by default (`spec.volumes.snapshot:
IfAvailable`): the files are those of one instant, and the copy does not
run next to the workload. For each such claim the operator

1. creates a `snapshot.storage.k8s.io/v1` VolumeSnapshot of the claim in
   its namespace, with the VolumeSnapshotClass of the claim's driver
   (the one annotated `snapshot.storage.kubernetes.io/is-default-class:
   "true"`, else the first by name, or `spec.volumes.snapshotClassName`);
2. waits until the snapshot is ready to use, at most until the run's
   `timeout`;
3. creates a temporary claim from the snapshot (same StorageClass, at
   least the same size, `ReadWriteOnce`, annotated
   `kbo.kubebench.io/exclude: "true"`), and runs the volume agent on it
   read-only, wherever the scheduler places it;
4. deletes the temporary claim and the snapshot when the agent is done,
   whatever its outcome.

The status of each volume says how it was read (`method: Snapshot` or
`Live`), and so does its descriptor in the storage.

| `snapshot` | Claim that can be snapshotted | Claim that cannot |
|---|---|---|
| `IfAvailable` (default) | from a snapshot | live; a snapshot that fails or is refused also falls back to live, with a `SnapshotUnavailable` Event on the Backup |
| `Always` | from a snapshot | `Failed`, with the reason |
| `Never` | live | live |

A claim cannot be snapshotted when its volume is not a CSI volume (for
example `local-path` or `hostPath`), when the cluster does not serve the
VolumeSnapshot API, when no VolumeSnapshotClass is for its driver, or when
neither the claim nor its volume names a StorageClass to restore the
snapshot with.

Requirements:

- The snapshot CustomResourceDefinitions and the snapshot controller,
  the CSI driver's snapshot sidecar, and a VolumeSnapshotClass for the
  driver. Without them every claim is copied live (with `IfAvailable`).
- The operator's ClusterRole (from the chart) may create and delete
  VolumeSnapshots and PersistentVolumeClaims in every namespace and read
  VolumeSnapshotClasses. A ClusterRole that may not list
  VolumeSnapshotClasses (one kept from an older release, or your own)
  makes `IfAvailable` copy every claim live.
- Room for the temporary claim: it is a full volume restored from the
  snapshot, for the time of the copy. A ResourceQuota that refuses it
  makes `IfAvailable` copy the claim live.
- A VolumeSnapshotClass with `deletionPolicy: Delete`. With `Retain` the
  snapshot's content and its data stay in the storage system after kbo
  deleted the VolumeSnapshot; remove them there. Likewise, a StorageClass
  with `reclaimPolicy: Retain` keeps the volume of each temporary claim.

Nothing is left behind: the VolumeSnapshot and the temporary claim are
owned by the Backup and labelled `kbo.kubebench.io/backup: <backup>` and
`app.kubernetes.io/component: volume-snapshot`. A run that finishes or
times out deletes the ones it still has, and so does the Backup's
finalizer when it is deleted during the run. To look for them:
`kubectl get volumesnapshots,pvc -A -l app.kubernetes.io/component=volume-snapshot`.

A snapshot is crash-consistent: what the application had written to the
volume at that moment, like after a power cut. Databases recover from
that state; one that keeps data in memory only still needs its own dump.

### Hooks and snapshots

With both, the application is paused only for the snapshot:

1. the pre-backup hook runs (flush, lock, freeze);
2. the VolumeSnapshot of each of the pod's claims is requested;
3. once every one of them is ready to use, the post-backup hook runs
   (unlock), while the copies still read the temporary claims.

A claim whose snapshot fails or is refused and falls back to a live copy
(`IfAvailable`) keeps the post-backup hook waiting until that copy ended,
as without snapshots. A snapshot is crash-consistent by itself; a hook
that flushes and locks the database before it makes it
application-consistent.

See also: [Consistent database backups](guides/database-consistency.md):
freeze and dump hooks for common databases, checked by a restore.

## Schedules and retention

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
  template:
    spec:
      storageRef:
        name: s3
```

- Backups are named `nightly-<yyyymmddhhmmss>` (the scheduled time in
  UTC) and labelled `kbo.kubebench.io/schedule=nightly`:
  `kubectl get backups -l kbo.kubebench.io/schedule=nightly`.
- After every finished backup the retention deletes the backups that no
  keep rule keeps, data included. Failed and partially failed backups
  never count for the keep rules; the newest `keepFailed` (default 3) of
  them stay for inspection. Without any keep rule every completed
  backup is kept; failed ones beyond `keepFailed` are still deleted.
- `suspend: true` stops new runs. A run missed while the operator was
  down starts once, unless `startingDeadlineSeconds` has passed.
- Deleting a schedule keeps its backups.
- A single Backup can expire on its own with `ttl`.

## Incremental volume copies

A schedule can store each volume incrementally: only the files that
changed since the newest earlier copy of the same claim, with a full copy
at least every `fullEvery` runs.

```yaml
apiVersion: kbo.kubebench.io/v1alpha1
kind: BackupSchedule
metadata:
  name: hourly
spec:
  schedule: "0 * * * *"
  fullEvery: 24          # a full copy at least once a day
  retention:
    keepLast: 48
  template:
    spec:
      storageRef:
        name: s3
      volumes:
        incremental:
          mode: Auto
```

- Every copy also stores a **file index** of the whole tree. With
  `mode: Auto` a claim is copied incrementally when an earlier copy can
  be its parent: the newest completed or partially failed Backup of the
  same schedule in the same storage, not imported, whose copy of the
  claim completed and has a file index, of the same claim (UID and
  PersistentVolume: a claim deleted and created again starts with a full
  copy), and whose chain is shorter than `fullEvery`. Otherwise the copy is
  full. `kubectl get backup <name> -o yaml` shows each volume's `type`,
  `parent`, `depth` and `bytesSaved`.
- An unchanged file is recognized by its metadata (size, modification
  and change time, inode, mode, owner, extended attributes). A file whose
  change time or inode differs while the rest matches (a volume restored
  from a snapshot, a tool that sets times back) is read and compared by
  checksum, so its unchanged contents are not stored again. So is a file
  that changed within three seconds before the previous copy read it (or
  before its snapshot was taken): a write in the same tick of the file
  system's clock could have left its times as they were.
  `changeDetection: Content` compares every file by checksum, which reads
  the whole volume each time; use it for workloads that write files
  through shared memory mappings, whose times the kernel may update late.
  A changed file is stored whole.
- Hooks and snapshots work as for full copies: an incremental copy reads
  the temporary claim of a snapshot like a live claim.
- **Restore** needs nothing special: the operator finds the chain from
  the backup's own data in the storage (also for a backup imported into
  another cluster) and restores the newest tree in one pass, verifying
  every copy. `kbo storage download` writes the merged tree as one tar
  archive; `kbo storage verify` reads the whole chain.
- **Deleting**: the data of a backup stays as long as another Backup of
  the cluster depends on it. Retention keeps the parents of every backup
  it keeps (so `keepLast: N` holds up to `N + fullEvery - 1` backups); a
  parent deleted by hand or by its `ttl` stays in phase `Deleting`, with
  the names of its dependents in its message, until they are gone. This
  holds also with the annotation `kbo.kubebench.io/skip-data-deletion`
  or a storage that is gone or read-only: delete the dependents first. A
  Backup with `deletionPolicy: Retain` is only based on backups that
  retain their data too, and never waits.
- Older kbo versions cannot read backups with incremental copies (their
  index and descriptors have storage format 2) and say so; backups with
  full copies only stay readable by them. Once a backup has incremental
  copies, do not go back to an older kbo: besides not restoring them, its
  retention and `ttl` do not know the chains and would delete parents
  that newer backups need.
- One-off Backups default to `mode: Never`. A one-off Backup with `Auto`
  is based on earlier one-off Backups (those of no schedule).

See also: [Schedules and retention](guides/schedules-and-retention.md):
retention, expiry and how chains change what a schedule keeps.

## Limiting a backup's impact

By default a run is as fast as its nodes, the network and the storage
allow. These settings of a Backup, a Restore or a schedule's template
keep it from saturating them:

```yaml
apiVersion: kbo.kubebench.io/v1alpha1
kind: BackupSchedule
metadata:
  name: nightly
spec:
  schedule: "0 2 * * *"
  template:
    spec:
      storageRef:
        name: s3
      timeout: 12h               # a limit makes a run longer
      bandwidth: 50Mi            # bytes per second, all agents together
      priorityClassName: backup-low
      compression: Fastest       # less CPU, larger backups
      etcd:
        resources:
          requests: {cpu: 100m, memory: 128Mi}
          limits: {memory: 512Mi}
      manifests:
        resources:
          limits: {cpu: 500m, memory: 1Gi}
      volumes:
        parallelism: 2           # volumes copied at the same time
        resources:
          requests: {cpu: 250m, memory: 128Mi}
          limits: {cpu: "1", memory: 1Gi}
```

**Bandwidth.** `spec.bandwidth` bounds what the run's agents send to the
storage gateway (a Restore: what they receive from it), all of them
together, in bytes per second as a quantity (`50Mi`, `500Ki`, `1G`), at
least `64Ki`. It counts the data as stored: after compression, so a
volume of compressible files takes longer to read than its stored size
suggests. Each agent gets an equal share when it starts: the limit
divided by the number of the run's agents that can still run at the same
time. For a Backup that is one for the datastore snapshot and one for the
manifest export while they have not finished, plus the smaller of
`volumes.parallelism` and the number of volumes not yet copied. With
`bandwidth: 40Mi`, a snapshot, an export and ten volumes at parallelism 2,
the first four agents get `10Mi` each; volumes that start after the
snapshot and the export ended get `20Mi`; the last volume, alone, gets
`40Mi`. An agent keeps the share it started with, so the run may use less
than its limit while early agents finish, but never more. A Restore's
object restore runs alone and gets the whole limit; its volume agents
share it like a Backup's. The share is in the annotation
`kbo.kubebench.io/bandwidth` of each agent's Job and pod:

```sh
kubectl get jobs -A -l kbo.kubebench.io/backup=<backup> \
  -o custom-columns='NAMESPACE:.metadata.namespace,JOB:.metadata.name,BANDWIDTH:.metadata.annotations.kbo\.kubebench\.io/bandwidth'
```

Within a second, an agent may send up to one piece (an eighth of a
second at its share, at most 256 KiB) at once, and a restore agent's
kernel may take in some of the data ahead of the agent; over a few
seconds the rate holds. A throttled transfer moves a piece several times
a second, so the gateway never mistakes it for a stalled one.

A limit makes a run take longer: 100 GiB stored at `50Mi` take about 35
minutes, at `10Mi` about three hours. Raise `spec.timeout` (6 hours by
default) to match; a run that reaches it fails. A datastore snapshot of
etcd is streamed while it is uploaded, and etcd holds the snapshot's read
transaction open for as long as that takes; for a large etcd database,
take the snapshot in a Backup of its own without a limit
(`manifests.enabled: false`, `volumes.enabled: false`). The alert
`KboBackupTooOld` gives a schedule its interval times
`prometheusRule.backupAgeFactor` plus `backupAgeGraceSeconds` (two hours
by default) for its next completed backup; when a limit makes its runs
longer than that grace, raise it.

`spec.gateway.bandwidth` of a BackupStorage bounds everything its
gateway receives and sends, every run and reader together: overlapping
schedules, a restore during a backup. It is at least `1Mi`; listings,
deletions and the gateway's probes are not limited. Changing it restarts
the gateway, which breaks the transfers in progress (an agent's Job
retries once), so change it between runs. Both limits apply: an agent
gets the smaller of its share and what the gateway lets through.

**CPU and memory.** Each part has its own `resources`: `spec.etcd`, the
datastore snapshot; `spec.manifests`, the manifest export (in a Restore
the object restore); `spec.volumes`, every volume agent. A part without
them gets the chart's `agents.resources`. A part's `resources` replace
the defaults as a whole, so give requests and limits together. A CPU
limit slows reading and compressing a volume; `compression: Better` or
`Best` need more CPU time and memory than `Default`.

**Priority.** `spec.priorityClassName` (default: the chart's
`agents.priorityClassName`, which is none) sets the PriorityClass of the
run's agent pods; the class must exist. A class with a low value lets
the scheduler evict an agent for a workload; an evicted agent's Job
retries once, then the part or volume fails. A class with a high value
can evict workloads instead.

**Compression.** `spec.compression` trades CPU time for size: `Fastest`
(about zstd level 1), `Default` (level 3), `Better` (about level 7,
twice the CPU time of `Default`) or `Best` (about level 11, several
times more). Every level is plain zstd that every kbo version and the
`zstd` tool read.

**Fewer things at once.** `volumes.parallelism` (default 2) bounds the
volumes copied or restored at the same time, and so the nodes and
claims busy at once. Schedules that start at the same time share the
storage: stagger their `schedule`, or bound the storage with
`spec.gateway.bandwidth`.

## Restore

A Restore restores objects and volume data from a Backup that is
`Completed` or `PartiallyFailed`:

```yaml
apiVersion: kbo.kubebench.io/v1alpha1
kind: Restore
metadata:
  name: shop
spec:
  backupRef:
    name: nightly-20261208020000
  includedNamespaces: [shop]
```

```bash
kubectl get restore shop -o wide -w
kubectl describe restore shop
```

It runs in three steps: Namespaces, CustomResourceDefinitions,
StorageClasses, PersistentVolumes and claims first; then the data of each
selected claim; then everything else, workloads last, so that they start
on restored data.

- **Existing objects** are left as they are (`existingResourcePolicy:
  Skip`). `Update` applies the backed-up object over the existing one.
- **Volumes** are filled only when the claim exists, is not in use by a
  pod, and is empty. Stop the workload first when you restore into an
  existing claim, and set `volumes.overwrite: true` to restore into a
  volume that holds files (files of the backup replace files with the
  same path; others stay).
- **System namespaces** (`kube-system`, `kube-public`,
  `kube-node-lease`) and the operator namespace are restored only when
  `includedNamespaces` names them.
- **Cluster-scoped objects**: `clusterResources: Auto` restores only what
  the selected namespaces need; `All` restores every cluster-scoped
  object of the backup that passes the filter. Dynamically provisioned
  PersistentVolumes are never restored: the claim gets a new volume.
- **kbo's own objects** (BackupStorages, BackupSchedules and the
  CustomResourceDefinitions of kbo) are backed up, but restored only
  when `includedResources` names their type, such as
  `backupschedules.kbo.kubebench.io`; a full restore leaves them out.
- **Reports**: each stage writes `restores/<restore>/report-<stage>.json`
  to the storage with the outcome of every object, failures first. On a
  `readOnly` storage the report cannot be written: the restore counts
  a warning per stage, and its message says
  `manifests: the report could not be written: the storage is read-only`.
- Restored objects carry `kbo.kubebench.io/restore=<restore>`.

### Single objects and files

A Restore can name what it restores
([configuration.md](configuration.md#selective-restores)):

```yaml
apiVersion: kbo.kubebench.io/v1alpha1
kind: Restore
metadata:
  name: shop-repair
spec:
  backupRef:
    name: nightly-20261208020000
  manifests:
    includedObjects:
      - {kind: ConfigMap, namespace: shop, name: settings}
  volumes:
    overwrite: true
    items:
      - {namespace: shop, claim: data, paths: [orders/2026-12.db]}
      - {namespace: shop, claim: data, targetClaim: scratch, targetPath: from-backup, paths: [orders]}
```

- **Objects**: only the named ones, with their Namespace, the
  CustomResourceDefinition of a custom resource and the statically
  provisioned PersistentVolume of a claim. The namespace and resource
  filters and the label selector still apply; what they leave out of
  the named objects is counted as `skipped`, and a named object the
  backup lacks as `failed`, each with its reason in the report.
- **Files**: each item restores one claim of the backup, whole or only
  some `paths` (a file, a link or a directory with everything below
  it), into the claim itself or into `targetClaim` of the same
  (mapped) namespace, at its root or below `targetPath`. The target
  claim must exist and no pod may use it: stop the workload for an
  in-place restore, or restore into another claim to compare first.
  With `overwrite` the restored files replace those that exist;
  without it they are left and counted in the item's `skippedFiles`.
  Files that are not selected keep their contents, inode and time.
- From an incremental copy each path comes in its newest version, and a
  path deleted in the chain is not there: `the backup holds nothing at
  "<path>"` fails the item before anything is written.
- The volume Job gets a read token for the copy of the source claim
  (and its chain) only, like a whole-volume restore.

### Into another namespace

```yaml
apiVersion: kbo.kubebench.io/v1alpha1
kind: Restore
metadata:
  name: shop-copy
spec:
  backupRef:
    name: nightly-20261208020000
  includedNamespaces: [shop]
  namespaceMapping:
    shop: shop-copy
```

The objects' namespace, the namespace of RoleBinding and
ClusterRoleBinding subjects, the `claimRef` of a PersistentVolume and the
annotation `meta.helm.sh/release-namespace` are rewritten. A mapping that
would move the storage Secrets of a Helm release
(`sh.helm.release.v1.*`) is refused before anything is restored: Helm
keeps the release's namespace inside them, so the release would not work
in the new namespace.

### Into another cluster

Install kbo in the other cluster and create a BackupStorage that points
at the same destination and prefix. Every `syncPeriod` (default `10m`)
the operator creates a Backup object, labelled
`kbo.kubebench.io/imported=true`, for each complete backup it finds:

```yaml
apiVersion: kbo.kubebench.io/v1alpha1
kind: BackupStorage
metadata:
  name: production
spec:
  prefix: clusters/production
  readOnly: true
  syncPeriod: 5m
  s3:
    endpoint: https://s3.example.com
    bucket: backups
    credentialsSecretRef:
      name: s3-credentials
```

```bash
kubectl get backups -l kbo.kubebench.io/imported=true
```

Then create a Restore as above, with `namespaceMapping` if needed.
An imported Backup gets `deletionPolicy: Retain` and no `ttl`, and does
not belong to a schedule: the data may belong to another cluster, so
deleting the object here never deletes it. A backup whose expiry has
passed is not imported. When the other cluster deletes a backup (its
retention, a `ttl`), the next scan deletes the imported object whose
index the storage no longer holds, with an `ImportRemoved` Event; it
never deletes data, and never a Backup this cluster took itself.
`readOnly: true` is still recommended for a cluster that only restores.

See also: [Migrate applications to another cluster](guides/migrate-cluster.md).

## Disaster recovery

For a cluster that was rebuilt or replaced:

1. Install kbo ([Install](#install)).
2. Create the credentials Secret, and the Secret with the age
   identities of an encrypted storage, from copies kept outside the
   cluster. Create a BackupStorage with the same name, destination,
   prefix and `encryption` as before, with `readOnly: true` until the
   cluster takes its own backups again.
3. Wait until the backups are imported: `kubectl get backups`.
4. Create a Restore of the backup you need, for every namespace or for
   selected ones. `clusterResources: All` brings back every
   cluster-scoped object as well, except kbo's own: the old
   BackupStorages and BackupSchedules stay out, so that no schedule runs
   against the read-only storage:

   ```yaml
   apiVersion: kbo.kubebench.io/v1alpha1
   kind: Restore
   metadata:
     name: rebuild
   spec:
     backupRef:
       name: nightly-20261208020000
     manifests:
       clusterResources: All
   ```

5. Once the old cluster can no longer write to the prefix, set
   `readOnly: false` and bring the schedules back: apply them from your
   own copies, or restore them from the same backup with
   `manifests.clusterResources: All`,
   `manifests.includedResources: [backupschedules.kbo.kubebench.io]` and
   `volumes.enabled: false` (they are restored only when named so).

The [disaster recovery guide](guides/disaster-recovery.md) walks
through these steps, and through the recovery of a datastore, a
namespace or a volume.

If the control plane itself has to go back in time, restore the
datastore snapshot instead, as below. Volume data is not part of the
snapshot: restore it with a Restore afterwards if needed.

### Restoring the datastore

The operator never restores etcd or the SQLite datastore: that replaces
the whole cluster state and is done on the control-plane nodes, with the
API server stopped. These are procedures for administrators. Read them to
the end before you start, try them on a disposable cluster first, and
keep a copy of the current datastore.

First get the snapshot of a backup, on any machine that reaches the
storage (for NFS, mount the export and use `--dir`):

```bash
export AWS_ACCESS_KEY_ID='your-access-key-id' AWS_SECRET_ACCESS_KEY='your-secret-access-key'
kbo storage show nightly-20261208020000 \
  --s3-endpoint https://s3.example.com --s3-bucket backups --prefix clusters/production
kbo storage download nightly-20261208020000 etcd -o snapshot.db \
  --s3-endpoint https://s3.example.com --s3-bucket backups --prefix clusters/production
```

`download` checks every checksum and writes the file only when all of
them hold. `show` says whether the part is an etcd snapshot (`Etcd`) or a
SQLite database (`SQLite`). Copy the file to the control-plane node.

**k3s with embedded etcd.** Stop k3s on every server
(`sudo systemctl stop k3s`). On one server, reset the cluster from the
snapshot:

```bash
sudo k3s server --cluster-reset --cluster-reset-restore-path=/root/snapshot.db
sudo systemctl start k3s
```

k3s restores the snapshot, logs "Managed etcd cluster membership has
been reset, restart without --cluster-reset flag now" and stops; the
`systemctl start` then runs it normally. Where k3s is started by
something else (a container, k3d), put the two options in a drop-in file
instead, start the server once, wait for that log line, remove the file
and start it again:

```yaml
# /etc/rancher/k3s/config.yaml.d/90-restore.yaml
cluster-reset: true
cluster-reset-restore-path: /var/lib/rancher/k3s/server/db/snapshot.db
```

The server must use the token of the cluster that took the snapshot
(`--token` or `token:` in `/etc/rancher/k3s/config.yaml` when it is not
the same server). On each other server, remove
`/var/lib/rancher/k3s/server/db` and start k3s so that it joins again.
RKE2 offers the same options on `rke2 server`.

**kubeadm.** On a single control-plane node: stop the API server and
etcd by moving their static Pod manifests away, restore the snapshot
into a new directory as the same etcd member, put it in the place of
etcd's data directory and bring both back. This needs `etcdutl` of the
etcd version the cluster runs (the tag of the image in
`/etc/kubernetes/manifests/etcd.yaml`: `registry.k8s.io/etcd:3.7.0-0`
is etcd 3.7.0), from the etcd release of that version; kubeadm does not
install it.

```bash
# 1. Stop the API server and etcd; wait until crictl lists neither.
sudo mkdir -p /root/manifests-stopped
sudo mv /etc/kubernetes/manifests/kube-apiserver.yaml /etc/kubernetes/manifests/etcd.yaml /root/manifests-stopped/
sudo crictl ps --name '^(etcd|kube-apiserver)$'

# 2. Restore the snapshot as the same member, its revisions moved on.
m=/root/manifests-stopped/etcd.yaml
name=$(sudo sed -n 's/.*--name=//p' $m)
peer=$(sudo sed -n 's/.*--initial-advertise-peer-urls=//p' $m)
sudo etcdutl snapshot restore /root/snapshot.db --data-dir /var/lib/etcd-restored \
  --name "$name" --initial-cluster "$name=$peer" --initial-advertise-peer-urls "$peer" \
  --bump-revision 1000000000 --mark-compacted

# 3. Put it in the place of the data directory, keep the old one, start both.
sudo mv /var/lib/etcd /var/lib/etcd-before-restore
sudo mv /var/lib/etcd-restored /var/lib/etcd
sudo mv /root/manifests-stopped/etcd.yaml /root/manifests-stopped/kube-apiserver.yaml /etc/kubernetes/manifests/

# 4. Once "kubectl get --raw /readyz" answers ok, on every node:
sudo systemctl restart kubelet
```

- `--name`, `--initial-cluster` and `--initial-advertise-peer-urls`
  keep the member as it was. Without them `etcdutl` makes a member
  called `default` with the peer URL `http://localhost:2380`; etcd still
  starts, but other members find it at that URL, so a control-plane node
  that joins later would not reach it.
- `--bump-revision` and `--mark-compacted`, as the etcd documentation
  recommends for Kubernetes, move the revisions past every one a client
  saw before the restore and mark them compacted. Every watch of the API
  server's clients ends and they list again, instead of waiting for
  revisions that now mean other changes; the kubelets report again what
  their pods really do. 1000000000 is enough for a snapshot a week old
  at 1 500 writes a second.
- The data directory keeps its path, `/var/lib/etcd` (kubeadm's
  `etcd.local.dataDir`; use yours if you changed it). `etcd.yaml` and the
  `kubeadm-config` ConfigMap stay right, so a later `kubeadm upgrade`
  does not write a manifest for the old data again.
- kube-controller-manager and kube-scheduler restart on their own: they
  lose their leader lease while the API server is stopped. The kubelets
  are restarted so that none works from what it knew before the restore,
  as the Kubernetes documentation recommends.

The certificates in `/etc/kubernetes/pki` are not in the snapshot; they
must be those of the cluster that took it. With several etcd members,
stop the API server and etcd on every control-plane node and restore
every member from the same snapshot, each with its own `--name` and
`--initial-advertise-peer-urls` and one `--initial-cluster` that lists
all of them (and the same `--initial-cluster-token`), as the etcd
documentation for disaster recovery describes.

**k3s with SQLite.** On the server:

```bash
sudo systemctl stop k3s
sudo cp -a /var/lib/rancher/k3s/server/db /root/db-before-restore
sudo rm -f /var/lib/rancher/k3s/server/db/state.db-wal /var/lib/rancher/k3s/server/db/state.db-shm
sudo install -m 0600 /root/snapshot.db /var/lib/rancher/k3s/server/db/state.db
sudo systemctl start k3s
```

Keep the server token of the cluster that took the backup
(`/var/lib/rancher/k3s/server/token`): k3s needs it to use the data in
the datastore.

The k3s procedures (embedded etcd with the drop-in file, and SQLite) are
run by the end-to-end test `make e2e-datastore` on k3d, the kubeadm
procedure on a single control-plane node by `make e2e-kubeadm` on kind.
The RKE2 procedure and kubeadm with several etcd members are not
covered by a test.

**After the restore.** The snapshot holds kbo's objects as they were when
it was taken, including the Backup that took it, still in progress. When
the operator starts again it finds that run's index in the storage and
takes the finished status from it instead of resuming the run, so the
stored data stays as it is. Until the storage answers, such a run waits;
it never deletes a directory that holds its own finished index. The
snapshot also holds that run's agent Jobs, running: the operator deletes
them, and an agent pod that starts again before that refuses to write
into the finished backup (its Job fails with `the directory already
holds a finished artifact`). Keep the
downloaded file until the cluster is healthy all the same, then check
`kubectl get kbo` and take a new backup.

## Upgrades

Read the [CHANGELOG](../CHANGELOG.md) of every version in between.
Backups and restores that run during the upgrade finish on the gateway
they started with: the new operator (0.7.0 or later, whatever version it
replaces) keeps a gateway's pod, with the old image, while a run uses its
storage, and updates it once none does. Meanwhile the storage stays
`Ready` and says `A gateway update waits for <n> runs: …` (`kubectl get
backupstorage -o wide`, condition `GatewayUpToDate=False`). Runs that
start meanwhile use the old gateway too; its protocol has not changed
since 0.4. The wait is bounded by the longest timeout of the runs (6h by
default); a run still going then may fail, and a Warning Event
`GatewayUpdateForced` says so. To know when every gateway runs the new
version:

```bash
kubectl wait backupstorage --all --for=condition=GatewayUpToDate --timeout=6h
```

| Install | Upgrade |
|---|---|
| Helm | `helm upgrade kbo oci://ghcr.io/shavell/charts/kbo --version <new> -n kbo-system --reset-then-reuse-values` |
| Manifests | `kubectl apply -f https://github.com/Shavell/kbo/releases/download/v<new>/kbo.yaml` |

`--reset-then-reuse-values` needs Helm 3.14 or newer. With an older Helm,
`--reuse-values` works as well: it keeps the defaults of the installed
chart, and the chart treats a value that a newer chart added and the
older one lacked (such as `rbac.hooks`) as its default.

The CRDs are templates of the chart, so `helm upgrade` updates them with
the operator. With `crds.create=false`, apply the release's
`kbo-crds.yaml` first. Gateways restart with the new image once no run
uses their storage; backups in the storage keep their format, and a
reader refuses only a format version newer than its own. Going back to an older version is not supported once
the newer one wrote a format the older cannot read (for example
[incremental volume copies](#incremental-volume-copies)).

## Uninstall

Deleting a BackupStorage deletes the Backup objects that use it **without
touching their data**; deleting a Backup deletes its data unless its
`deletionPolicy` is `Retain`. To remove kbo and keep every backup in the
storage, remove the objects in this order while the operator still runs:

```bash
kubectl delete backupschedules --all
kubectl delete restores --all
kubectl delete backupstorages --all      # Backup objects go, data stays
```

| Install | Remove | Also remove the CRDs and the namespace |
|---|---|---|
| Helm | `helm uninstall kbo -n kbo-system` (the CRDs stay, `crds.keep`) | `kubectl delete crd backupstorages.kbo.kubebench.io backups.kbo.kubebench.io backupschedules.kbo.kubebench.io restores.kbo.kubebench.io && kubectl delete namespace kbo-system` |
| Manifests | `kubectl delete -f kbo.yaml` (CRDs and namespace included) | — |

The data in the storage is never touched by an uninstall: delete it in
the storage itself when you no longer need it. A Backup or BackupStorage
that still exists after the operator is gone keeps its finalizer; remove
the objects before the operator, as above.
