# Scale and soak test results (v0.5.0)

Raw measurements of kbo v0.5.0 (commit `9512f9b`) under load, taken on
2026-12-09, and of the changes made because of them. Numbers are single
runs on a shared host; treat differences below about 20 % as noise.

## Environment

- Host: AMD Ryzen 7 5700G (16 threads), 58 GB RAM, Fedora (kernel
  7.0.11), Docker 29.5.3, NVMe-backed XFS root. Other k3d clusters ran
  on the host at the same time.
- Clusters: k3d 5.9.0, k3s v1.35.5+k3s1. Scale cluster: 1 server and 3
  agents, SQLite datastore (kine). Soak cluster: 1 server, SQLite. Status
  size checks: 1 server with embedded etcd (`--cluster-init`).
- Storage: one versitygw v1.11.0 S3 server (posix backend on a Docker
  volume) on the clusters' Docker network.
- kbo: image built from the tree (`docker build`), chart defaults except
  `agents.resources.limits.memory: 2Gi`; Backups with `volumes.parallelism: 4`.
- Memory: cgroup v2 of each kbo container read inside the node every 2 s
  (`memory.peak`, and `anon` of `memory.stat`; `peak` includes page cache,
  `anon` is what the process holds). Short-lived small volume agents are
  missed by the sampler.
- API load: `apiserver_request_total` of the API server before and after a
  run (all clients, including the kubelets and controllers), and
  `rest_client_requests_total` / `controller_runtime_reconcile_total` of
  the manager.

## Task A: scale

### Data

| Item | Amount |
|---|---|
| Namespaces | 300 generated (`sc-ns-*`), 309 in total |
| Objects per namespace | 4 ConfigMaps, 4 Secrets, 3 Services, 3 Deployments (0 replicas), 1 ServiceAccount, 2 Roles, 2 RoleBindings |
| Custom resources | 1 CRD, 2 000 instances (≈ 0.6 KB each) in 10 namespaces |
| Large object | one ConfigMap of 1 040 604 bytes |
| Objects exported | 8 760, 27 resource types |
| Small volumes | 60 local-path claims (3 StatefulSets × 20), 50 files of 2 KiB each |
| Many files | 1 claim, 1 501 502 files in 1 501 directories (5.8 GB allocated, 97.8 MB content) |
| Large files | 1 claim: 2 GiB random (not sparse), 2 GiB sparse (empty), 2 GiB sparse with 16 MiB data, 512 MiB of zeros; 6.98 GB apparent, 2.5 GB allocated |

### Results

| Run | Wall time | Datastore | Manifests | Volumes (all 62 done) | Stored | Backup object |
|---|---|---|---|---|---|---|
| full (v0.5.0) | 212 s | 4 s, 51 MB SQLite → 3.9 MB | 209 s, 1.55 MB | 83 s | 2.30 GB | 37.7 KB (19.4 KB compact) |
| incremental, no changes (v0.5.0) | 191 s | 3 s | ≈ 185 s | 64 s | 84 MB | 40.6 KB |
| incremental after changes (v0.5.0) | 212 s | 5 s | 205 s | 29 s | 2.23 GB | 41.1 KB |
| full, `mode: Never` (with the manifest change) | 141 s | 4 s | 134 s (next to the volume copies) | 88 s | 2.30 GB | 37.7 KB |
| restore of the incremental backup, all `sc-*` namespaces (v0.5.0) | 405 s | – | pre-volumes 8 s, post-volumes ≈ 165 s (8 072 created, 305 skipped) | 230 s | – | Restore 20.1 KB |

Changes before the incremental run: 50 ConfigMaps patched; in the
many-files claim 1 000 files appended to, 10 000 files added, one
directory of 1 000 files removed; 1 MiB rewritten inside the 2 GiB random
file; one file in each of three small claims.

Per volume:

| Volume | Full | Incremental, no changes | Incremental after changes | Restore (chain of 3) |
|---|---|---|---|---|
| many files (1.5 M) | 79–87 s, 120.9 MB stored, agent 74–90 MiB anon | 28 s, 78.9 MB stored (the file index) | 28 s, 11 002 entries, 79.2 MB stored, agent 95 MiB anon | 230 s, agent 63 MiB anon |
| large files (7 GB apparent) | 23–27 s, 2.16 GB stored, agent 36 MiB anon | 4 s, 490 B stored | 20 s, 2.15 GB stored (the changed 2 GiB file again, whole) | 28 s, sparse files restored sparse (2.0 GB allocated) |
| 60 small | 3–10 s each including scheduling | | | 7–21 s each |

Other processes (maximum during a run):

| Process | Memory |
|---|---|
| manager | 25–27 MiB anon (RSS 58–69 MB), goroutines 199 before and after every run |
| gateway | 95–154 MiB anon, 193 MiB peak with page cache (limit 1 GiB) |
| manifest agent | 58–65 MiB anon for 8 760 objects; 73 MiB with the manifest change; 105 MiB anon for 50 262 objects (40 000 ConfigMaps of 2 KB in 4 namespaces), 15 s |
| manifests-restore agent | 33 MiB (pre-volumes), 48 MiB (post-volumes) |
| volume restore agent | 63 MiB anon (1.5 M files) |

API server and operator, per run:

| Run | API LIST | API GET | API POST | Manager reconciles (Backup) | Manager GET | Status PUT 200 / 409 | Create 409 |
|---|---|---|---|---|---|---|---|
| full | 6 455 | – | – | 198 | 2 576 | 170 / 55 | 71 |
| incremental, no changes | 6 262 | 2 405 | 658 | 213 | 2 221 | 155 / 45 | 67 |
| incremental after changes | 6 382 | 2 566 | 663 | 247 | 2 439 | 172 / 51 | 66 |
| full (`Never`, manifest change) | 3 338 | 2 093 | 664 | 126 | 1 911 | 118 / 34 | 75 |
| restore | 1 199 | 4 554 | 13 763 | 263 (Restore) | 2 224 | 267 / 53 | 69 |

No hot loop: about one reconcile per second per running Backup, none
after the run ends; the manager's goroutines and memory return to the
same values.

### Manifest export before and after the change

Manifests only, the same 309 namespaces and 8 760 objects, restored
cluster:

| | Wall time | API LIST calls | Agent memory (anon) |
|---|---|---|---|
| v0.5.0 (every resource in every namespace) | 222 s | 5 439 | 61 MiB |
| commit `9c33c9c` (one cluster-wide pass, then only occupied namespaces) | 75 s | 2 604 | 73 MiB |

The two archives hold the same entries except the Helm release Secret the
upgrade between the runs created. The cost of the old export is about
40 ms per list call on k3s with SQLite, below the agent's client limit
of 50 requests per second.

### Status size

Status updates of a Backup with generated items, sent to k3s with
embedded etcd (default `--max-request-bytes` 1.5 MiB):

| Items | Message per item | Pods with failed hooks (2 KiB per hook) | Status | Result |
|---|---|---|---|---|
| 1 000 | none | 0 | 438 KB | stored |
| 5 000 | none | 0 | 2.3 MB | refused (`trying to send message larger than max`) |
| 8 000 | none | 0 | 3.7 MB | refused (`Request entity too large: limit is 3145728`) |
| 500 | 1 KiB | 0 | 737 KB | stored |
| 1 000 | 1 KiB | 0 | 1.47 MB | stored |
| 1 200 | 1 KiB | 0 | 1.80 MB | refused (`etcdserver: request is too large`) |
| 300 | 1 KiB | 300 | 1.83 MB | refused |

The 62-volume Backup of the scale test is 19–21 KB (compact JSON);
about 440 bytes per volume item with long names and every field set,
1.47 KB with a 1 KiB message. In v0.5.0 a refused update makes the
reconciler retry for ever and the Backup stays `InProgress`. With the
fix a Backup of 5 000 claims (4 000 of them unbound and skipped at
once, 1 165 bound) on the etcd cluster failed at once with `the run
selects 5000 volumes: …`; v0.5.0 stored that plan (1.1 MB) and started
copying.

## Task B: soak

Released v0.5.0 image (the fixes above were not deployed to the soak
cluster).

Setup: BackupSchedule `*/1 * * * *`, `fullEvery: 5`, retention
`keepLast: 3, keepFailed: 2`, template with the datastore, all manifests
and the volumes of namespace `soak` with `incremental.mode: Auto`. The
volume (local-path) holds 2 000 files of 4 KiB and a 50 MiB file; a
writer appends to a log, rewrites one of 300 files of 64 KiB every 5 s,
deletes one every 35 s and rewrites 1 MiB inside the 50 MiB file every
150 s. Every 60 s a sampler stored the manager's metrics (through the
API server's service proxy), the Backup objects, counts of Jobs, pods,
claims, Secrets and Events, and `kubectl top` of the kbo pods.

Window: 13:10:00 to 15:41:20 UTC (2 h 31 min), 151 scheduled runs, 152
samples, no interruption. (A pause of the test driver happened later,
during the checks after the window.)

| Check | Result |
|---|---|
| Runs | 151, all `Completed`; a run takes 15–20 s (`kbo_backup_last_success_duration_seconds` 17 s at the end) |
| Stored per run | full copy ≈ 79 MiB, incremental ≈ 4.6 MiB (mostly the datastore snapshot), 54.6 MiB when the 50 MiB file changed |
| Backup objects | 3 to 7 `Completed` plus the run in progress; never more than 7 = `keepLast + fullEvery - 1` |
| Chains | full, then incremental at depth 1–4, then full again; retention deleted each old chain whole when the next full copy's chain covered `keepLast` |
| `keepFailed` | after the window the template's timeout was set to 2 s: of 5 failed runs 2 were kept, failed runs left no data in the bucket |
| Bucket against objects | 6 backup directories for 6 `Completed` Backups, every one with its index; no directory without an object, none without an index, no pending multipart upload, no probe left over |
| Leftovers in the cluster | no kbo Job after a run; claims 1, Secrets 10 and pods constant over all samples; no VolumeSnapshot |
| Manager | goroutines 199–201; RSS 56.3 MiB at start, 62–65 MiB from minute 30 to the end (max 65.0); heap in use 10–17.6 MiB; open fds 10 |
| Gateway | `kubectl top` averages per 15 min: 58, 64, 70, 69, 65, 77, 67, 71, 75, 75, 64 MiB (no steady growth); no restart |
| Reconciles | Backup 24.7/min, BackupSchedule 12.3/min, BackupStorage 1.4/min, constant over the window |
| Manager API calls | GET 78.5/min, PUT 40.5/min, POST 8.6/min, DELETE 3.9/min; 409 on PUT 4.1/min, on POST 2.5/min (finding 6) |
| Status and Events | the schedule's object 3 480–3 570 bytes, the largest Backup 2 069 bytes; Events level off at 1 380–1 494 (one-hour TTL); 57 `Warning DeletionWaits` in the last hour (finding 7) |
| Alerts | the chart's rules (`make alert-test` rendering) replayed with promtool over all recorded `kbo_*` series at 1-minute steps: no alert at 30, 60, 90 and 151 minutes; the age of the newest success stayed below 240 s at every step |
| Restore | the newest backup (full) and the one before it (incremental, depth 4, a chain of 5 copies) restored into new namespaces: 2 280 and 2 281 files, SHA-256 of every file equal to `kbo storage download` of the same backup; `kbo storage verify` of both passed |

## Findings

| # | Severity | Finding | State |
|---|---|---|---|
| 1 | Medium | A Backup status larger than etcd stores (about 3 500 volumes with long names; 1 200 volumes failing with 1 KiB messages; 300 pods whose hooks fail with long output) is refused by the API server and v0.5.0 retries the update for ever, the Backup stuck `InProgress`. | Fixed: `19a47a7`, `a7ff81d` (messages cut to 128 bytes above 1.25 MiB; a plan without room fails at once) |
| 2 | Medium (performance) | The manifest export lists every resource in every namespace: 5 439–6 455 list calls and 205–222 s for 309 namespaces, the longest part of every backup; it grows with namespaces × resource types in use anywhere. | Fixed: `9c33c9c` (2 604 calls, 75 s) |
| 3 | Low | The manifest agent holds the rendered objects of one resource in one namespace (to sort them) and the whole object index: 61–73 MiB for 8 760 objects, 105 MiB for 50 262. By extrapolation the default 1 GiB limit is reached at a few hundred thousand objects of about 2 KB in one namespace, or a few million objects in total. | Not fixed; not reached in the test |
| 4 | Low (design) | Every volume copy, also an incremental one without changes, stores the file index of the whole tree: 79 MB per copy for 1.5 M files, two thirds of the full copy (121 MB). | Not fixed; a format change |
| 5 | Info (design) | A changed file is stored whole: 1 MiB changed in a 2 GiB file stores 2.15 GB again. | As documented |
| 6 | Low | About one in four status updates of a running Backup conflicts (409) and nearly every Job is created twice (409 AlreadyExists): reconciles triggered by Job events read the Backup from the cache before the previous status update arrived. Harmless (idempotent names), about 2 extra calls per volume. | Not fixed |
| 7 | Low | Retention deleting a chain emitted a `Warning` Event `DeletionWaits` for each older Backup waiting for the next: 42 routine warnings in the first 32 soak minutes. | Fixed: `25c4c58` (`Normal` when every dependent is being deleted too) |
| 8 | Info | Restoring 8 072 objects took about 165 s in the post-volumes stage (13 763 POST calls in the cluster, the agent's 50 requests per second); the 1.5 M-file volume took 230 s from a chain of three copies. | – |
| 9 | Info | Sparse files are archived as their apparent size (7 GB read for 2.5 GB allocated) but restored sparse (2.0 GB allocated after the restore; the 512 MiB file of zeros became sparse). | – |

Not tested: block volumes, CSI snapshots at scale, NFS and PVC
storages at scale, more than one replica of the manager, clusters with
more than one control-plane node, a real etcd datastore at scale (the
scale cluster uses SQLite), network faults and storage outages during
a run, the 1 GiB memory limit of the manifest agent (finding 3 is an
extrapolation).
