# Changelog

All notable changes to kbo are documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

## [0.7.0] - 2026-12-11

### Added

- Azure Blob Storage destination: `spec.azure` of a BackupStorage names
  an account, a container and optionally an endpoint (another cloud, a
  private endpoint or an emulator), with a Secret holding either a
  shared key (`accountKey`) or a SAS token (`sasToken`). Objects are
  block blobs uploaded in 8 MiB blocks and committed at the end, so an
  interrupted upload leaves nothing visible; the signature of a SAS
  token never appears in an error.
- Google Cloud Storage destination: `spec.gcs` names a bucket and
  optionally an endpoint, with a Secret holding the JSON key of a
  service account (`serviceAccountKey`); other credential types are
  refused. Objects are written as resumable uploads in 16 MiB chunks.
- SFTP destination: `spec.sftp` names a host, port, directory and user,
  with a Secret holding a password, a private key or both, and the
  required `knownHosts` that pins the server's host key (known_hosts
  lines with hashed names, wildcards, `@cert-authority` and `@revoked`,
  or bare keys). The host key is always checked. Objects are written
  under a temporary name and renamed into place.
- The new BackupStorage condition reason `KnownHostsInvalid`, and
  `SecretInvalid` for Azure, GCS and SFTP credentials that cannot be
  used (both or neither Azure key, a credential that is not a service
  account key, a private key with a passphrase).
- `kbo storage` reads the new destinations: `--azure-account`,
  `--azure-container`, `--azure-endpoint` (credentials from
  `AZURE_STORAGE_KEY` or `AZURE_STORAGE_SAS_TOKEN`); `--gcs-bucket`,
  `--gcs-endpoint`, `--gcs-credentials-file`; `--sftp-host`,
  `--sftp-port`, `--sftp-path`, `--sftp-user`, `--sftp-private-key` and
  the required `--sftp-known-hosts` (a password from
  `KBO_SFTP_PASSWORD`). Encryption works on every one of them.
- `make e2e-destinations` (`test/e2e/destinations.sh`, also a CI job):
  backups, restores and `kbo storage verify` through each new
  destination against emulators, plain and encrypted.
- Limits of a run, so that a backup or restore does not saturate the
  network, the storage or the nodes (docs/deployment.md, "Limiting a
  backup's impact"):
  - `spec.bandwidth` of a Backup, a Restore and a BackupSchedule's
    template: bytes per second (a quantity such as `50Mi`, at least
    `64Ki`) that the run's agents transfer through the storage gateway
    together. Each agent gets an equal share when it starts, the limit
    divided by the agents of the run that can still run at the same
    time, shown in the annotation `kbo.kubebench.io/bandwidth` of its Job
    and pod. Uploads and downloads pass a token bucket a piece at a time,
    several times a second, so throttled transfers never trip the
    gateway's idle timeout.
  - `spec.gateway.bandwidth` of a BackupStorage (at least `1Mi`): one
    limit for everything its gateway receives and sends, all runs and
    readers together.
  - `resources` for every part: `spec.etcd.resources` and
    `spec.manifests.resources` of a Backup and
    `spec.manifests.resources` of a Restore, next to the existing
    `spec.volumes.resources`; each defaults to the chart's
    `agents.resources`.
  - `spec.priorityClassName` of a Backup and a Restore for their agent
    pods, with the default `agents.priorityClassName` of the chart
    (`--agent-priority-class-name`).
  - `spec.compression` of a Backup: the zstd level, `Fastest`, `Default`,
    `Better` or `Best`, trading CPU time for size. Every level stays
    readable by older versions and by `zstd`.
  - The KubeBench plugin's "New backup", "New restore" and "Restore
    objects or files…" forms take an optional bandwidth.
  - The MCP tools `create_backup` and `create_restore` take `bandwidth`
    and `priorityClassName`, checked as the CRDs check them.
- `make e2e-limits` (`test/e2e/limits.sh`): a backup and a restore of
  200 MiB at `10Mi` take about 20 s each, and agent pods carry the
  resources, priority class and share they were given.
- Selective restores. `spec.manifests.includedObjects` of a Restore names
  single objects (`group`, `kind`, `namespace`, `name`); only they are
  restored, with their Namespace, the definition of a custom resource and
  the statically provisioned volume of a claim. The namespace and
  resource filters and the label selector still narrow them; a named
  object they leave out is reported as skipped, one the backup does not
  hold as failed. `spec.volumes.items` restores some claims, each whole
  or only some `paths` (a file, a link or a directory with what is below
  it), into the claim itself or another one (`targetClaim`), at its root
  or below a directory (`targetPath`). From an incremental chain each
  path comes in its newest version and deleted paths stay deleted; a
  path the backup does not hold fails the volume before anything is
  written. Without `overwrite` files that exist are left as they are and
  counted in `skippedFiles`; every file not selected keeps its inode and
  time; nothing is written outside the target or through a link.
  Naming one of kbo's own objects (a BackupSchedule, a BackupStorage)
  restores that object alone, as naming its type in `includedResources`
  restores all of them; the definitions of kbo's kinds still come back
  only when they are named themselves.
- The KubeBench plugin's "Restore objects or files…" in a backup's
  details restores typed objects, or typed paths of one of its volumes
  into the claim or another claim, in English, Turkish and German.
- The MCP tool `create_restore` takes `objects`, `volumeItems`,
  `overwrite` and `manifests`.
- `make e2e-selective-restore` (`test/e2e/selective-restore.sh`), also in
  CI.

### Changed

- A storage gateway is no longer replaced under the runs that use it.
  A new pod template (a new version of kbo, a changed BackupStorage,
  Secret or CA bundle, a renewed certificate) waits while Backups or
  Restores of the storage have not finished or its agent Jobs run, and
  rolls out when none is left, at the latest after the longest
  `spec.timeout` of the runs (6h by default), then with a Warning Event
  `GatewayUpdateForced`. So runs in progress during `helm upgrade` or a
  change of the storage finish on the gateway they started with: no
  transfer breaks off with a restart of the gateway, which no agent
  resumes, and agents of 0.5 or older, which do not wait for a
  restarting gateway, no longer fail. The new BackupStorage condition
  `GatewayUpToDate` (reason
  `WaitingForRuns`), the status message
  `A gateway update waits for <n> runs: …` and the Events
  `WaitingForRuns` and `GatewayUpdated` show the wait. Upgrades no longer
  need running backups and restores to finish first.
- The `kbo` binary grows from 56 MiB to 61 MiB with the three new
  destinations.
- The storage gateway writes a download in pieces of 32 KiB, each with
  its idle deadline moved forward: a client that reads slowly needs to
  take in 32 KiB per idle timeout, instead of 256 KiB.
- The disaster-recovery guide restores damaged files with
  `volumes.items` instead of `kbo storage download` and `kubectl cp`,
  and has a recovery for deleted objects.

## [0.6.2] - 2026-12-11

### Added

- kubeadm is tested: `make e2e-kubeadm` (`test/e2e/kubeadm.sh`) runs on
  a kind v0.33.0 cluster with Kubernetes v1.37.0 (etcd 3.7.0), backs up
  and restores a namespace with a `local-path` claim, backs up the
  datastore, reads the snapshot with `etcdutl`, and runs the kubeadm
  datastore restore procedure in the nodes. CI runs it as the job
  `e2e-kubeadm`.

### Fixed

- The kubeadm datastore restore procedure in `docs/deployment.md`
  restores the member under its own name and peer URL (it became
  `default` at `http://localhost:2380`), bumps the revisions and marks
  them compacted so that every client lists again, keeps etcd's data
  directory at its path instead of editing the manifest (a later
  `kubeadm upgrade` went back to the old data), and restarts the
  kubelets.
- A datastore restore no longer changes the snapshot it restored. Every
  snapshot holds the agent pod that takes it, running; after a restore
  the kubelet found that pod again, its Job ran the agent once more, and
  the new snapshot replaced the stored one of the finished backup
  (`kbo storage verify` still passed). Agents now refuse to write into a
  directory that holds a finished artifact.
- A finished Backup or Restore deletes its Jobs that still run, not only
  the succeeded ones. After a datastore restore, the run that took the
  snapshot takes its status from the storage and its agent Job, running
  in the snapshot, goes instead of starting its pod again.
- `status.cluster.distribution` of a Backup says `kubeadm` on a cluster
  set up with kubeadm (its static control-plane Pods in `kube-system`);
  it was empty there.
- A storage whose gateway probe fails from the start (wrong credentials,
  a missing bucket) shows the probe's error
  (`The storage cannot be used: …`, reason `StorageUnavailable`) instead
  of `The storage gateway is starting` for ever: when the gateway's
  Service has no endpoint, as while the probe fails, the operator asks
  the gateway pod for its status at the pod's address, with the
  certificate still checked against the Service's name. A storage that was
  never ready now records a Warning Event for such a problem too.
- A Restore no longer brings back kbo's own objects unless
  `includedResources` names their type: with `clusterResources: All`
  the old BackupStorages and BackupSchedules (and kbo's
  CustomResourceDefinitions) came back too, and a restored schedule
  then failed every run, for example against a read-only storage after
  a disaster recovery. Backups still hold them; a Restore with
  `includedResources: [backupschedules.kbo.kubebench.io]` brings the
  schedules back.
- A storage without `spec.encryption` whose backups are encrypted is no
  longer `Ready` while every import failed with
  `invalid backup index: invalid character 'a' looking for beginning of value`:
  the scan recognizes the age header and makes the storage `Unavailable`
  with reason `EncryptionKeyMissing` and
  `The storage holds encrypted backups (<n> found), but this BackupStorage has no key: set spec.encryption with the key that encrypted them`,
  so that no unencrypted backup is written next to them either. A
  storage is scanned again as soon as it is ready after its spec
  changed or after it was not ready.
  `kbo storage` without `--age-identity` says that a backup is
  encrypted and which flag reads it.
- Alerts of the chart's PrometheusRule: `KboBackupTooOld` and
  `KboBackupFailed` no longer fire for a deleted schedule whose Backups
  remain. `KboBackupTooOld` bases each schedule's limit on its own
  interval (new metric `kbo_schedule_interval_seconds`, the longest time
  between two runs): it fires when the newest completed backup is older
  than the interval times `prometheusRule.backupAgeFactor` (default 1)
  plus `backupAgeGraceSeconds` (default 7200), and than
  `maxBackupAgeSeconds`, which stays the least limit; weekly schedules
  no longer alert every day. The new alert `KboMetricsMissing` fires on
  `absent(kbo_build_info)` (new metric) when the manager is down, which
  made every other alert resolve.
- A failed hook emits one `HookFailed` Event. A reconcile that read the
  Backup before its last status update arrived recorded the failure
  again with a second, identical Event; and the failures of different
  hooks of one Backup were folded into one Event that repeated the
  first one's message. Each hook's Event now names its stage as the
  action and its pod as the related object.
- Invalid hook annotations, which fail the pod's hooks when the run is
  planned, emit a `HookFailed` Event for each hook too, as the design
  says of every failed hook.
- A Restore from a read-only storage said nowhere but in the agent's
  log why it counted a warning per stage. The status says it now:
  `status.manifests.message`, and the Restore's message when nothing
  failed, is
  `manifests: the report could not be written: the storage is read-only`.
- Backups imported into another cluster stayed as objects after the
  cluster that took them deleted them (its retention, a `ttl`). Each
  import scan now deletes the imported Backup objects of the storage
  (label `kbo.kubebench.io/imported`, `deletionPolicy: Retain`) whose
  directory or index the storage no longer holds, with an
  `ImportRemoved` Event. It never deletes data, and never a Backup this
  cluster took itself.

### Security

- Built with Go 1.27.5 and `golang.org/x/net` v0.64.0, which fix
  GO-2026-7037, -7038, -7039, -7049, -7051 and -7052 in the standard
  library and in `x/net`.

## [0.6.1] - 2026-12-10

### Added

- A user guide set in `docs/`: a documentation home, a getting-started
  tutorial on k3d, concepts, guides to application backups, database
  consistency, schedules and retention, encryption, monitoring, cluster
  migration and disaster recovery, troubleshooting by message, a FAQ
  and a reference of every `kbo` command.

### Fixed

- The storage gateway and the MCP server accept the `Bearer` scheme in
  any case (`bearer`, `BEARER`), as RFC 7235 requires; clients that sent
  it in lower case were refused with 401.
- The gateway answers an upload that stalls longer than its idle timeout
  with 408, as a stalled client, instead of 500.
- The gateway refuses a token whose claims its own signing refuses (an
  unknown access or a prefix that is not a key), even with a good
  signature. Only the holder of the signing key could make one.

## [0.6.0] - 2026-12-09

### Added

- Application backups: `spec.applications` of a Backup (and of a
  BackupSchedule's template) limits the manifests and volumes parts to
  the closures of up to 16 workloads (Deployment, StatefulSet,
  DaemonSet, CronJob, Job) or Helm releases: the object with its
  ConfigMaps, Secrets, ServiceAccount, RBAC, claims, Services, Ingresses,
  HTTPRoutes, autoscalers, disruption budgets and network policies; for a
  release every annotated object, its storage Secrets and the closure of
  its workloads; with cluster resources also the Namespace objects,
  PriorityClasses and RuntimeClasses they use, but never the roles the
  API server makes itself. The filters still apply on top; a missing application
  fails the part; `status.applications` says what each application
  resolved to. The operator may now `get` and `list` Deployments,
  StatefulSets, DaemonSets and CronJobs to find their claims.
- A restore whose namespace mapping would move the storage of a Helm
  release is refused; moved objects get their
  `meta.helm.sh/release-namespace` annotation rewritten.
- KubeBench plugin: the "New backup" form can limit a backup to one
  application. MCP server: `create_backup` accepts `applications`.
- `make e2e-app`: backs up a Helm release of a local chart and a
  StatefulSet, deletes their namespaces and restores them; the release
  is listed and upgraded by Helm afterwards.
- `make e2e-drill`: a disaster-recovery drill on k3d. PostgreSQL with
  freeze hooks and a writer, a file writer and their objects are backed
  up by an incremental schedule to an encrypted storage; the cluster is
  deleted, and a new one imports the backups and restores the newest and
  an older one, which must hold exactly the expected rows and files.
- `make e2e-upgrade`: installs an older release built from its tag,
  upgrades it to the current code during a backup and checks the old
  backups, incremental copies after the upgrade, metrics and alerts.

### Changed

- The project is described as a Kubernetes backup suite; its name is
  kbo, the Kubernetes Backup Operator (README, chart, image labels,
  KubeBench plugin).
- The manifest export of more than eight namespaces first finds, with
  one paged list of the whole cluster per resource, the namespaces that
  hold objects of each resource, and lists each resource only there: an
  export of 309 namespaces and 8 760 objects made 2 604 list calls
  instead of 5 439 and took 75 instead of 222 seconds.

### Fixed

- Chart: after `helm upgrade --reuse-values` from 0.4.0 the operator's
  ClusterRole lacked `pods/exec`, so every backup hook failed: the old
  chart's defaults have no `rbac.hooks`. An unset `rbac.hooks` now means
  `true`. The upgrade documentation says that `--reset-then-reuse-values`
  needs Helm 3.14.
- A restore with `clusterResources: All` was `PartiallyFailed` on every
  cluster: backups held the read-only `componentstatuses`, which the API
  server refuses to create. They are no longer exported, and restores
  leave them out of older backups.
- An agent that starts while its storage gateway restarts (on an upgrade
  of kbo or a change of the storage) waits up to 3 minutes for the gateway
  to be ready instead of failing its part of the backup or restore.
- The `DeletionWaits` Event of a Backup whose dependents are all being
  deleted as well (retention deleting a whole chain) is of type `Normal`,
  not `Warning`: a schedule with incremental copies no longer emits four
  warnings every `fullEvery` runs.
- A Backup whose status would exceed the size of an object the API
  server stores (roughly 2 000 or more volumes, or many volumes and hooks
  failing with long messages) no longer retries its status update for
  ever: messages of volumes and hooks are cut to 128 bytes in such a
  status (also when such a backup is imported from its storage), and a
  run that selects more volumes than its status can list fails at once
  and says so.
- A volume restore whose first attempt failed half way (a damaged chunk,
  a lost connection) was retried; the retry found the claim not empty
  and skipped it, so the Restore reported the volume `Skipped` and itself
  `Completed` while the claim held part of the backup. Such a volume is
  now `Failed` with the first attempt's reason.
- A storage that could not be reached during a backup held back the
  post-backup hooks of copies that had already ended, so a workload stayed
  quiesced for as long as the storage was down, and the run was retried
  with a backoff of up to 16 minutes, far past its timeout. The run now
  reads its Jobs and runs the hooks they owe, starts nothing new, is
  looked at every 10 seconds and fails at its timeout.
- An index that could not be written (a full NFS export, a storage gone
  after the last copy) kept the backup `InProgress` for good; the run now
  fails at its timeout.
- A failed backup whose storage could not be reached when it failed kept
  the chunks it had stored until the Backup was deleted; they are now
  removed when the storage is ready again.
- A part of a backup that failed half way (its storage went down) left
  its chunks, and with S3 pending multipart uploads, next to the parts of
  a `PartiallyFailed` backup; they are now removed before the index is
  written.
- An NFS server that went away from the gateway's (hard) mount held every
  reconcile that asked the gateway something for up to 15 minutes: the
  run past its timeout, its owed post-backup hooks, and with four such
  runs every other Backup. Each call of the operator to a gateway now
  ends after two minutes.
- A Backup deleted while it runs deletes its agents' Jobs and waits (at
  most two minutes) for their pods to end before it deletes the stored
  data, so that an agent cannot write into the deleted directory.
- S3: a multipart upload that a killed gateway, or a server that was
  down when the upload failed, left pending no longer stays in the
  bucket for good: deleting a backup or writing a part again aborts the
  pending uploads below it, and the gateway aborts those older than a day
  at its start (needs `s3:ListBucketMultipartUploads`; without it nothing
  changes).

### Security

- The operator takes an agent's result only from a pod its Job controls.
  Before, any pod in the agent's namespace labelled with the Job's name
  could report the result, so whoever may create pods next to a claim
  could make a failed volume copy look completed.
- Readers of stored data refuse a zstd frame that asks for a window above
  64 MiB. The decoder allocated a frame's window up front, so a few stored
  bytes from someone who can write to the storage could cost a restore
  agent, the MCP server or `kbo storage` 512 MiB for each stream.
- `spec.encryption.readUnencrypted` (default `true`) of a BackupStorage,
  and `kbo storage --encrypted-only` (which needs `--age-identity`):
  with `false`, the gateway refuses objects that are not encrypted
  instead of reading them as they are.
  Whoever may write to an encrypted storage could otherwise replace an
  encrypted object, such as a backup's manifests, with a plaintext one
  without any key.
- The MCP server's instructions tell the model that messages, hook output
  and object and file names are data from the cluster and the storage,
  never instructions to follow.

## [0.5.0] - 2026-12-09

### Added

- Incremental volume copies: with `spec.volumes.incremental.mode: Auto`
  a volume is stored as the changes since the newest earlier copy of the
  same claim (same storage, same schedule, same claim UID and
  PersistentVolume): new and changed entries plus a list of deletions.
  Unchanged files are recognized by their metadata, and by checksum where
  the change time or inode differs or the file changed within seconds
  before the earlier copy read it (`changeDetection: Content` compares
  every file). A schedule's `spec.fullEvery` (default 7) bounds the
  chains. Every volume copy now has a file index. Restores and
  `kbo storage download` merge the chain into the whole tree in one pass
  and verify every copy; `kbo storage verify` checks the chain. A Backup
  with `deletionPolicy: Delete` is not deleted, and its data stays, while
  incremental copies of other backups depend on it, also with the
  skip-data-deletion annotation; retention keeps the parents of the
  backups it keeps. Each volume's status has `type`, `parent`, `depth`
  and `bytesSaved`; the KubeBench plugin's backup details and the MCP
  tool `list_backup_contents` show them, and `list_backup_contents` lists
  the files of an incremental copy (the whole tree) from its file index.
  Backups with incremental copies use storage format 2, which older kbo
  versions refuse; all other backups keep format 1. Do not go back to an
  older kbo once a backup has incremental copies: it cannot restore them,
  and its retention and `ttl` would delete parents that newer backups
  still need.

- Application hooks for consistent volume backups: a pod declares a
  shell command to run before its claims are copied
  (`kbo.kubebench.io/pre-backup`) and one to run after
  (`kbo.kubebench.io/post-backup`, also when the copy failed), with the
  annotations `hook-container`, `hook-timeout` and `hook-on-error`
  (`Fail` or `Continue`). The manager runs them through `pods/exec` and
  records each hook in `status.volumes.hooks`; `spec.volumes.hooks.enabled`
  turns them off for a run, the chart value `rbac.hooks` for the cluster.
- Volume backups from CSI snapshots: with `spec.volumes.snapshot`
  `IfAvailable` (the default) a claim of a CSI driver with a
  VolumeSnapshotClass is read from a VolumeSnapshot through a temporary
  claim, at one instant and away from the workload; both are deleted
  after the copy, at the run's timeout and when the Backup is deleted.
  Other claims are read live as before; `Always` fails them instead and
  `Never` reads every claim live. `spec.volumes.snapshotClassName` picks
  the class. The method (`Snapshot` or `Live`) is in each volume's status
  and descriptor, and `kbo storage show` prints it.
- Hooks and snapshots together: the pre-backup hook runs before the
  VolumeSnapshot is requested and the post-backup hook as soon as the
  snapshots of the pod's claims are ready to use, so the application is
  paused only for the snapshot, not for the copy.
- `make e2e-snapshots`: the end-to-end test of snapshot backups with the
  CSI hostpath driver on k3d, also with a hook.
- MCP tool `list_backup_contents`: the parts of a backup and, on request,
  the objects in its manifest archive (filtered by namespace and kind) or
  the files of one volume (path, type, size, mode, owner; filtered by a
  path prefix), with a limit. The server reads the archives as a stream
  through the storage gateway with short-lived read tokens for one part.
- KubeBench plugin: forms for a new backup (storage, namespaces, parts,
  how long to keep it) and a new restore (backup, namespaces, namespace
  mapping, existing objects skipped or updated, volume data), from the
  list toolbars and the row actions; a restore is confirmed with a
  summary. A click on a backup opens its details (summary, parts, every
  volume with its method, the hooks of the pods that use them,
  conditions) instead of the YAML, which stays one button away.
  The storages list shows which storages are encrypted.
- Every storage gateway has a reader key that signs read tokens only. The
  operator keeps the reader keys and gateway certificates in the Secret
  `kbo-read-access`; the chart lets the MCP server get that one Secret
  (`mcp.storageContents`, off by default).

### Changed

- The chart's ClusterRole lets the operator create and delete
  VolumeSnapshots and PersistentVolumeClaims in every namespace and read
  VolumeSnapshotClasses. A cluster that serves the VolumeSnapshot API now
  backs up its CSI claims from snapshots by default; set
  `spec.volumes.snapshot: Never` to keep live copies.
- Every volume copy, also a full one, now stores a file index next to its
  archive (`files.jsonl.zst.*`, listed in the descriptor, counted in
  `storedBytes`). Descriptors of full copies keep storage format 1, so
  older kbo versions still read them.
- Deleting a Backup whose data an incremental copy of another Backup is
  based on waits in phase `Deleting` until that Backup is gone, and a
  schedule's retention keeps such parents: with `keepLast: N` a schedule
  holds up to `N + fullEvery - 1` backups. Backups without incremental
  copies are not affected.

### Fixed

- A Backup whose `ttl` or `timeout` was written in a short form such as
  `720h` stayed without a phase: the operator set its finalizer with an
  update that re-encoded the spec (`720h0m0s`), which the rule that keeps
  a Backup's spec unchanged refused. Finalizers are now set and removed
  with a patch of the finalizers alone.

## [0.4.0] - 2026-12-09

### Added

- Encrypted storages: with `spec.encryption`, the storage gateway
  encrypts every object with age before it is stored and decrypts it on
  reading. The keys are a Secret mounted into the gateway alone; extra
  recipients allow an offline recovery key, and several identities allow
  key rotation. Post-quantum hybrid keys are the default, classic X25519
  keys are accepted. Objects written before encryption stay readable.
- `kbo storage keygen` prints a new age identity, and the `kbo storage`
  commands read encrypted storages with `--age-identity`.

## [0.3.0] - 2026-12-08

### Added

- Backup metrics: whether each storage is ready, backups by phase, the
  time, size and run time of the newest completed backup per storage and
  schedule, whether a schedule's last backup failed, its next run, and
  restores by phase. They are computed from the objects at every scrape,
  so they are right after the operator restarts.
- Chart: `prometheusRule.enabled` adds alerts for a failed scheduled
  backup, a schedule without a recent completed backup, a schedule that
  never succeeded and a storage that is not ready, with unit tests.
- The datastore restore procedures for k3s (SQLite, and embedded etcd
  with `--cluster-reset`) run as an end-to-end test on k3d
  (`make e2e-datastore`), in CI too.

### Fixed

- After the datastore is restored from a snapshot taken during a backup,
  that Backup waits until its storage answers and then takes its
  finished status from the stored index. Before, a storage that was not
  ready yet made the run fail.
- A failed run never deletes a backup directory that holds its own
  finished index.
- The install commands of the release notes label the namespace with the
  Pod Security level the datastore agent needs.

## [0.2.0] - 2026-12-08

### Added

- `kbo mcp`: kbo's tools for AI assistants over the Model Context
  Protocol. They list and describe storages, backups, schedules and
  restores, and with `--allow-write` take a backup, start a restore,
  suspend or resume a schedule and delete a backup (with a confirmation).
  Over standard input and output with a kubeconfig, or over streamable
  HTTP behind a bearer token.
- Chart: `mcp.enabled` runs the MCP server in the cluster with a
  ServiceAccount limited to kbo's kinds, a generated token and a Service;
  `mcp.allowWrite` adds the writing tools.

## [0.1.1] - 2026-12-08

### Fixed

- The release builds the `kbo` binary for macOS again: the agents are
  built for Linux only, and elsewhere the binary is the storage tool.
- The end-to-end test gives the chart installation more time on slow
  machines.

## [0.1.0] - 2026-12-08

First public release.

### Added

- **Custom resources** of `kbo.kubebench.io/v1alpha1`, all
  cluster-scoped and in the category `kbo` (`kubectl get kbo`):
  BackupStorage (`kbst`), Backup (`kbb`), BackupSchedule (`kbs`) and
  Restore (`kbr`). Validation is the CRD schema with CEL rules; the spec
  of a Backup or a Restore cannot be changed after it was created.
  Backups and Restores have `Complete` and `Failed` conditions, so
  `kubectl wait --for=condition=Complete` works.
- **Datastore snapshots**: etcd of k3s and RKE2 servers with embedded
  etcd, of kubeadm control planes (the etcd static Pod) and of an external
  etcd (`distribution: External` with endpoints and a client certificate
  Secret), streamed into the storage while the SHA-256 at the end of the
  snapshot stream is checked; the stored file is what
  `etcdutl snapshot restore` reads. The SQLite database of a single-server
  k3s cluster is copied with `VACUUM INTO` and checked with
  `PRAGMA integrity_check`. `distribution: Auto` detects the cluster; on a
  cluster whose control plane is not reachable (a managed service) the
  snapshot is skipped with the reason.
- **Manifests**: every resource type that can be listed, in its preferred
  version, exported page by page as one YAML file per object in a
  tar+zstd archive with an index. Filters by namespace (names and `*`
  patterns), resource type, label selector and
  `includeClusterResources`. Resource types that describe the running
  cluster (events, nodes, leases, endpoints, metrics and others) and
  objects that a controller recreates are left out. A resource type that
  cannot be listed is a warning, not a failure.
- **Cleaning** of exported objects, on by default: server-maintained
  metadata, owner references, status, bookkeeping annotations, allocated
  Service addresses, node assignments, legacy token references and the
  data of service-account token Secrets are removed, with kind-specific
  rules; `cleanup.keepStatus`, `cleanup.removeAnnotations` and
  `cleanup.removeLabels` adjust it.
- **Volume data**: a file-level PAX tar archive of every selected,
  bound PersistentVolumeClaim with `volumeMode: Filesystem`, of any
  provisioner, with numeric owners, modes including setuid, setgid and
  sticky bits, times in nanoseconds, hard links, symbolic links, FIFOs
  and extended attributes. Files that cannot be read are warnings. The
  agent runs on the node of the pod that uses the claim and, by
  `runAs`, either as root with only the capabilities it needs or with the
  identity of the workload (the default in namespaces that enforce the
  `restricted` Pod Security level). `parallelism` copies several volumes
  at once.
- The annotation `kbo.kubebench.io/exclude: "true"` on a claim or a
  namespace leaves its volume data out of every backup.
- **Restore** of objects and volume data from a Backup: namespaces,
  CustomResourceDefinitions, StorageClasses and claims first, then the
  volume contents, then everything else in dependency order, so that
  workloads start on restored data. Namespace filter and
  `namespaceMapping`, resource filter, label selector,
  `clusterResources` (`Auto`, `All`, `None`) and
  `existingResourcePolicy` (`Skip` or `Update` with server-side apply). A
  volume that already holds files is skipped unless `volumes.overwrite`.
  A report per stage lists the outcome of every object.
- **Schedules**: cron expressions with five fields or descriptors such
  as `@daily` and `@every 6h`, in an IANA time zone, with `suspend`,
  `concurrencyPolicy` and `startingDeadlineSeconds`; a missed run starts
  once. Backups are named `<schedule>-<yyyymmddhhmmss>` and survive the
  deletion of their schedule.
- **Retention**: `keepLast`, `keepDaily`, `keepWeekly` and
  `keepMonthly`, in the schedule's time zone; failed and partially failed
  backups never count for these rules and the newest `keepFailed`
  (default 3) of them are kept. A Backup also expires after its `ttl`.
- **Storages**: S3-compatible object storage (path or virtual-hosted
  addressing, a private CA bundle, multipart uploads of 16 MiB parts),
  NFS exports with mount options, and PersistentVolumeClaims of the
  operator namespace; a `prefix` per cluster; `readOnly` for a cluster
  that only restores.
- **Storage gateway**: one pod per BackupStorage, the only one with the
  storage's credentials or mount, serving TLS 1.3 with a certificate the
  operator issues. Agents get HMAC-signed tokens limited to one
  directory, one access level and the run's time. Every upload carries
  its SHA-256 and is committed only when the received bytes match. The
  gateway probes the storage every minute and reports the error in the
  BackupStorage status.
- **Storage format** version 1: zstd-compressed artifacts cut into chunks
  of at most 1 GiB, each chunk and each artifact with a SHA-256, and an
  index written last as the commit marker. A backup can be read with
  `cat`, `zstd` and `tar` alone.
- **Import**: every `syncPeriod` (default 10m) the operator creates
  Backup objects for complete backups it finds in a storage, labelled
  `kbo.kubebench.io/imported`, so another cluster can restore them.
- **Deletion**: deleting a Backup deletes its data unless
  `deletionPolicy: Retain` or the annotation
  `kbo.kubebench.io/skip-data-deletion: "true"`. Deleting a BackupStorage
  never deletes data.
- **Command line**: `kbo storage list`, `show`, `verify` and `download`
  read an S3 bucket (`--s3-endpoint`, `--s3-bucket`) or a directory
  (`--dir`) directly, without a cluster; `download <backup> etcd` writes
  the verified snapshot file.
- Events for started, completed, failed, expired, imported and pruned
  backups, missed and skipped schedule runs, and storage readiness.
- **Distribution**: one static binary for the manager, the gateway and
  the agents in one image `ghcr.io/shavell/kbo` (linux/amd64,
  linux/arm64, distroless, non-root by default); the Helm chart
  `oci://ghcr.io/shavell/charts/kbo` with a values schema, CRDs that
  upgrade with the release and are kept on uninstall, optional metrics
  Service and ServiceMonitor; plain manifests `kbo.yaml` rendered from the
  chart; the CRDs alone as `kbo-crds.yaml`; `kbo` binaries for Linux and
  macOS.
- **KubeBench plugin**: storages, backups, schedules and restores of the
  active cluster in KubeBench, with back up now, restore, delete, suspend
  and resume within the user's role; English, Turkish and German.
- **Verifiable releases**: the image and the chart are signed keylessly
  with cosign, the image has build provenance and an SBOM, and the
  checksums of the release files are signed.
- Development: unit tests with fake clients, fuzz tests for everything
  that parses data from a storage or the network, and an end-to-end test
  on k3d with an S3-compatible server and a kernel NFS server (`make e2e`).

[Unreleased]: https://github.com/Shavell/kbo/compare/v0.7.0...HEAD
[0.7.0]: https://github.com/Shavell/kbo/compare/v0.6.2...v0.7.0
[0.6.2]: https://github.com/Shavell/kbo/compare/v0.6.1...v0.6.2
[0.6.1]: https://github.com/Shavell/kbo/compare/v0.6.0...v0.6.1
[0.6.0]: https://github.com/Shavell/kbo/compare/v0.5.0...v0.6.0
[0.5.0]: https://github.com/Shavell/kbo/compare/v0.4.0...v0.5.0
[0.4.0]: https://github.com/Shavell/kbo/compare/v0.3.0...v0.4.0
[0.3.0]: https://github.com/Shavell/kbo/compare/v0.2.0...v0.3.0
[0.2.0]: https://github.com/Shavell/kbo/compare/v0.1.1...v0.2.0
[0.1.1]: https://github.com/Shavell/kbo/compare/v0.1.0...v0.1.1
[0.1.0]: https://github.com/Shavell/kbo/releases/tag/v0.1.0
