# kbo Helm chart

Installs kbo (Kubernetes Backup Operator), a Kubernetes backup suite: the operator Deployment, the
CustomResourceDefinitions of `kbo.kubebench.io` (BackupStorage, Backup,
BackupSchedule, Restore), the RBAC of the operator and of its agents, and a
metrics Service. The operator then runs a storage gateway for every
BackupStorage and the agents of every backup and restore as Jobs.

## Install

```bash
kubectl create namespace kbo-system
# The datastore agent runs with host network and a hostPath on a
# control-plane node; the namespace must admit it.
kubectl label namespace kbo-system pod-security.kubernetes.io/enforce=privileged

helm install kbo oci://ghcr.io/shavell/charts/kbo --version 0.6.2 --namespace kbo-system
kubectl -n kbo-system rollout status deploy/kbo
```

Then describe where backups go and take the first backup:
[docs/deployment.md](../../docs/deployment.md#first-backup).

## Upgrade and uninstall

`helm upgrade` updates the CRDs with the operator (they are templates of
the chart, not files in `crds/`). `helm uninstall` keeps the CRDs by
default (`crds.keep`), and with them every BackupStorage, Backup and
Restore object; the data in the storages is never touched by an uninstall.
Deleting the CRDs deletes those objects, and each Backup deletes its data
when its `deletionPolicy` is `Delete` and the operator still runs.

## Values

| Key | Default | Description |
|---|---|---|
| `image.repository` | `ghcr.io/shavell/kbo` | Image of the operator, its gateways and its agents |
| `image.tag` | the chart's `appVersion` | Image tag |
| `image.digest` | `""` | `sha256:…`; pins the image and wins over the tag |
| `image.pullPolicy` | `IfNotPresent` | Pull policy of every pod kbo runs |
| `imagePullSecrets` | `[]` | Pull secrets of every pod kbo runs; volume agents run in the namespace of their claim, where a secret of the same name must exist |
| `crds.create` | `true` | Render the CRDs; with `false`, apply `kbo-crds.yaml` of the release yourself |
| `crds.keep` | `true` | Keep the CRDs on `helm uninstall` |
| `replicaCount` | `1` | Operator replicas; one leads, the others wait |
| `config.logLevel` | `info` | `debug`, `info` or `error` |
| `config.logFormat` | `json` | `json` or `console` |
| `config.chunkSize` | `0` | Size in bytes of the chunks backups are stored in; `0` means 1 GiB |
| `gateway.resources` | requests 20m/64Mi, limit 1Gi | Resources of storage gateway pods; a BackupStorage can override them |
| `agents.resources` | requests 50m/64Mi, limit 1Gi | Resources of agent pods; a Backup or Restore can override them for each part (`spec.etcd`, `spec.manifests`, `spec.volumes`) |
| `agents.priorityClassName` | `""` | PriorityClass of agent pods whose Backup or Restore sets no `spec.priorityClassName`; empty for none |
| `extraEnv` | `[]` | More environment of the operator container |
| `serviceAccount.create` | `true` | Create the operator's ServiceAccount |
| `serviceAccount.name` | the release fullname | Its name |
| `serviceAccount.annotations` | `{}` | Its annotations |
| `rbac.create` | `true` | Create the roles of the operator and the agents |
| `rbac.hooks` | `true` | Let the operator run the hook commands that pods declare (`pods/exec`); without it every hook fails |
| `rbac.restore` | `true` | Bind the restore agent to `cluster-admin`; without it a restore of manifests fails until you grant what it needs |
| `metrics.enabled` | `true` | Serve Prometheus metrics on port 8080 with a Service |
| `metrics.service.port` | `8080` | Port of the metrics Service |
| `metrics.service.annotations` | `{}` | Annotations of the metrics Service |
| `serviceMonitor.enabled` | `false` | Create a ServiceMonitor (needs its CRD and `metrics.enabled`) |
| `serviceMonitor.labels` | `{}` | Labels the Prometheus instance selects ServiceMonitors by |
| `serviceMonitor.interval` | `""` | Scrape interval; empty keeps the Prometheus default |
| `prometheusRule.enabled` | `false` | Create a PrometheusRule with kbo's alerts (needs its CRD and `metrics.enabled`) |
| `prometheusRule.labels`, `severity` | `{}`, `warning` | Rule labels, alert severity |
| `prometheusRule.backupAgeFactor`, `backupAgeGraceSeconds`, `maxBackupAgeSeconds` | `1`, `7200`, `93600` | A schedule alerts when its newest completed backup is older than its interval times the factor plus the grace, and than `maxBackupAgeSeconds` |
| `mcp.enabled` | `false` | Run the MCP server for AI assistants (`kbo mcp` over HTTP at `/mcp`, behind a bearer token) |
| `mcp.allowWrite` | `false` | Add the tools that take backups, start restores, suspend schedules and delete backups |
| `mcp.storageContents` | `false` | Let `list_backup_contents` list the objects and files inside a backup, read through the gateways with read-only tokens (grants `get` on the Secret `kbo-read-access`, whose keys read every backup in full) |
| `mcp.existingSecret` | `""` | Secret with the key `token`; empty generates one, kept across upgrades |
| `mcp.service.port` | `8090` | Port of the MCP Service |
| `mcp.resources` | requests 10m/32Mi, limit 128Mi | Resources of the MCP server |
| `podAnnotations`, `podLabels` | `{}` | Extra metadata of the operator pod |
| `podSecurityContext`, `securityContext` | non-root 65532, read-only root, no capabilities | Security settings of the operator pod |
| `resources` | requests 50m/128Mi, limit 512Mi | Resources of the operator |
| `readinessProbe`, `livenessProbe` | enabled | Probe timing; `enabled: false` turns one off |
| `priorityClassName`, `nodeSelector`, `tolerations`, `affinity` | empty | Scheduling of the operator pod |

`values.schema.json` validates every value; unknown keys are refused.

## What the chart grants

| Account | Scope | Rights |
|---|---|---|
| operator | cluster | its own kinds; Jobs; read pods, claims, namespaces, nodes and events; create and delete PersistentVolumes (for NFS storages); `pods/exec` for hooks (with `rbac.hooks`) |
| operator | its namespace | Deployments, Services, Secrets, claims (the gateways), its lease |
| manifest agent | cluster | `get` and `list` on every resource, Secrets included |
| restore agent | cluster | `cluster-admin` (with `rbac.restore`) |
| MCP server | cluster | read kbo's kinds; with `mcp.allowWrite` also create and delete Backups and Restores and patch BackupSchedules |
| MCP server | its namespace | with `mcp.storageContents`, `get` on the Secret `kbo-read-access` (reader keys that sign read-only gateway tokens, and the gateways' certificates) |

Whoever may create a Backup can copy every Secret and volume of the cluster
to a storage they choose: grant the kbo kinds like `cluster-admin`
([docs/security.md](../../docs/security.md)).
