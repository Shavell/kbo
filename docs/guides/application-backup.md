# Back up and restore one application

Use an application backup when you care about one workload or one Helm
release rather than the whole cluster: before an upgrade of a chart, to
keep a separate history for a database StatefulSet, or to hand one
application to another namespace or cluster. You name the application
in `spec.applications`, and kbo stores the application's *closure*: the
workload or release with everything it needs to run, including the data
of its PersistentVolumeClaims. A restore of such a backup works like any
other restore.

## Before you begin

- kbo is installed and a BackupStorage is `Ready`
  ([getting started](../getting-started.md)). The examples use a storage
  named `s3`.
- You may create Backups and Restores. Both are cluster-scoped.
- You know what to back up:
  - a workload: its kind (`Deployment`, `StatefulSet`, `DaemonSet`,
    `CronJob` or `Job`), namespace and name;
  - a Helm release: the namespace it was installed in and its name, as
    `helm list -A` shows them. The release must have been installed or
    upgraded with Helm 3.2 or newer (see
    [Limits and pitfalls](#limits-and-pitfalls)).

```bash
helm list -A
kubectl get deployments,statefulsets -n shop
```

### What the closure holds

| Included | Not included |
|---|---|
| The workload, or every object annotated with the release's `meta.helm.sh/release-name` and `meta.helm.sh/release-namespace`, in any namespace | Pods, ReplicaSets, ControllerRevisions, Endpoints, EndpointSlices, Events, Leases |
| For a release: its storage Secrets (`sh.helm.release.v1.*`, every revision) | CustomResourceDefinitions from a chart's `crds/` directory |
| ConfigMaps and Secrets the pod template names (volumes, projected volumes, `envFrom`, `env`, `imagePullSecrets`) | RoleBindings and ClusterRoleBindings that bind a group or a user rather than the ServiceAccount |
| The ServiceAccount, the RoleBindings that bind it and their Roles | The roles and bindings the API server makes itself (`cluster-admin`, `edit`, `view`, `system:*`) |
| Claims the pods mount; for a StatefulSet the claims of every replica | Claims of generic ephemeral volumes (`ephemeral.volumeClaimTemplate`) |
| Services that select the pods, Ingresses and HTTPRoutes routing to them, HorizontalPodAutoscalers, PodDisruptionBudgets, NetworkPolicies | Objects of the namespace that are not related to the application |
| With `manifests.includeClusterResources` (default `true`): ClusterRoles and ClusterRoleBindings of the ServiceAccount, the PersistentVolumes of the claims, PriorityClass, RuntimeClass, and the Namespace objects | |

The full rules are in
[configuration.md](../configuration.md#applications) and
[backup-contents.md](../backup-contents.md#applications).

## Steps

### 1. Back up a Helm release

```yaml
apiVersion: kbo.kubebench.io/v1alpha1
kind: Backup
metadata:
  name: shop-release-1
spec:
  storageRef:
    name: s3
  etcd:
    enabled: false
  applications:
    - helmRelease:
        namespace: shop
        name: shop
```

`etcd.enabled: false` turns the datastore part off. It is on by
default, and a datastore snapshot always holds the whole cluster, so an
application backup should switch it off.

```bash
kubectl apply -f shop-release-1.yaml
kubectl wait backup/shop-release-1 --for=condition=Complete --timeout=1h
```

A Backup's spec cannot be changed and its name cannot be used twice in
one storage: give every one-off backup a new name, for example with a
date.

### 2. Back up a workload

A workload is named by kind, namespace and name. One Backup takes up to
16 applications, workloads and releases mixed:

```yaml
apiVersion: kbo.kubebench.io/v1alpha1
kind: Backup
metadata:
  name: db-1
spec:
  storageRef:
    name: s3
  etcd:
    enabled: false
  applications:
    - kind: StatefulSet
      namespace: db
      name: db
```

A StatefulSet brings the claims of all its replicas
(`<template>-<statefulset>-<ordinal>`), whatever its current number of
replicas.

### 3. Check what was stored

```bash
kubectl get backup shop-release-1 -o jsonpath='{.status.applications}' | jq
```

```json
[
  {
    "application": "HelmRelease shop/shop",
    "claims": 1,
    "objects": "ConfigMap=1, Deployment=1, Namespace=1, PersistentVolume=1, PersistentVolumeClaim=1, Secret=2, Service=1, ServiceAccount=1"
  }
]
```

`objects` counts the stored objects per kind (here the release's Secret
and its storage Secret), `claims` the claims whose data is copied. A
dynamically provisioned PersistentVolume is stored for reference only:
a restore never creates it, the restored claim gets a new volume. The
claims are listed with their outcome:

```bash
kubectl get backup shop-release-1 -o json \
  | jq -c '.status.volumes.items[] | {namespace, name, phase, method}'
```

### 4. Narrow the backup with filters (optional)

The filters of `spec.manifests` and `spec.volumes` apply on top of the
closure: an object is stored only when it is in the closure **and** its
part's filters select it. The closure itself is computed without the
filters, so excluding `deployments.apps` still stores the Deployment's
ConfigMaps, only not the Deployment. Applications only ever narrow a
selection.

Objects only, without volume data and without cluster-scoped objects:

```yaml
apiVersion: kbo.kubebench.io/v1alpha1
kind: Backup
metadata:
  name: shop-objects-1
spec:
  storageRef:
    name: s3
  etcd:
    enabled: false
  applications:
    - helmRelease:
        namespace: shop
        name: shop
  manifests:
    includeClusterResources: false
  volumes:
    enabled: false
```

To leave one claim of an application out of every backup, for example a
cache, annotate it; its manifest is still stored:

```bash
kubectl -n shop annotate pvc shop-cache kbo.kubebench.io/exclude=true
```

Do not exclude `secrets` from a release backup: the release's storage
Secrets would go too, and Helm would not know the restored release.

### 5. Schedule backups of the application (optional)

A BackupSchedule takes applications in its template like any other
field:

```yaml
apiVersion: kbo.kubebench.io/v1alpha1
kind: BackupSchedule
metadata:
  name: shop
spec:
  schedule: "0 */6 * * *"
  retention:
    keepLast: 8
  template:
    spec:
      storageRef:
        name: s3
      etcd:
        enabled: false
      applications:
        - helmRelease:
            namespace: shop
            name: shop
      volumes:
        incremental:
          mode: Auto
```

Its Backups are named `shop-<yyyymmddhhmmss>` and labelled
`kbo.kubebench.io/schedule=shop`. With `incremental.mode: Auto` the
volume copies after the first store only what changed. Retention and
incremental chains are explained in
[schedules and retention](schedules-and-retention.md).

```bash
kubectl get backups -l kbo.kubebench.io/schedule=shop
```

### 6. Restore into the same namespace

**The application is gone** (`helm uninstall`, a deleted namespace or
Deployment): restore the whole backup.

```yaml
apiVersion: kbo.kubebench.io/v1alpha1
kind: Restore
metadata:
  name: shop-release-1
spec:
  backupRef:
    name: shop-release-1
```

```bash
kubectl apply -f restore.yaml
kubectl wait restore/shop-release-1 --for=condition=Complete --timeout=1h
```

The restore creates the namespace and the claims first, fills the
claims, and then creates the rest, workloads last. Objects that still
exist are left as they are (`existingResourcePolicy: Skip`). Objects of
the namespace that are not part of the application are not touched.

**The application runs, but its data is bad**: restore only the data.
A claim in use by a pod is not written (its volume fails with `the claim
is in use by pod <pod>: stop the workload before restoring into its
volume`), so stop the workload first:

```bash
kubectl -n shop scale deployment/shop-web --replicas=0
kubectl -n shop wait --for=delete pod -l app=shop-web --timeout=5m
```

```yaml
apiVersion: kbo.kubebench.io/v1alpha1
kind: Restore
metadata:
  name: shop-data-1
spec:
  backupRef:
    name: shop-release-1
  includedNamespaces: [shop]
  manifests:
    enabled: false
  volumes:
    overwrite: true
```

```bash
kubectl apply -f restore-data.yaml
kubectl wait restore/shop-data-1 --for=condition=Complete --timeout=1h
kubectl -n shop scale deployment/shop-web --replicas=1
```

With `overwrite: true` the files of the backup replace files with the
same path; files that are not in the backup stay. For a clean volume,
delete the claim instead and restore with the manifests enabled, which
creates it again.

### 7. Restore into another namespace

**A workload** moves with `namespaceMapping`:

```yaml
apiVersion: kbo.kubebench.io/v1alpha1
kind: Restore
metadata:
  name: db-copy
spec:
  backupRef:
    name: db-1
  namespaceMapping:
    db: db-copy
```

The objects' namespace, the namespace of RoleBinding and
ClusterRoleBinding subjects, the `claimRef` of a PersistentVolume and the
annotation `meta.helm.sh/release-namespace` are rewritten. Each claim is
restored under its own name in the new namespace (`status.volumes.items`
shows `sourceNamespace`).

**A Helm release** cannot move. Helm keeps the namespace inside every
revision of its storage Secrets, so the restore refuses a mapping that
would move them, before it applies any object:

```text
manifests: the namespace mapping would move the storage of Helm releases
(shop/sh.helm.release.v1.shop.v1 to shop-copy): Helm keeps a release's
namespace inside it, so the release would not work in the new namespace;
restore these namespaces without a mapping
```

Restore a release into the namespace it was installed in, if need be in
another cluster ([migrate a cluster](migrate-cluster.md)). For a copy
of a release in another namespace, back up its workload instead of the
release and let Helm adopt the restored objects:

```yaml
apiVersion: kbo.kubebench.io/v1alpha1
kind: Backup
metadata:
  name: shop-web-1
spec:
  storageRef:
    name: s3
  etcd:
    enabled: false
  applications:
    - kind: Deployment
      namespace: shop
      name: shop-web
---
apiVersion: kbo.kubebench.io/v1alpha1
kind: Restore
metadata:
  name: shop-web-copy
spec:
  backupRef:
    name: shop-web-1
  namespaceMapping:
    shop: shop-copy
```

Apply the Backup, wait until it is `Completed`, then apply the Restore.
The restored objects carry `meta.helm.sh/release-namespace: shop-copy`,
so a new release of the same name in that namespace takes them over,
with the restored data:

```bash
helm install shop ./shop-chart -n shop-copy
```

## Verify

```bash
kubectl get restore shop-release-1 -o wide          # Completed, both parts Completed
kubectl get all,configmaps,secrets,pvc -n shop -l kbo.kubebench.io/restore=shop-release-1
kubectl -n shop rollout status deployment/shop-web
```

For a Helm release, check that Helm knows it again and can change it:

```bash
helm list -n shop                 # the release, STATUS deployed, the revision of the backup
helm history shop -n shop
helm upgrade shop ./shop-chart -n shop --reuse-values
```

Check the data from inside the application, for example a row count or
a file you know.

## Limits and pitfalls

- **CRDs from a chart's `crds/` directory** carry no Helm annotations
  and are not part of a release's closure. A restore into a cluster
  without them fails for the release's custom resources. Install them
  first (`helm show crds <chart> | kubectl apply -f -`), or back them up
  with a separate Backup whose `manifests.includedResources` lists
  `customresourcedefinitions.apiextensions.k8s.io`.
- **Group-bound RBAC**: only bindings whose subject is the workload's
  ServiceAccount belong to the closure. Bindings to a group (such as
  `system:serviceaccounts:shop`) or a user are not stored.
- **Ephemeral volumes**: claims of generic ephemeral volumes belong to
  their pods and are not part of the closure; they come back empty with
  new pods.
- **Helm older than 3.2** did not annotate the objects it installed. The
  closure of such a release holds its storage Secrets only. A
  `helm upgrade` with a current Helm adds the annotations; until then,
  name the release's workloads as applications instead.
- **Namespace objects** are stored only with
  `manifests.includeClusterResources: true` (the default). Without them
  a restore creates the namespace bare: no labels or annotations, such
  as the Pod Security level.
- **Namespace filters do not remove cluster-scoped objects** of the
  closure. A backup whose filters select none of the application's
  namespaces can still complete, holding only a PersistentVolume; the
  volumes part then says `the closures of the applications hold no
  PersistentVolumeClaim the filters select`.
- **A missing application** fails the backup instead of storing it
  empty. A missing workload fails both parts
  (`Deployment shop/web does not exist`) and the Backup is `Failed`. A
  missing Helm release fails the manifests part
  (`HelmRelease shop/web does not exist: no release Secret and no object of the release found`),
  while the volumes part completes without a claim, so the Backup is
  `PartiallyFailed`.
- **What a mapping does not rewrite**: labels (for example `name: shop`
  that `helm install --create-namespace` puts on the namespace), service
  names such as `web.shop.svc` in configuration, namespace selectors of
  NetworkPolicies, and Ingress hosts. A copy in the same cluster with an
  Ingress has the same host as the original.
- **A refused mapping stops the objects only.** When the target
  namespace already holds an empty, unused claim with the name of one of
  the release's claims, the volumes part still fills it and the Restore
  ends `PartiallyFailed`.
- **Newer revisions stay.** A restore does not delete what was created
  after the backup: Helm revisions, objects and files added since then
  stay. Restore after `helm uninstall` or into an empty namespace to get
  exactly the backed-up state.
- Objects shared by several applications, such as the `default`
  ServiceAccount, are skipped when they exist.

## Related

- [Consistent database backups](database-consistency.md): hooks and
  snapshots for the application's data.
- [Schedules and retention](schedules-and-retention.md): back the
  application up on a timetable.
- [Migrate applications to another cluster](migrate-cluster.md): restore
  it in another cluster.
- [Troubleshooting](../troubleshooting.md#an-application-cannot-be-found):
  applications that cannot be found, restores that fail.
- Reference: [Applications](../configuration.md#applications) and
  [Restore](../configuration.md#restore) in configuration.md;
  [what a backup contains](../backup-contents.md#applications).
