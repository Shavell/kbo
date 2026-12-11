# kbo documentation

kbo, the Kubernetes Backup Operator, is a Kubernetes backup suite that
runs inside the cluster it protects. It backs up the cluster datastore,
every object as cleaned YAML and the files of PersistentVolumeClaims to
S3-compatible object storage, Azure Blob Storage, Google Cloud Storage,
an SFTP server, an NFS export or a volume, and restores them, driven by
four custom resources.

## Start here

**New to kbo.** Take a backup and restore it on a local cluster, then
learn the model behind it.

1. [Getting started](getting-started.md): a 15-minute tutorial on k3d.
2. [Concepts](concepts.md): the resources, the pods, the storage format.
3. [FAQ](faq.md): short answers to common questions.

**Running kbo in production.** Install it, back up to a storage outside
the cluster, and know when something fails.

1. [Deploying kbo](deployment.md): requirements, installation and a
   real storage ([S3](deployment.md#s3-compatible-object-storage),
   [Azure Blob Storage](deployment.md#azure-blob-storage),
   [Google Cloud Storage](deployment.md#google-cloud-storage),
   [SFTP](deployment.md#sftp) or [NFS](deployment.md#nfs)).
2. [Encryption](guides/encryption.md) of everything a storage holds.
3. [Schedules and retention](guides/schedules-and-retention.md), with
   incremental copies.
4. [Database consistency](guides/database-consistency.md) and
   [application backups](guides/application-backup.md).
5. [Monitoring](guides/monitoring.md): metrics and alerts.
6. [Security](security.md#hardening-checklist): the hardening checklist.
7. [Upgrades](deployment.md#upgrades), and
   [troubleshooting](troubleshooting.md) when a run does not complete.

**Recovering from a disaster.** Read this before you need it, and try
it on a disposable cluster.

1. [Disaster recovery](guides/disaster-recovery.md): install kbo in a
   new cluster, import the backups, restore.
2. [Restoring the datastore](deployment.md#restoring-the-datastore):
   etcd or SQLite, on the control-plane nodes.
3. [CLI reference](reference/cli.md): `kbo storage` reads and downloads
   backups without a cluster.
4. [Beyond the backups](backup-contents.md#what-else-could-be-backed-up):
   what a recovery needs that no backup holds, such as node files and
   keys.

**Developing or contributing.**

1. [CONTRIBUTING.md](../CONTRIBUTING.md): set-up, rules, checks,
   commits.
2. [Architecture](architecture.md): packages, controllers, agents,
   gateway.
3. [Design](design.md): the contract the code implements.
4. [Releasing](releasing.md): versioning, release workflow, CI.

## All documents

| Document | Type | Contents |
|---|---|---|
| [Getting started](getting-started.md) | Tutorial | Install, back up, delete, restore and verify on a local k3d cluster |
| [Concepts](concepts.md) | Explanation | The kinds, pods, tokens, parts, phases, layout and a glossary |
| [Frequently asked questions](faq.md) | Explanation | Short answers to common questions |
| [Back up and restore one application](guides/application-backup.md) | Guide | Back up and restore one workload or Helm release |
| [Consistent database backups](guides/database-consistency.md) | Guide | Hooks and volume snapshots for databases |
| [Schedules and retention](guides/schedules-and-retention.md) | Guide | Schedules, retention and incremental copies |
| [Encrypt a storage](guides/encryption.md) | Guide | Encrypted storages, keys and recovery keys |
| [Monitoring](guides/monitoring.md) | Guide | Metrics, alerts and what to do for each alert |
| [Migrate applications to another cluster](guides/migrate-cluster.md) | Guide | Move applications or namespaces to another cluster |
| [Disaster recovery](guides/disaster-recovery.md) | Guide | Rebuild a lost cluster from its backups |
| [Troubleshooting](troubleshooting.md) | Guide | Storages, backups and restores that wait or fail, and what to do |
| [Deploying kbo](deployment.md) | Reference | Installation, storages, backups, restores, disaster recovery, upgrades |
| [Configuration](configuration.md) | Reference | Every resource field, chart value, flag, annotation, label and metric |
| [CLI reference](reference/cli.md) | Reference | Every `kbo` command, flag and exit code |
| [What a backup contains](backup-contents.md) | Reference | What each part holds, what it leaves out and why |
| [Security](security.md) | Reference | Threat model, tokens, privileges, hardening checklist |
| [MCP server](mcp.md) | Reference | kbo's tools for AI assistants, local and in-cluster |
| [Helm chart](../charts/kbo/README.md) | Reference | The chart, its values and what it grants |
| [Plain manifests](../deploy/kubernetes/README.md) | Reference | Installing with `kbo.yaml` instead of the chart |
| [KubeBench plugin](../kubebench-plugin/README.md) | Reference | The UI plugin: what it shows, build and install |
| [Architecture](architecture.md) | Development | Packages, controllers, agents, gateway, storage format |
| [Design](design.md) | Development | The implementation contract |
| [Releasing](releasing.md) | Development | Versioning, cutting and verifying a release, CI |
| [Scale test results](dev/scale-test-results.md) | Development | Measurements of v0.5.0 under load |
| [Test campaign of v0.5.0](dev/test-campaign-v0.5.md) | Development | Security review, recovery drill, scale and fault tests |
| [Test refactor](dev/test-refactor.md) | Development | Plugin unit tests and the gateway's tests: cases, proof and speed |
| [Project README](../README.md) | Project | Overview, highlights and quick start |
| [CHANGELOG](../CHANGELOG.md) | Project | Release history |
| [ROADMAP](../ROADMAP.md) | Project | What may come next |
| [CONTRIBUTING](../CONTRIBUTING.md) | Project | How to contribute |
| [SECURITY](../SECURITY.md) | Project | Supported versions and reporting a vulnerability |

## Which guide do I need?

- Try kbo without a storage server:
  [Getting started](getting-started.md).
- Back up to a bucket, a container, an SFTP server or an NFS export:
  [S3](deployment.md#s3-compatible-object-storage),
  [Azure Blob Storage](deployment.md#azure-blob-storage),
  [Google Cloud Storage](deployment.md#google-cloud-storage),
  [SFTP](deployment.md#sftp),
  [NFS](deployment.md#nfs).
- Back up every night and keep a week, or store only what changed:
  [Schedules and retention](guides/schedules-and-retention.md).
- Back up one application before an upgrade:
  [Application backup](guides/application-backup.md).
- Get a consistent copy of a database:
  [Database consistency](guides/database-consistency.md).
- Keep backups unreadable to whoever holds the storage:
  [Encryption](guides/encryption.md).
- Restore a namespace, or restore it under another name:
  [Restore](deployment.md#restore),
  [into another namespace](deployment.md#into-another-namespace).
- Move applications or namespaces to another cluster:
  [Migrate a cluster](guides/migrate-cluster.md).
- Bring back a cluster that is gone:
  [Disaster recovery](guides/disaster-recovery.md).
- Put etcd or the SQLite datastore back in time:
  [Restoring the datastore](deployment.md#restoring-the-datastore).
- Be told when backups fail or get old:
  [Monitoring](guides/monitoring.md).
- Find out why a backup is `Pending`, `PartiallyFailed` or `Failed`:
  [Troubleshooting](troubleshooting.md).
- List, verify or download a backup without a cluster:
  [CLI reference](reference/cli.md).
- Look up a field, chart value or annotation:
  [Configuration](configuration.md).
- Know what is and is not in a backup:
  [What a backup contains](backup-contents.md).
- Harden an installation: [Security](security.md#hardening-checklist).
- Upgrade or uninstall kbo and keep the backups:
  [Upgrades](deployment.md#upgrades),
  [Uninstall](deployment.md#uninstall).
- Let an AI assistant check on backups: [MCP server](mcp.md).
