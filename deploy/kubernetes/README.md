# kbo with plain manifests

`kbo.yaml` installs kbo without Helm. It is rendered from the Helm chart
by `scripts/render-manifests.sh` (`make manifests`) with
[`values.yaml`](values.yaml) (the chart's defaults) and contains:

| Object | Notes |
|---|---|
| Namespace `kbo-system` | Pod Security `enforce: privileged` (for the datastore agent), `warn` and `audit: restricted` |
| CustomResourceDefinitions | BackupStorage, Backup, BackupSchedule, Restore of `kbo.kubebench.io` |
| ServiceAccount `kbo` | the manager |
| ServiceAccount `kbo-agent-manifests` | the manifests agent; ClusterRole `kbo-agent-manifests` with `get` and `list` on every resource |
| ServiceAccount `kbo-agent-restore` | the manifests-restore agent; ClusterRoleBinding to `cluster-admin` |
| ClusterRole and ClusterRoleBinding `kbo` | the manager: its kinds, Jobs, PersistentVolumes for NFS, read of pods, claims, namespaces, nodes and events |
| Role and RoleBinding `kbo` | the manager in `kbo-system`: Deployments, Services, Secrets, claims, its lease |
| Service `kbo-metrics` | ClusterIP, port 8080 |
| Deployment `kbo` | one replica, non-root, read-only root file system, image `ghcr.io/shavell/kbo` |

[configuration.md](../../docs/configuration.md#helm-chart-values) and
[security.md](../../docs/security.md#what-each-pod-may-do) explain these
rights.

## Install

```bash
kubectl apply -f https://github.com/Shavell/kbo/releases/download/v0.4.0/kbo.yaml
# or from a checkout:
kubectl apply -f deploy/kubernetes/kbo.yaml
kubectl -n kbo-system rollout status deploy/kbo
```

Then describe where backups go and take the first backup:
[docs/deployment.md](../../docs/deployment.md#storage).

## Change the image or a setting

The manager starts the gateways and agents with the image in its
`--image` argument, so change both the container image and that
argument:

```bash
# private registry (air-gapped):
sed 's#ghcr.io/shavell/kbo#registry.example.internal/kbo#g' kbo.yaml | kubectl apply -f -
```

Other settings are arguments of the `manager` container
([manager flags](../../docs/configuration.md#manager-flags)):
`kubectl -n kbo-system edit deploy/kbo`. For anything beyond that, use
the Helm chart.

## Upgrade

Apply the `kbo.yaml` of the new release; it updates the CRDs, the RBAC
and the Deployment. Read the [CHANGELOG](../../CHANGELOG.md) first.

## Uninstall

`kubectl delete -f kbo.yaml` deletes everything, **CRDs included, and
with them every kbo object**. The data in the storages stays. Remove the
schedules, restores and storages first, while the operator still runs, so
that no object is left waiting for its finalizer:

```bash
kubectl delete backupschedules,restores --all
kubectl delete backupstorages --all      # Backup objects go, data stays
kubectl delete -f kbo.yaml
```

## Another namespace

The objects can be rendered for any namespace from a checkout:

```bash
scripts/render-manifests.sh --namespace backup --output kbo-backup.yaml
kubectl apply -f kbo-backup.yaml
```

## Regenerate

`kbo.yaml` is generated; change the chart or `values.yaml`, then run
`make manifests` and commit the result. `make chart-lint` and CI fail when
the committed file is stale (`scripts/render-manifests.sh --check`).
