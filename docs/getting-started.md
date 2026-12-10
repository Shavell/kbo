# Getting started

This tutorial takes about 15 minutes. On a throwaway local cluster you
install kbo, create a storage, back up a small application, delete it,
restore it and check that its data is back. No storage server is
needed: the backups stay on your machine.

You will meet three of kbo's four custom resources: a **BackupStorage**
(where backups go), a **Backup** (one backup run) and a **Restore** (one
restore run). [Concepts](concepts.md) explains them and the fourth, the
BackupSchedule.

## What you need

- Docker and [k3d](https://k3d.io) 5 (the tutorial was tested with k3d
  5.9.0, which starts k3s v1.35.5);
- kubectl, and Helm 3.8 or newer;
- network access to pull the chart and the images.

## 1. Create a cluster

Create a k3d cluster that gets its own kubeconfig file, so that your
default kubeconfig and its contexts stay as they are:

```bash
mkdir kbo-tutorial && cd kbo-tutorial
k3d cluster create kbo-tutorial --kubeconfig-update-default=false --kubeconfig-switch-context=false
k3d kubeconfig get kbo-tutorial > kbo-tutorial.kubeconfig
chmod 600 kbo-tutorial.kubeconfig
export KUBECONFIG=$PWD/kbo-tutorial.kubeconfig
kubectl get nodes
```

```text
NAME                  STATUS   ROLES           AGE   VERSION
k3d-kbo-tutorial-server-0   Ready    control-plane   8s    v1.35.5+k3s1
```

The file holds the cluster's administrator credentials, hence the
`chmod`. Every `kubectl` and `helm` command below runs in this terminal
and uses `KUBECONFIG`. In another terminal, export it again first.

The cluster is a single k3s server that keeps its state in SQLite, so
the datastore part of your backup will be a copy of that database.

## 2. Install kbo

```bash
kubectl create namespace kbo-system
kubectl label namespace kbo-system pod-security.kubernetes.io/enforce=privileged
helm install kbo oci://ghcr.io/shavell/charts/kbo --version 0.6.0 --namespace kbo-system
kubectl -n kbo-system rollout status deploy/kbo
```

```text
deployment "kbo" successfully rolled out
```

The `privileged` label is there for one pod: the agent that copies the
datastore runs as root on the control-plane node and reads the database
from the node's disk. Every other pod in `kbo-system` meets the
`restricted` level. [Deploying kbo](deployment.md#install) has the other
ways to install, among them a single manifest file.

The chart installs the four CustomResourceDefinitions and the operator,
the Deployment `kbo`.

## 3. Create a storage

A BackupStorage says where backups go: an S3-compatible bucket, an NFS
export or a PersistentVolumeClaim. To keep this tutorial self-contained
it uses a claim in the operator namespace.

> **For trying kbo only.** This storage lives inside the cluster, on the
> disk of its only node: when the cluster is gone, so are its backups.
> For real backups use an S3-compatible bucket or an NFS export outside
> the cluster ([S3](deployment.md#s3-compatible-object-storage),
> [NFS](deployment.md#nfs)).

Save this as `storage.yaml`:

```yaml
# storage.yaml
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: backups
  namespace: kbo-system
spec:
  accessModes: [ReadWriteOnce]
  resources:
    requests:
      storage: 2Gi
---
apiVersion: kbo.kubebench.io/v1alpha1
kind: BackupStorage
metadata:
  name: local
spec:
  pvc:
    claimName: backups
```

```bash
kubectl apply -f storage.yaml
kubectl wait backupstorage/local --for=condition=Ready --timeout=5m
kubectl get kbst
```

```text
NAME    TYPE   TARGET          PHASE   BACKUPS   AGE
local   PVC    pvc://backups   Ready             32s
```

For every BackupStorage the operator starts a **storage gateway**, the
Deployment `kbo-gateway-local` in `kbo-system`. It is the only pod that
mounts the claim (or, for S3, holds the credentials); everything else
reaches the storage through it. The storage is `Ready` once the gateway
has written, read back and deleted a small test object.

`BACKUPS` counts the backups found in the storage at its last scan,
which runs every `syncPeriod` (10 minutes by default); it stays empty
until then.

## 4. Deploy a sample application

The application is one pod with a claim mounted at `/data`. Save this as
`demo.yaml`:

```yaml
# demo.yaml
apiVersion: v1
kind: Namespace
metadata:
  name: demo
---
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: data
  namespace: demo
spec:
  accessModes: [ReadWriteOnce]
  resources:
    requests:
      storage: 100Mi
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: notes
  namespace: demo
spec:
  replicas: 1
  selector:
    matchLabels:
      app: notes
  template:
    metadata:
      labels:
        app: notes
    spec:
      terminationGracePeriodSeconds: 1   # stop at once when deleted
      containers:
        - name: notes
          image: busybox:1.37
          command: ["sleep", "infinity"]
          volumeMounts:
            - name: data
              mountPath: /data
      volumes:
        - name: data
          persistentVolumeClaim:
            claimName: data
```

Deploy it and write a file into its volume:

```bash
kubectl apply -f demo.yaml
kubectl -n demo rollout status deploy/notes
kubectl -n demo exec deploy/notes -- sh -c 'echo "kbo was here" > /data/hello.txt'
kubectl -n demo exec deploy/notes -- cat /data/hello.txt
```

```text
kbo was here
```

## 5. Back up

Save this as `backup.yaml`:

```yaml
# backup.yaml
apiVersion: kbo.kubebench.io/v1alpha1
kind: Backup
metadata:
  name: first
spec:
  storageRef:
    name: local
```

A Backup without filters takes everything: the datastore, every object
of every namespace and the files of every bound claim. Create it and
watch it (press Ctrl+C once the phase is `Completed`):

```bash
kubectl apply -f backup.yaml
kubectl get kbb -w
```

```text
NAME    STORAGE   PHASE   SIZE   STARTED   EXPIRES   AGE
first   local                                        0s
first   local     InProgress          1s                  2s
first   local     InProgress          5s                  6s
first   local     InProgress          6s                  7s
first   local     Completed    3.5 MiB   18s                 19s
```

`kbb` is the short name of Backup. The columns:

| Column | Meaning |
|---|---|
| `NAME` | The Backup's name; it is also the backup's directory in the storage |
| `STORAGE` | The BackupStorage it writes to (`spec.storageRef.name`) |
| `PHASE` | `Pending` (waits for its storage), `InProgress`, then `Completed`, `PartiallyFailed` (stored and restorable, but a part or a volume failed) or `Failed` (nothing usable was stored); `Deleting` while its data is removed |
| `SIZE` | What the backup takes in the storage, compressed |
| `STARTED` | How long ago the run started |
| `EXPIRES` | When the backup is deleted; empty without `spec.ttl` |
| `AGE` | How long ago the object was created |

While the Backup is `InProgress`, the operator runs one Job per part,
called an **agent**: one copies the datastore, one exports the objects,
and one per claim copies the claim's files. The Jobs of a successful run
are deleted when it ends.

`-o wide` adds the phase of each part and the message, which explains a
failure:

```bash
kubectl get kbb first -o wide
```

```text
NAME    STORAGE   PHASE       SIZE      STARTED   EXPIRES   AGE   ETCD        MANIFESTS   VOLUMES     MESSAGE
first   local     Completed   3.5 MiB   22s                 23s   Completed   Completed   Completed
```

`describe` shows what each part holds:

```bash
kubectl describe kbb first
```

Trimmed:

```text
  Etcd:
    Datastore:       SQLite
    Node:            k3d-kbo-tutorial-server-0
    Phase:           Completed
  Manifests:
    Namespaces:         6
    Objects:            321
    Phase:              Completed
  Volumes:
    Completed:  1
    Items:
      Files:         2
      Method:        Live
      Name:          data
      Namespace:     demo
      Phase:         Completed
      Type:          Full
```

- **Etcd** is the datastore part, here the k3s SQLite database (on
  clusters with etcd, an etcd snapshot).
- **Manifests** are the objects of the cluster as cleaned YAML files.
- **Volumes** lists every claim that was copied: here `demo/data`. The
  claim `backups` is not in the list: a claim that a BackupStorage uses
  is never backed up.

## 6. Lose the application

Delete the namespace. With it go the Deployment, the claim and, because
k3d's storage class deletes released volumes, the file:

```bash
kubectl delete namespace demo
kubectl get pvc -A
```

```text
NAMESPACE    NAME      STATUS   VOLUME                                     CAPACITY   ACCESS MODES   STORAGECLASS   VOLUMEATTRIBUTESCLASS   AGE
kbo-system   backups   Bound    pvc-7b61500f-9feb-4b7a-b527-23b9bf63517e   2Gi        RWO            local-path     <unset>                 93s
```

Only the storage's claim is left.

## 7. Restore

Save this as `restore.yaml`:

```yaml
# restore.yaml
apiVersion: kbo.kubebench.io/v1alpha1
kind: Restore
metadata:
  name: demo
spec:
  backupRef:
    name: first
  includedNamespaces: [demo]
```

Create it and watch it (`kbr` is the short name of Restore; press
Ctrl+C once the phase is `Completed`):

```bash
kubectl apply -f restore.yaml
kubectl get kbr -w
```

```text
NAME   BACKUP   PHASE        STARTED   AGE
demo   first    InProgress   0s        0s
demo   first    InProgress   4s        4s
demo   first    InProgress   12s       12s
demo   first    Completed    16s       16s
```

`BACKUP` is the Backup it restores from; `PHASE` goes from `Pending`
over `InProgress` to `Completed`, `PartiallyFailed` or `Failed`. A
restore runs in three steps: first the namespace and the claim, then the
volume data into the new, empty claim, then everything else, so that
the Deployment starts on restored data.

Check that the file is back:

```bash
kubectl -n demo rollout status deploy/notes
kubectl -n demo exec deploy/notes -- cat /data/hello.txt
```

```text
kbo was here
```

What the restore did is in its status:

```bash
kubectl get kbr demo -o jsonpath='{.status.manifests}{"\n"}'
```

```text
{"created":3,"phase":"Completed","skipped":1,"stage":"post-volumes"}
```

It created the Namespace, the claim and the Deployment. The one object
it skipped is the ServiceAccount `default`, which Kubernetes creates in
every new namespace: a restore leaves objects that exist alone unless
the Restore says `existingResourcePolicy: Update`. Every restored object
carries the label `kbo.kubebench.io/restore`:

```bash
kubectl get deploy,pvc -n demo -l kbo.kubebench.io/restore=demo
```

```text
NAME                    READY   UP-TO-DATE   AVAILABLE   AGE
deployment.apps/notes   1/1     1            1           7s

NAME                         STATUS   VOLUME                                     CAPACITY   ACCESS MODES   STORAGECLASS   VOLUMEATTRIBUTESCLASS   AGE
persistentvolumeclaim/data   Bound    pvc-f590ad6c-3bab-4010-a8af-b74168fce9cd   100Mi      RWO            local-path     <unset>                 19s
```

The claim is new, with a new volume: kbo restored the files, not the
volume.

`kbo` is also the category of the four kinds, so one command lists
every kbo object:

```bash
kubectl get kbo
```

```text
NAME                            STORAGE   PHASE       SIZE      STARTED   EXPIRES   AGE
backup.kbo.kubebench.io/first   local     Completed   3.5 MiB   69s                 70s

NAME                                   TYPE   TARGET          PHASE   BACKUPS   AGE
backupstorage.kbo.kubebench.io/local   PVC    pvc://backups   Ready             105s

NAME                            BACKUP   PHASE       STARTED   AGE
restore.kbo.kubebench.io/demo   first    Completed   23s       23s
```

## 8. Get the command-line tool

The `kbo` binary reads a storage directly, without a cluster: it lists,
shows, verifies and downloads backups. Every release carries it for
Linux and macOS on amd64 and arm64. On Linux on amd64:

```bash
curl -fsSLO https://github.com/Shavell/kbo/releases/download/v0.6.0/kbo_0.6.0_linux_amd64.tar.gz
curl -fsSLO https://github.com/Shavell/kbo/releases/download/v0.6.0/SHA256SUMS
sha256sum --check --ignore-missing SHA256SUMS
tar -xzf kbo_0.6.0_linux_amd64.tar.gz kbo
./kbo version
```

```text
kbo_0.6.0_linux_amd64.tar.gz: OK
kbo 0.6.0 (commit 006e588, built 2026-12-09T19:35:44Z)
```

On macOS take `kbo_0.6.0_darwin_arm64.tar.gz` or
`kbo_0.6.0_darwin_amd64.tar.gz` and compare its `shasum -a 256` with
the line in `SHA256SUMS`. [Releasing](releasing.md#verifying-a-release)
shows how to check the signature of `SHA256SUMS` as well.

`kbo storage` reads an S3-compatible bucket (`--s3-endpoint`,
`--s3-bucket`) or a directory (`--dir`, for a mounted NFS export or
volume). The storage of this tutorial is a claim inside the cluster,
which your machine cannot reach. On k3d the claim is a directory inside
the node's container, so you can copy it out and read the copy; this is
a k3d trick, not something to do with a real cluster:

```bash
pv=$(kubectl -n kbo-system get pvc backups -o jsonpath='{.spec.volumeName}')
dir=$(kubectl get pv "$pv" -o jsonpath='{.spec.local.path}')
docker cp "k3d-kbo-tutorial-server-0:$dir" storage-copy
./kbo storage list --dir storage-copy
./kbo storage verify first --dir storage-copy
```

```text
NAME   PHASE      STARTED               SIZE     KUBERNETES    NOTE
first  Completed  2026-12-09T23:21:37Z  3.5 MiB  v1.35.5+k3s1
ok      etcd: 1 chunks, 2.1 MiB stored, 9.3 MiB of data
ok      manifests: 1 chunks, 1.4 MiB stored, 3.0 MiB of data
ok      volume/demo/data: 1 chunks, 224 B stored, 4.5 KiB of data
Backup first: all 3 parts verified
```

`verify` read every chunk and checked every checksum.

A backup is plain zstd, tar, YAML and JSON. `download` writes the
verified data of one part, here the volume as a tar archive:

```bash
./kbo storage download first volume/demo/data -o data.tar --dir storage-copy
tar -tvf data.tar
```

```text
wrote data.tar (4.5 KiB, verified)
drwxrwxrwx 0/0               0 2026-12-10 02:21 ./
-rw-r--r-- 0/0              13 2026-12-10 02:21 hello.txt
```

With an S3 or NFS storage the same commands read the real storage,
from any machine: see [kbo storage](configuration.md#kbo-storage).

## 9. Clean up

```bash
k3d cluster delete kbo-tutorial
cd .. && rm -rf kbo-tutorial
```

## Next steps

- [Concepts](concepts.md): the model behind what you just did, and
  the [FAQ](faq.md) for short answers.
- A real storage: [S3](deployment.md#s3-compatible-object-storage) or
  [NFS](deployment.md#nfs), and [encryption](guides/encryption.md).
- [Schedules and retention](guides/schedules-and-retention.md): nightly
  backups that clean up after themselves, with incremental copies.
- [Back up one application](guides/application-backup.md), a workload
  or a Helm release, and keep a
  [database consistent](guides/database-consistency.md) while it is
  copied.
- [Monitoring](guides/monitoring.md): metrics and alerts.
- [Disaster recovery](guides/disaster-recovery.md) and
  [moving to another cluster](guides/migrate-cluster.md).
- [Troubleshooting](troubleshooting.md) when a backup or restore does
  not complete.
- The [documentation home](README.md) lists every page.
