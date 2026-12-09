# Test campaign of v0.5.0

Four tests of kbo v0.5.0 (commit `9512f9b`), run on 2026-12-09: a
security review, a disaster-recovery drill with an upgrade test, a scale
and soak test, and fault injection. Each test fixed what it found on its
own branch (`test/security`, `test/drill`, `test/scale`, `test/chaos`);
the branch `integrate/testing` merges them. The raw numbers of the scale
and soak test are in [scale-test-results.md](scale-test-results.md).

## Environment

- Host: AMD Ryzen 7 5700G (16 threads), 58 GB RAM, Fedora (kernel
  7.0.11), Docker 29.5.3. Other k3d clusters ran on the host at the same
  time.
- k3d 5.9.0 with k3s v1.35.5+k3s1 (SQLite datastore unless noted, embedded
  etcd where noted), versitygw v1.11.0 as the S3 server, the kernel NFS
  server of `test/e2e/nfs-server`, Helm 3.9.1, Go 1.27.4.
- kbo built from the tree (`docker build`) and installed with the chart.
  The upgrade test builds v0.4.0 from its tag.

## What each test did

### Security review

Code review of the operator, the gateway, the agents, the MCP server, the
chart and the CI and release workflows, with a unit test for each finding;
no escalation was tried on a cluster. gofmt, `go vet`, `go test -race`,
golangci-lint with gosec (0 issues), `make chart-lint` and govulncheck (no
reachable vulnerability) passed. The token scheme (HMAC-SHA256 compared in
constant time, prefixes checked by segment, `..` refused), restore
extraction (`os.Root`, no symlinks followed, device files skipped) and
logging were checked and found sound.

### Disaster-recovery drill and upgrade test

`make e2e-drill` (760 s in the measured run): PostgreSQL 17 (180 MiB data directory) with a
pre-backup hook that locks a table and runs `CHECKPOINT`, a writer
inserting a row every 100 ms, a file writer on a second claim, RBAC, an
Ingress and custom resources. A schedule every minute (incremental mode
`Auto`, `fullEvery: 3`, `keepLast: 4`) to an encrypted S3 storage ran 9
times. A full copy stored 49.6–58.6 MiB, an incremental one 7.1–9.9 MiB
(pg-data: 1.7 of 17.4 MiB, 162.8 MiB saved); runs took 16–26 s. The
cluster was deleted; a new cluster imported 6 backups and restored both
namespaces (`clusterResources: All`): 5 630 rows with an equal checksum,
amcheck and `verify_heapam` clean, 66 file entries identical, workloads
ready 65 s after the old cluster was deleted. An older incremental backup
restored into another namespace held exactly the 3 269 rows written
before its hook froze the table.

`make e2e-upgrade` (732 s in the measured run): v0.4.0 with four storages (S3 and NFS, plain
and encrypted) and four full backups (format 1), then
`helm upgrade --reuse-values` (4 s) during a slow 216 MiB backup. The old
backups verify, download and restore with the new code; the schedule
continues and becomes incremental (format 2, 566 B stored for an
unchanged volume); the v0.4.0 binary refuses format 2 with a clear
message; no metric series was lost and the chart's alert rules behaved in
a Prometheus.

### Scale and soak

Scale (1 server, 3 agents): 309 namespaces, 8 760 objects of 27 types,
2 000 custom resources, a 1 MB ConfigMap, 60 small claims, one claim with
1.5 million files and one with 7 GB of large and sparse files. A full
backup took 212 s (2.30 GB stored), 141 s with the manifest change below;
an incremental one without changes stored 84 MB; restoring all `sc-*`
namespaces took 405 s. The manager stayed at 25–27 MiB anon and 199
goroutines. Status size limits were measured on embedded etcd: 1 000
volume items (438 KB) are stored, 5 000 (2.3 MB) are refused.

Soak: a schedule every minute for 2 h 31 min, 151 runs, all `Completed`,
15–20 s each; retention never kept more than 7 Backups; no Job, claim,
Secret, pod or pending multipart upload left behind; manager RSS 56 to
65 MiB, gateway without steady growth; no alert fired; restores of the
newest backup and of a chain of 5 copies matched byte for byte.

### Fault injection

`make e2e-chaos` (15 scenarios on one cluster with 1 server and 2 agents,
S3 and NFS): killed manager (planning, full and incremental copies,
restore, deletion), killed leader of two replicas, killed gateway, S3
down for 30 s and past the 3-minute run timeout, NFS server off the
network for 40 s and past the timeout, a full NFS export, a deleted Job, a
deleted running Backup with hooks, a stopped node, wrong credentials, a
damaged chunk, a manager killed during a scheduled incremental run, and a
stopped API server. After each it checks that finished backups verify,
completed restores match byte for byte, runs end within their timeout,
nothing is left behind, owed post-backup hooks ran and the next run
completes. With the fixes, a run whose storage stays down ended 165 s
(S3) and 275 s (NFS) after the outage began in the measured runs; before them, the NFS case
ended more than 7 minutes past its 3-minute timeout.

## Findings

Severities of the security, drill and scale findings are those of their
reports; the fault injection commits give none, so theirs are assigned
here by impact.

| # | Test | Severity | Finding | State |
|---|---|---|---|---|
| 1 | drill | High | After `helm upgrade --reuse-values` from 0.4.0 the ClusterRole lacked `pods/exec` (`rbac.hooks` unset), so every backup hook failed. | Fixed `5f798a7` |
| 2 | chaos | High | With the storage unreachable during a run, owed post-backup hooks did not run (workload left quiesced), the run backed off up to 16 min past its timeout, and an index that could not be written kept the Backup `InProgress` for good. | Fixed `5b5410e` |
| 3 | chaos | High | A call to a gateway whose NFS hard mount hung blocked the reconcile for up to 15 min; four such runs would hold every Backup worker. | Fixed `744f6ba` (2-minute bound per call) |
| 4 | chaos | High | A volume restore retried after failing half way was reported `Skipped` and the Restore `Completed` while the claim held part of the backup. | Fixed `210517f` |
| 5 | security | Medium | Agent results were read from any pod carrying the Job's name label, so a namespace user could forge a successful copy. | Fixed `f132f72`; a forged owner reference remains possible |
| 6 | security | Medium | Encrypted storages read objects without the age header as plaintext, so a storage writer without the key could plant manifests. | Fixed as a setting `8debde3` (`readUnencrypted`, default `true`; `kbo storage --encrypted-only` needs `--age-identity`) |
| 7 | security | Medium | Agent tokens cannot be revoked; a volume token (access `a`) stays valid for the run timeout plus one hour. | Open, documented `b837d3b` |
| 8 | security | Medium | Checksums are stored next to the data and age does not authenticate the writer: whoever writes to the storage can replace a whole backup consistently. | Open, documented `b837d3b` |
| 9 | security | Medium | Slow pre-backup hooks of one namespace can hold the run's parallelism slots until the run timeout and fail every other namespace's volumes. | Open, documented `b837d3b` |
| 10 | drill | Medium | Every backup exported `componentstatuses`, so every Restore with `clusterResources: All` was `PartiallyFailed`. | Fixed `267174f` |
| 11 | drill | Medium | Agents started while their gateway restarted failed on "connection refused" (2 of 4 upgrade runs `PartiallyFailed`). | Fixed `943e4aa` (wait up to 3 min); v0.4 agents during the upgrade and transfers cut mid-stream are not retried |
| 12 | scale | Medium | A Backup status larger than etcd stores was refused and retried for ever, the Backup stuck `InProgress`. | Fixed `19a47a7`, `a7ff81d` |
| 13 | scale | Medium (performance) | The manifest export listed every resource in every namespace: 5 439 list calls, 222 s for 309 namespaces. | Fixed `9c33c9c` (2 604 calls, 75 s) |
| 14 | chaos | Medium | Multipart uploads interrupted by a killed gateway or an S3 outage stayed pending in the bucket for good. | Fixed `dfd1363` |
| 15 | chaos | Medium | Restores during a gateway kill or an S3 outage end `PartiallyFailed` (2 of 3 volumes failed): an agent does not resume a transfer that broke off. Reported correctly, but not recovered. | Open |
| 16 | security | Low | zstd frames could ask for a 512 MiB window, allocated before decoding. | Fixed `1bbfc15` (64 MiB limit) |
| 17 | security | Low | Text from the cluster (hook output, names) reaches the MCP client's model. | Hardened `4f74c69` |
| 18 | security | Low | CI installed k3d without a checksum; tests fetched a tarball and manifests by tag and used an unpinned alpine image. | Fixed `34a160b` |
| 19 | security | Low | The operator namespace is equivalent to cluster-admin (restore and manifests ServiceAccounts, any Secret as storage credentials). | Open, documented `b837d3b` |
| 20 | security | Low | No upload size limit per token; the chart ships no NetworkPolicy. | Open, documented `b837d3b` |
| 21 | chaos | Low | Failed parts left chunks next to the parts of a `PartiallyFailed` backup; a failed run whose storage was down kept its chunks. | Fixed `52f312d`, `5b5410e` |
| 22 | chaos | Low | A Backup deleted while running deleted its directory while agents still wrote into it. | Fixed `9f9f54d` |
| 23 | scale | Low | The manifest agent holds one resource of one namespace and the object index in memory: 105 MiB for 50 262 objects; the 1 GiB limit is reached at a few hundred thousand objects in one namespace (extrapolated). | Open |
| 24 | scale | Low (design) | Every volume copy stores the file index of the whole tree: 79 MB per copy for 1.5 M files. | Open (needs a format change) |
| 25 | scale | Low | About one in four status updates of a running Backup conflicts (409) and most Jobs are created twice (409); harmless. | Open |
| 26 | scale | Low | Retention deleting a chain emitted a `Warning` `DeletionWaits` Event per Backup. | Fixed `25c4c58` |
| 27 | drill | Low (test) | The kubelet's fsGroup recursion adds group write to restored files; not a kbo bug. | Tests use `OnRootMismatch` |
| 28 | chaos | Info | A pre-backup hook running when the manager is killed counts as failed (design §5.4); the volumes of its pod may fail. | As designed |
| 29 | drill | Info | `status.backups` and `kbo_storage_backups` refresh only at the import scan (`syncPeriod`, 10 min). | As documented |
| 30 | scale | Info | A changed file is stored whole (1 MiB changed in a 2 GiB file stores 2.15 GB); sparse files are read at their apparent size but restored sparse. | As documented |
| 31 | verification | Medium | Importing a backup whose index holds long messages wrote a status larger than etcd stores; the object was refused, deleted and imported again at every scan. | Fixed `cabf079` |
| 32 | verification | Low | `kbo storage --encrypted-only` without `--age-identity` refused nothing. | Fixed `ae99fa7`, `6f62a77` (now a usage error) |
| 33 | verification | Low | A volume restore whose first attempt fails before touching an already non-empty claim is reported `Failed` with "the claim holds part of the backup" instead of `Skipped`. | Open |
| 34 | verification | Low | A Restore's status has no size bound like a Backup's. | Open |

### Integration

Merging the branches showed one interaction: since finding 5's fix only
pods the Job controls report its result, so the fault-injection test of
finding 4 had to give its fake pods the Job as controller, as real Job
pods have. The status updates the chaos fixes added (`removeFailedRun`)
go through the status size limit of finding 12. The independent
verification found that the status written when a backup is imported did
not (finding 31, fixed); the short message of a Backup that waits in
`Deleting` is still written without the limit, within its margin. The older e2e scripts take `KBO_E2E_API_PORT`, and
CI runs `e2e-drill`, `e2e-upgrade` and `e2e-chaos`.

## Verification of integrate/testing

An independent review of the merged branch compared every hunk of the
four branches with the merged tree and found none lost. Reverting each of
these fixes made its regression test fail: the agent-result ownership
check (finding 5), the half-restored restore (4), the unreachable-storage
handling (2), the status size limit (12) and the `rbac.hooks` default (1);
a missing test for `a7ff81d` was added (`1564be6`). It found findings 31
to 34 and a gap in `docs/design.md` (agents waiting for the gateway,
`d6ff486`).

On the merged branch all checks pass (gofmt, `go vet`, `go test -race`,
`make lint chart-lint`, generated files current) and all seven e2e
suites passed on k3d, run four at a time on one host:

| Suite | Result | Minutes |
|---|---|---|
| `run.sh` | PASS | 7 |
| `snapshots.sh` | PASS | 3 |
| `upgrade.sh` | PASS | 11 |
| `drill.sh` | PASS | 14 |
| `datastore-restore.sh` | PASS | 3 |
| `incremental.sh` | PASS | 6 |
| `chaos.sh` (15 scenarios) | PASS | 55 |

## Residual risks

- Whoever can write to a storage can replace backups consistently, and a
  restore applies what it finds with cluster-admin rights (findings 6
  and 8). `readUnencrypted: false`, bucket versioning or object lock and
  restricted storage credentials reduce this; authenticated writes would
  need a format change.
- Agent tokens stay valid until the run timeout plus one hour (finding 7).
- A pod with a forged controller reference to an agent's Job can still
  report its result (finding 5); creating pods in a namespace with
  volumes to back up should be limited to trusted users.
- Hooks of one tenant can delay or fail the volumes of others in one
  Backup (finding 9); separate Backups per tenant avoid it.
- Transfers that break off are not resumed (findings 11 and 15): an
  outage of the storage or the gateway during a restore fails the
  affected volumes, and the restore must be started again.
- A deleted Backup's finalizer waits at most two minutes for running agent
  pods; a pod that never reports its end (a lost node) may still write
  after the data is deleted, and a pod labelled like a kbo agent delays
  the deletion by up to two minutes.
- Not tested: block volumes, CSI snapshots and NFS or PVC storages at
  scale, more than one manager replica under load, multi-server control
  planes, a real etcd datastore at scale, `--reset-then-reuse-values`
  (Helm 3.14+), Prometheus Operator objects, and downgrades on format-2
  data.
