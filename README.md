# kbo: Kubernetes Backup Operator

[![Release](https://img.shields.io/github/v/release/Shavell/kbo?sort=semver)](https://github.com/Shavell/kbo/releases/latest)
[![License: GPL-3.0](https://img.shields.io/github/license/Shavell/kbo)](LICENSE)
[![Go](https://img.shields.io/github/go-mod/go-version/Shavell/kbo)](go.mod)
[![Container image](https://img.shields.io/badge/image-ghcr.io%2Fshavell%2Fkbo-blue?logo=docker&logoColor=white)](https://github.com/Shavell/kbo/pkgs/container/kbo)
[![Helm chart](https://img.shields.io/badge/helm-oci%3A%2F%2Fghcr.io%2Fshavell%2Fcharts-0F1689?logo=helm&logoColor=white)](https://github.com/Shavell/kbo/pkgs/container/charts%2Fkbo)
<br>
[![CI](https://github.com/Shavell/kbo/actions/workflows/ci.yml/badge.svg?branch=main)](https://github.com/Shavell/kbo/actions/workflows/ci.yml)
[![CodeQL](https://github.com/Shavell/kbo/actions/workflows/codeql.yml/badge.svg?branch=main)](https://github.com/Shavell/kbo/actions/workflows/codeql.yml)
[![OpenSSF Scorecard](https://api.scorecard.dev/projects/github.com/Shavell/kbo/badge)](https://scorecard.dev/viewer/?uri=github.com/Shavell/kbo)

kbo (Kubernetes Backup Operator) is a Kubernetes backup suite. It backs
up the cluster datastore (an etcd snapshot, or the SQLite database of a single-server k3s
cluster), every object of the cluster as cleaned YAML manifests, and the
files of PersistentVolumeClaims, to S3-compatible object storage, Azure
Blob Storage, Google Cloud Storage, an SFTP server, an NFS export or a
volume. It runs **inside the cluster it protects**, is driven
by four custom resources, and stores backups in an open format of zstd,
tar, YAML and JSON that standard tools can read without kbo.

## Highlights

- **Datastore snapshots** — etcd of k3s, RKE2 and kubeadm control planes
  or an external etcd, streamed and checked against the snapshot's own
  SHA-256; the SQLite database of a k3s server copied with `VACUUM INTO`
  and an integrity check.
- **Cleaned manifests** — every readable resource type, custom resources
  included, without the fields the API server and controllers fill in, so
  they can be applied to this or another cluster.
- **Volume data** — a file-level PAX tar of each claim, of any
  provisioner, with owners, modes, times, hard links and extended
  attributes; volumes of the `local-path` provisioner included. Claims
  of a CSI driver with snapshot support are read from a VolumeSnapshot
  taken at one instant. Pre-backup and post-backup hooks in pod
  annotations quiesce an application, or dump a database into its
  volume, around the copy or the snapshot. Optional incremental copies
  store only the files that changed since the previous copy of a claim,
  with a full copy at least every `fullEvery` runs.
- **Restore** — namespaces, claims, volume data, then workloads, in that
  order; namespace mapping; existing objects skipped or updated.
- **Schedules and retention** — cron schedules in a time zone, keep the
  last N, daily, weekly and monthly; failed runs never push out good
  backups.
- **Encryption** — optional age encryption of everything a storage holds,
  with post-quantum keys that only the storage gateway sees.
- **Metrics and alerts** — readiness of storages, age, size and run time
  of the newest backup per schedule, failed runs; optional Prometheus
  alert rules in the chart.
- **Cross-cluster** — a second cluster imports the backups it finds in a
  storage and restores them.
- **Storage** — S3-compatible object storage, Azure Blob Storage
  (shared key or SAS token), Google Cloud Storage (service account key),
  SFTP (password or key, with a pinned host key), NFS, or a
  PersistentVolumeClaim; several clusters can share one destination with
  a prefix each.
- **Command line** — `kbo storage` lists, verifies and downloads backups
  straight from a storage, without a cluster.
- **Install** — one image and one binary; a Helm chart or one manifest
  file; tested on k3s and k3d, and on kubeadm with kind (v0.33.0,
  Kubernetes v1.37.0), datastore restore included.

## What a backup holds

| Part | Contents | Restored by |
|---|---|---|
| `etcd` | the etcd snapshot or the SQLite database | an administrator, on the control-plane nodes |
| `manifests` | one YAML file per object, cleaned, plus an index | a `Restore` |
| `volumes/<namespace>/<claim>` | a tar archive of the claim's files | a `Restore` |

Events, nodes, leases, endpoints and objects that a controller recreates
(the Pods of a Deployment, for example) are left out on purpose.
[docs/backup-contents.md](docs/backup-contents.md) lists exactly what is
in a backup and what is not.

## Trust by design

- **All or nothing.** A backup exists for readers once its index is
  written, and the index is written last. A part that failed or was
  skipped is reported as such.
- **Every byte is checked.** Each chunk and each part carries a SHA-256
  that a restore and `kbo storage verify` check.
- **Credentials stay in one pod.** The storage credentials (keys, SAS
  tokens, service account keys, SSH keys and passwords) and the NFS
  mount exist only in the storage gateway pod. Agents get a token for one
  directory, one access level and a limited time.
- **Restores do not overwrite by default.** Existing objects are skipped,
  and a volume that already holds files is left alone unless asked.
- **No tracking.** kbo has no telemetry and opens no connection that an
  administrator did not configure.

Details: [SECURITY.md](SECURITY.md) and [docs/security.md](docs/security.md).

## Quick start

Every release on [GitHub](https://github.com/Shavell/kbo/releases) ships
the container image, the Helm chart, plain manifests, the CRDs on their
own, the `kbo` binary and the KubeBench plugin. To try kbo on a local
k3d cluster without a storage server, follow
[Getting started](docs/getting-started.md); the full installation guide
is [docs/deployment.md](docs/deployment.md).

### Install

The datastore agent needs host network and a `hostPath` on a
control-plane node, so the operator namespace must admit the
`privileged` Pod Security level:

```bash
kubectl create namespace kbo-system
kubectl label namespace kbo-system pod-security.kubernetes.io/enforce=privileged
helm install kbo oci://ghcr.io/shavell/charts/kbo --version 0.6.2 --namespace kbo-system

# or plain manifests (they create the labelled namespace themselves)
kubectl apply -f https://github.com/Shavell/kbo/releases/download/v0.6.2/kbo.yaml

kubectl -n kbo-system rollout status deploy/kbo
```

### Storage

An S3-compatible bucket; the Secret lives in the operator namespace:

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
    credentialsSecretRef:
      name: s3-credentials
```

Or an NFS export. Nodes without the `mount.nfs` helper (a stock k3d node,
for example) mount only with an explicit version such as `nfsvers=4.1` or
`nfsvers=3,nolock`:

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

Azure Blob Storage, Google Cloud Storage and SFTP servers are described
the same way, with `azure`, `gcs` or `sftp` instead of `s3`: complete
examples in [docs/deployment.md](docs/deployment.md#storage).

### Back up, schedule, restore

```yaml
apiVersion: kbo.kubebench.io/v1alpha1
kind: Backup
metadata:
  name: first
spec:
  storageRef:
    name: s3
---
apiVersion: kbo.kubebench.io/v1alpha1
kind: BackupSchedule
metadata:
  name: nightly
spec:
  schedule: "0 2 * * *"
  timeZone: Europe/Istanbul
  retention:
    keepDaily: 7
    keepWeekly: 4
  template:
    spec:
      storageRef:
        name: s3
---
apiVersion: kbo.kubebench.io/v1alpha1
kind: Restore
metadata:
  name: shop
spec:
  backupRef:
    name: first
  includedNamespaces: [shop]
```

```bash
kubectl get kbo                     # storages, backups, schedules, restores
kubectl wait backup/first --for=condition=Complete --timeout=1h
kubectl get backup first -o wide    # phase of each part
```

The datastore snapshot is never restored by the operator: restoring etcd
replaces the whole cluster state and is done on the control-plane nodes
([disaster recovery](docs/deployment.md#disaster-recovery)).

## KubeBench plugin

`kubebench-plugin/` is an external UI plugin for KubeBench that lists the
storages, backups, schedules and restores of the active cluster and can
back up now, restore, delete, suspend and resume, within the user's role.
Every release attaches it as `kbo-kubebench-plugin-<version>.tar.gz`; see
[kubebench-plugin/README.md](kubebench-plugin/README.md).

## AI assistants (MCP)

`kbo mcp` serves kbo's tools over the Model Context Protocol: an assistant
lists storages, backups, schedules and restores and describes them, and,
with `--allow-write`, takes a backup, starts a restore, suspends a
schedule or deletes a backup. It runs on your machine over standard input
and output with your kubeconfig, or in the cluster over HTTP behind a
bearer token (`mcp.enabled=true` in the chart):

```bash
kbo mcp --context my-cluster                 # read only
kbo mcp --context my-cluster --allow-write
```

Details: [docs/mcp.md](docs/mcp.md).

## Development

Requirements: Go (the version in `go.mod`) and make. Optional: Docker,
Helm, kubectl and k3d for the end-to-end tests (kind for
`make e2e-kubeadm`); Node.js 24 for the plugin.

```bash
make build                       # bin/kbo
make test                        # unit tests
make generate                    # deepcopy code and CRDs after API changes
make manifests                   # deploy/kubernetes/kbo.yaml from the chart
make e2e                         # throwaway k3d clusters, S3 and NFS servers
make e2e-kubeadm                 # a throwaway kind (kubeadm) cluster, datastore restore included
make e2e-destinations            # Azure, GCS and SFTP storages against emulators
make e2e-limits                  # bandwidth, resources and priority class of agents
make e2e-selective-restore       # single objects and files of a volume
```

Checks before a pull request:

```bash
test -z "$(gofmt -l .)" && go vet ./... && go test ./... && make lint chart-lint
```

`make help` lists every target. Contribution rules:
[CONTRIBUTING.md](CONTRIBUTING.md).

## Documentation

[docs/README.md](docs/README.md) is the documentation home: where to
start, and every document.

| Document | Contents |
|---|---|
| [docs/getting-started.md](docs/getting-started.md) | A 15-minute tutorial on k3d: install, back up, restore, verify |
| [docs/concepts.md](docs/concepts.md) | The kinds, pods, tokens, parts, phases, storage layout and a glossary |
| [docs/guides/application-backup.md](docs/guides/application-backup.md) | Back up and restore one workload or Helm release |
| [docs/guides/database-consistency.md](docs/guides/database-consistency.md) | Hooks and volume snapshots for consistent database backups |
| [docs/guides/schedules-and-retention.md](docs/guides/schedules-and-retention.md) | Schedules, retention, expiry and incremental copies |
| [docs/guides/encryption.md](docs/guides/encryption.md) | Encrypted storages, keys, rotation and recovery keys |
| [docs/guides/monitoring.md](docs/guides/monitoring.md) | Metrics, alerts and a runbook for each alert |
| [docs/guides/migrate-cluster.md](docs/guides/migrate-cluster.md) | Move applications or namespaces to another cluster |
| [docs/guides/disaster-recovery.md](docs/guides/disaster-recovery.md) | Prepare for and recover from a lost cluster, datastore, namespace or volume |
| [docs/troubleshooting.md](docs/troubleshooting.md) | Storages, backups and restores that wait or fail, by message |
| [docs/faq.md](docs/faq.md) | Short answers to common questions |
| [docs/deployment.md](docs/deployment.md) | Installing, storages, schedules, restores, disaster recovery, upgrades |
| [docs/configuration.md](docs/configuration.md) | Every resource field, chart value, flag, annotation, label and metric |
| [docs/reference/cli.md](docs/reference/cli.md) | Every `kbo` command, flag and exit code |
| [docs/backup-contents.md](docs/backup-contents.md) | What a backup holds, what it leaves out and why |
| [docs/mcp.md](docs/mcp.md) | The MCP server for AI assistants: tools, local and in-cluster setup |
| [docs/security.md](docs/security.md) | Threat model, tokens, privileges, hardening checklist |
| [docs/architecture.md](docs/architecture.md) | Packages, controllers, agents, gateway, storage format |
| [docs/releasing.md](docs/releasing.md) | Versioning, cutting a release, verifying one |
| [docs/design.md](docs/design.md) | The v0.1 implementation contract |
| [charts/kbo/README.md](charts/kbo/README.md) | The Helm chart and its values |
| [CHANGELOG.md](CHANGELOG.md) | Release history |
| [ROADMAP.md](ROADMAP.md) | What may come next |

## License

kbo is free software, licensed under the
[GNU General Public License v3.0](LICENSE) (`GPL-3.0-only`). Contributions
are accepted under the same license with a
[Developer Certificate of Origin](CONTRIBUTING.md#developer-certificate-of-origin)
sign-off.
