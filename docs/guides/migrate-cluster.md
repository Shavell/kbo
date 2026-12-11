# Migrate applications to another cluster

Use this guide to move namespaces or applications from a running
cluster to a new one: a new Kubernetes distribution or provider, a
cluster rebuilt from scratch, or a split of one cluster into several.
Both clusters use the same storage. The new cluster reads the backups
of the old one without writing to it, and Restores bring back the
objects and the volume data, in namespaces of the same or of another
name. You rehearse with a first backup, check the result, then stop the
applications in the old cluster, restore a final backup and switch
over. For a cluster that is already lost, see
[disaster recovery](disaster-recovery.md).

## Before you begin

- kbo runs in both clusters, in the new one at the same version or a
  newer one ([deployment.md](../deployment.md#install)).
- You know the old cluster's BackupStorage: destination, `prefix`,
  credentials Secret and whether it is encrypted:

  ```bash
  kubectl --context old get backupstorage -o wide
  kubectl --context old get backupstorage s3 -o jsonpath='{.spec}' | jq
  ```

- The new cluster can reach the storage with the same credentials.
- The new cluster has what the applications use outside their
  namespaces: StorageClasses, an ingress controller, operators and the
  CRDs that charts install from their `crds/` directory.
- The commands use the kubeconfig contexts `old` and `new`.

## Steps

### 1. Back up the namespaces in the old cluster

```yaml
apiVersion: kbo.kubebench.io/v1alpha1
kind: Backup
metadata:
  name: move-1
spec:
  storageRef:
    name: s3
  etcd:
    enabled: false
  manifests:
    includedNamespaces: [orders, shop]
  volumes:
    includedNamespaces: [orders, shop]
```

```bash
kubectl --context old apply -f move-1.yaml
kubectl --context old wait backup/move-1 --for=condition=Complete --timeout=1h
```

This first backup is a rehearsal; the applications keep running. Give
their databases hooks ([consistent database
backups](database-consistency.md)). The datastore snapshot (`etcd`)
does not help here: it holds the whole old cluster and is restored by
hand on control-plane nodes.

With `manifests.includeClusterResources` (default `true`) the backup
also holds every cluster-scoped object of the old cluster (of the
Namespace objects, only those of the selected namespaces); step 6
picks what the applications need. To move single applications rather
than namespaces, name them in `spec.applications`
([application backup](application-backup.md)): the backup then holds
only their closures, cluster-scoped objects included.

### 2. Copy the credentials and the encryption key

The new cluster needs the storage credentials and, for an encrypted
storage, the age identities that decrypt its backups: the Secret that
the old storage's `spec.encryption.secretRef` names. Copy both Secrets,
leaving out the metadata that belongs to the old cluster:

```bash
for secret in s3-credentials kbo-age; do
  kubectl --context old -n kbo-system get secret "$secret" -o json \
    | jq '{apiVersion, kind, type, data, metadata: {name: .metadata.name, namespace: .metadata.namespace}}' \
    | kubectl --context new apply -f -
done
```

Or create the key Secret from the copy kept outside the cluster
([encryption](encryption.md)):

```bash
kubectl --context new -n kbo-system create secret generic kbo-age \
  --from-file=identity=kbo-age.txt
```

Without the key Secret the storage of step 3 stays `Unavailable` with
`Secret kbo-system/kbo-age with the encryption keys does not exist`.
With a wrong key, or a BackupStorage without `encryption`, every backup
fails to import with a `Warning` Event `ImportFailed` on the
BackupStorage ([troubleshooting](../troubleshooting.md#encrypted-backups-cannot-be-read)).

### 3. Connect the new cluster to the storage, read-only

Create a BackupStorage with the same destination and the same `prefix`
as in the old cluster. Its name may differ:

```yaml
apiVersion: kbo.kubebench.io/v1alpha1
kind: BackupStorage
metadata:
  name: old-cluster
spec:
  prefix: clusters/old
  readOnly: true
  syncPeriod: 1m
  s3:
    endpoint: https://s3.example.com
    bucket: backups
    addressingStyle: Path
    credentialsSecretRef:
      name: s3-credentials
  encryption:
    secretRef:
      name: kbo-age
```

```bash
kubectl --context new apply -f old-cluster.yaml
kubectl --context new get backupstorage old-cluster -o wide
kubectl --context new get backups -l kbo.kubebench.io/imported=true
```

```text
NAME     STORAGE       PHASE       SIZE       STARTED   EXPIRES   AGE
move-1   old-cluster   Completed   20.8 MiB   64s                 3s
```

- The storage is scanned as soon as it is `Ready`, then every
  `syncPeriod` (default `10m`; `0s` turns the scan off). A short period
  brings the final backup over quickly; each import is an Event
  `Imported` on the BackupStorage.
- An imported Backup keeps its name and its labels except
  `kbo.kubebench.io/schedule`, gets `kbo.kubebench.io/imported=true`,
  `deletionPolicy: Retain` and no `ttl`, and belongs to no schedule:
  deleting it in the new cluster never deletes the data. When the old
  cluster deletes a backup (its retention, a `ttl`), the next scan
  deletes the imported object (Event `ImportRemoved`).
- With `readOnly: true` the new cluster never writes to or deletes from
  the old cluster's prefix: a Backup that names this storage fails with
  `BackupStorage old-cluster is read-only`, and each stage of a Restore
  counts a warning because its report cannot be written (its message
  says `the report could not be written: the storage is read-only`).

### 4. Prepare StorageClasses and claims

A restored claim keeps the `storageClassName` it had in the old
cluster, also when it was created without one: the API server wrote the
name of the default class into it. Compare:

```bash
kubectl --context old get pvc -n orders \
  -o custom-columns=CLAIM:.metadata.name,CLASS:.spec.storageClassName,SIZE:.spec.resources.requests.storage
kubectl --context new get storageclass
```

When the new cluster lacks a class of the old one, either create a
StorageClass of that name in the new cluster, or create the claims
yourself before the restore, with the same name, a class of the new
cluster and enough room. The restore leaves an existing claim as it is
(`existingResourcePolicy: Skip`, step 5) and fills it, as long as it is
empty and no pod uses it:

```yaml
apiVersion: v1
kind: Namespace
metadata:
  name: orders-prod
---
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: data-postgres-0
  namespace: orders-prod
spec:
  storageClassName: fast
  accessModes: [ReadWriteOnce]
  resources:
    requests:
      storage: 1Gi
```

```bash
kubectl --context new apply -f orders-prod-claims.yaml
```

A claim whose class does not exist stays `Pending`. Its volume waits
until the Restore's `timeout` (default `6h`) and then fails; the
objects after the volumes, the workloads among them, are not restored.
While it waits, the volume's message says why:

```text
the agent's pod waits: cannot be scheduled: 0/1 nodes are available: pod has unbound immediate PersistentVolumeClaims. not found
```

PersistentVolumes:

- A **dynamically provisioned** volume (annotated
  `pv.kubernetes.io/provisioned-by`) is never restored. The restored
  claim loses its `volumeName` and gets a new volume from its class;
  the restore then copies the data into it.
- A **statically provisioned** volume bound to a restored claim (an
  NFS export, a disk created by hand) is restored, bound to the
  restored claim. The new cluster then uses the same storage location
  as the old one; see [Limits and pitfalls](#limits-and-pitfalls).

### 5. Restore with a namespace mapping

```yaml
apiVersion: kbo.kubebench.io/v1alpha1
kind: Restore
metadata:
  name: move-1
spec:
  backupRef:
    name: move-1
  includedNamespaces: [orders, shop]
  namespaceMapping:
    orders: orders-prod
```

```bash
kubectl --context new apply -f restore-move-1.yaml
kubectl --context new wait restore/move-1 --for=condition=Complete --timeout=1h
kubectl --context new get restore move-1 -o wide
```

```text
NAME     BACKUP   PHASE       STARTED   AGE   MANIFESTS   VOLUMES     MESSAGE
move-1   move-1   Completed   21s       21s   Completed   Completed
```

The namespace `orders` becomes `orders-prod`; `shop` keeps its name. A
restore runs in three stages:

1. `pre-volumes`: Namespaces, CustomResourceDefinitions (each waited
   for until it is established), StorageClasses, PersistentVolumes and
   PersistentVolumeClaims;
2. the data of each claim, by a Job in the claim's namespace;
3. `post-volumes`: ServiceAccounts, Secrets, ConfigMaps, LimitRanges
   and ResourceQuotas, PriorityClasses, RBAC, Services, everything else,
   then workloads, and admission webhook configurations and APIServices
   last. The workloads start on restored data.

`existingResourcePolicy` decides about objects that already exist,
such as the namespace and the claim created in step 4:

- `Skip` (default) leaves them as they are and counts them as
  `skipped`.
- `Update` applies the backed-up object over them (server-side apply,
  field manager `kbo`, forced). It cannot change what the API server
  keeps fixed: over the claim of step 4 it fails with `spec is immutable
  after creation except resources.requests and volumeAttributesClassName
  for bound claims`, and the Restore ends `PartiallyFailed`.

The mapping rewrites the objects' namespace, the namespace of
RoleBinding and ClusterRoleBinding subjects, the `claimRef` of
PersistentVolumes and the annotation `meta.helm.sh/release-namespace`.
Each volume says where it came from:

```bash
kubectl --context new get restore move-1 -o json \
  | jq -c '.status.volumes.items[] | {namespace, name, sourceNamespace, phase}'
```

```json
{"namespace":"orders-prod","name":"data-postgres-0","sourceNamespace":"orders","phase":"Completed"}
{"namespace":"shop","name":"shop-data","sourceNamespace":null,"phase":"Completed"}
```

### 6. Restore the cluster-scoped objects the applications need

With `clusterResources: Auto` (default) a Restore brings only
Namespaces, the CustomResourceDefinitions of restored custom resources
and statically provisioned PersistentVolumes bound to restored claims.
ClusterRoles, ClusterRoleBindings, PriorityClasses, StorageClasses and
webhook configurations stay behind.

`All` restores every cluster-scoped object of the backup that passes
the resource filter and the label selector, except kbo's own
BackupStorages, BackupSchedules and CustomResourceDefinitions, which
come back only when `includedResources` names their type or
`includedObjects` names them. A backup of namespaces
holds all of the old cluster's cluster-scoped objects, so narrow it
with a second Restore:

```yaml
apiVersion: kbo.kubebench.io/v1alpha1
kind: Restore
metadata:
  name: move-1-cluster
spec:
  backupRef:
    name: move-1
  includedNamespaces: [orders]
  namespaceMapping:
    orders: orders-prod
  manifests:
    clusterResources: All
    includedResources:
      - clusterroles.rbac.authorization.k8s.io
      - clusterrolebindings.rbac.authorization.k8s.io
    labelSelector:
      matchLabels:
        app.kubernetes.io/part-of: orders
  volumes:
    enabled: false
```

```bash
kubectl --context new apply -f restore-move-1-cluster.yaml
kubectl --context new wait restore/move-1-cluster --for=condition=Complete --timeout=10m
kubectl --context new get clusterrolebinding orders-node-reader -o jsonpath='{.subjects}'
```

```json
[{"kind":"ServiceAccount","name":"default","namespace":"orders-prod"}]
```

- Repeat the mapping, so that the subjects of the ClusterRoleBindings
  name the new namespace.
- Keep `includedNamespaces`: the Namespace objects of the selected
  namespaces are restored whatever the resource filter says.
- For an application backup (`spec.applications`), `All` needs no
  filters: the closure holds only the cluster-scoped objects the
  application uses.

### 7. Helm releases

A release restored into the namespace it was installed in works as
before: `helm list`, `helm upgrade` and `helm rollback` see its
history, because its storage Secrets (`sh.helm.release.v1.*`) come
with it.

```bash
helm --kube-context new list -n shop
helm --kube-context new upgrade shop ./shop-chart -n shop --reuse-values
```

A mapping that would move the storage of a release is refused before
any object is restored, since Helm keeps the namespace inside every
revision. The Restore is `Failed`, and so are its volumes, whose claims
were never created:

```text
manifests: the namespace mapping would move the storage of Helm releases
(shop/sh.helm.release.v1.shop.v1 to shop-new, shop/sh.helm.release.v1.shop.v2
to shop-new): Helm keeps a release's namespace inside it, so the release
would not work in the new namespace; restore these namespaces without a
mapping; volumes: 1 of 1 failed
```

Keep the namespace name of a release in the new cluster, or back up
its workloads instead of the release and install the chart again in the
new namespace ([application backup](application-backup.md#7-restore-into-another-namespace)).
Install the CRDs from a chart's `crds/` directory first if the backup
does not hold them:

```bash
helm show crds ./shop-chart | kubectl --context new apply -f -
```

### 8. Cut over

When the rehearsal passed [Verify](#verify):

1. Stop the writers in the old cluster, for example:

   ```bash
   kubectl --context old -n orders scale statefulset/postgres --replicas=0
   kubectl --context old -n shop scale deployment --all --replicas=0
   ```

2. Take the final backup: step 1 with a new name, `move-2`. With the
   writers stopped, no pod uses the claims and the copy needs no hook.
3. In the new cluster, delete what the rehearsal restored, so that the
   final restore does not skip existing objects and non-empty claims,
   and create the claims of step 4 again:

   ```bash
   kubectl --context new delete namespace orders-prod shop
   kubectl --context new get backups -l kbo.kubebench.io/imported=true -w   # until move-2 is there
   ```

4. Restore `move-2` as in steps 5 and 6.
5. Scale the workloads up: a workload scaled to 0 before the backup is
   restored with `replicas: 0`.

   ```bash
   kubectl --context new -n orders-prod scale statefulset/postgres --replicas=1
   kubectl --context new -n shop scale deployment --all --replicas=1
   ```

6. Point clients, DNS names and load balancers at the new cluster.
7. Back up the new cluster to its own place: a writable BackupStorage
   with a prefix of its own (`clusters/new`), and its schedules
   ([schedules and retention](schedules-and-retention.md)).

### 9. Clean up

When the old cluster is retired, remove kbo's objects there in this
order while the operator still runs. Deleting a BackupStorage deletes
the Backup objects that use it without touching their data; deleting a
Backup alone deletes its data unless its `deletionPolicy` is `Retain`.
When the old cluster keeps other applications, keep kbo there and
delete only the moved namespaces.

```bash
kubectl --context old delete backupschedules --all
kubectl --context old delete restores --all
kubectl --context old delete backupstorages --all       # Backup objects go, data stays
helm --kube-context old uninstall kbo -n kbo-system
kubectl --context old delete namespace orders shop
```

In the new cluster, once the old backups are no longer needed for
restores, remove the read-only storage; its imported Backups go with
it, the data stays in the storage until you delete it there:

```bash
kubectl --context new delete backupstorage old-cluster
```

## Verify

In the new cluster:

```bash
kubectl --context new get restores -o wide                      # Completed
kubectl --context new get all,pvc -n orders-prod -l kbo.kubebench.io/restore=move-1
kubectl --context new get pvc -n orders-prod                    # Bound, class of the new cluster
kubectl --context new -n orders-prod rollout status statefulset/postgres
helm --kube-context new list -n shop                            # deployed, the revision of the backup
```

Then check the data from inside the applications (a row count, a file
you know) against the old cluster, and test the applications through
their new addresses.

A `Completed` Restore on a read-only storage shows `warnings` (one per
stage, the reports it could not write). A `PartiallyFailed` one lists
the first failed object in its message; `kubectl --context new describe
restore move-1` shows each part.

## Limits and pitfalls

- **Name collisions**: a backup is not imported while a Backup of the
  same name exists in the new cluster, from any storage. Backups whose
  expiry has passed are not imported either.
- **The old cluster keeps deleting**: while kbo runs there, the
  retention of its schedules and the `ttl` of its Backups delete
  backups with their data, also ones the new cluster imported. Their
  imported Backup objects stay in the new cluster, and a Restore of one
  whose data is gone fails. Restore from Backups without a `ttl` and of
  no schedule, such as `move-1` and `move-2` above.
- **Statically provisioned volumes** point at the old storage location.
  The new cluster then mounts the same export or disk as the old one,
  and the data restore skips a volume that is not empty. To move such
  data, create the claims yourself (step 4) and add
  `persistentvolumes` to the Restore's `manifests.excludedResources`.
- **`clusterResources: All` without filters** on a backup of namespaces
  recreates every cluster-scoped object of the old cluster that the new
  one lacks, including admission webhooks and APIServices that point at
  services the new cluster does not run.
- **Not rewritten by a mapping**: labels, service names such as
  `postgres.orders.svc` in configuration, namespace selectors of
  NetworkPolicies, Ingress hosts.
- **Helm releases** keep their namespace (step 7).
- **Node-bound settings**: node selectors, affinities and tolerations
  that name nodes or labels of the old cluster keep pods `Pending`.
- **Rehearsal leftovers**: objects that exist are skipped and claims
  that hold files are not filled. Restore the final backup into
  namespaces without them.
- **Read-only storage**: the new cluster cannot back up there. Its own
  backups need a writable BackupStorage with another prefix.

## Related

- [Back up and restore one application](application-backup.md): move
  single applications.
- [Consistent database backups](database-consistency.md): databases
  that arrive consistent.
- [Encrypt a storage](encryption.md): the keys the new cluster needs.
- [Disaster recovery](disaster-recovery.md): when the old cluster is
  already gone.
- [Schedules and retention](schedules-and-retention.md): backups of the
  new cluster.
- [Troubleshooting](../troubleshooting.md#import-into-another-cluster):
  backups that are not imported, restores that fail.
- Reference: [Restore](../configuration.md#restore) and
  [BackupStorage](../configuration.md#backupstorage) in
  configuration.md; [into another cluster](../deployment.md#into-another-cluster)
  and [uninstall](../deployment.md#uninstall) in deployment.md.
