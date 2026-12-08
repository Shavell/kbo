# kbo roadmap

This page lists what has shipped and what is likely to come next. It is a
statement of direction, not a promise: items move, merge or disappear as
we learn more.

## How the roadmap works

- **Themes, not dates.** Work is grouped by theme. Everything under
  [Next](#next-candidates) is a candidate, in no particular order.
- **GitHub is the place to discuss it.** Proposals and questions go to
  the [issues](https://github.com/Shavell/kbo/issues) of `Shavell/kbo`.
  Before you start on something large, open an issue so we can agree on
  the approach ([CONTRIBUTING.md](CONTRIBUTING.md)).
- **Versions follow [Semantic Versioning](https://semver.org/spec/v2.0.0.html).**
  While kbo is `0.x`, a minor version may change behaviour; the
  [CHANGELOG](CHANGELOG.md) says what to do when upgrading
  ([docs/releasing.md](docs/releasing.md) describes how a release is cut).
- **The CHANGELOG records what shipped.** This page records intent. When an
  item ships it moves to the CHANGELOG and leaves this page.
- **Sizes** are rough: **S** is a contained change in one package, **M** a
  feature across the API types, a controller and an agent, **L** a new
  subsystem or a change to the storage format or the security model.

## v0.1 (released 2026-12-08)

The first release: datastore snapshots of etcd and of the SQLite database
of k3s, cleaned manifests and file-level volume data, to S3-compatible
object storage, NFS or a volume; restores with namespace mapping;
schedules with retention; import of another cluster's backups; the
`kbo storage` tool; the Helm chart, plain manifests and the KubeBench
plugin. The full list is in the [CHANGELOG](CHANGELOG.md#010---2026-12-08).

## Next (candidates)

The candidates come from the "out of scope" list of the v0.1 contract
([docs/design.md](docs/design.md)), the limits listed in
[docs/backup-contents.md](docs/backup-contents.md) and
[docs/security.md](docs/security.md), and requests.

### Data

| Item | Value | Size |
|---|---|---|
| Client-side encryption | Encrypt artifacts before they leave the cluster, with a key the storage never sees; today backups are as safe as the storage | L |
| CSI volume snapshots | Copy a volume from a snapshot taken at one moment instead of from the live file system | L |
| Pre and post hooks in workload pods | Run a command in the workload (flush, freeze, dump a database) before and after its volume is copied | M |
| Block volumes | Back up claims with `volumeMode: Block`, which are reported as failed today | M |
| Incremental volume backups | Store only what changed since the previous backup of a claim | L |
| Restore of a single object or file | Pick one object from the manifests or one path from a volume archive instead of a namespace | M |

### Destinations

| Item | Value | Size |
|---|---|---|
| More destinations | Azure Blob Storage, Google Cloud Storage, SFTP and WebDAV as storage types besides S3, NFS and volumes | M each |
| NFS options | Kerberos (`sec=krb5`, `krb5i`, `krb5p`) and the node configuration it needs, for authentication and encryption in transit | M |

### Operations

| Item | Value | Size |
|---|---|---|
| Metrics and alerts per backup | Metrics for the phase, duration, size and age of the last backup per storage and schedule, with example alert rules; today only the controller's own metrics are served | M |
| A built-in KubeBench backend plugin | The KubeBench integration as a backend plugin that ships with KubeBench, in place of the external UI plugin | M |
