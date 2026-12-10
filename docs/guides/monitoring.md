# Monitoring

Use this guide to be told when backups stop protecting the cluster:
when a scheduled backup fails, when the newest good backup gets too
old, when a storage cannot be reached. It shows how Prometheus scrapes
kbo's metrics, what each metric and alert means and what to do when an
alert fires, which Events and conditions to watch, and how to check the
same with `kubectl` alone. The chart values are listed in
[configuration.md](../configuration.md#helm-chart-values), the metrics
in [configuration.md](../configuration.md#metrics).

## Before you begin

- kbo is installed with the chart, release `kbo` in `kbo-system`, or
  with `kbo.yaml`, the chart rendered with its defaults.
  `metrics.enabled` is on by default: the manager serves metrics on
  port 8080 through the Service `kbo-metrics`, port `metrics`.
- A Prometheus that can reach the operator namespace. For the
  ServiceMonitor and the alert rules of the chart it needs the
  `monitoring.coreos.com/v1` CustomResourceDefinitions; without them,
  use a plain scrape configuration and rules file.
- `kubectl` access to `kbo-system`.

## Scrape the metrics

1. Look at the endpoint once, through the API server:

   ```bash
   kubectl get --raw /api/v1/namespaces/kbo-system/services/kbo-metrics:metrics/proxy/metrics | grep '^kbo_'
   ```

   ```text
   kbo_backup_last_success_duration_seconds{schedule="nightly",storage="s3"} 17
   kbo_backup_last_success_size_bytes{schedule="nightly",storage="s3"} 4.823449e+06
   kbo_backup_last_success_timestamp_seconds{schedule="nightly",storage="s3"} 1.796857217e+09
   kbo_backups{phase="Completed",storage="s3"} 14
   kbo_schedule_last_backup_failed{schedule="nightly"} 0
   kbo_schedule_next_run_timestamp_seconds{schedule="nightly"} 1.7969436e+09
   kbo_schedule_suspended{schedule="nightly"} 0
   kbo_storage_backups{storage="s3"} 14
   kbo_storage_ready{storage="s3",type="S3"} 1
   ```

   The endpoint is plain HTTP without authentication. The rest of it
   is the controller runtime's own metrics.

2. Scrape it. **With a ServiceMonitor**, let the chart create one, with
   the labels your Prometheus selects ServiceMonitors by:

   ```yaml
   # kbo-monitoring.yaml
   serviceMonitor:
     enabled: true
     labels:
       prometheus: main
     interval: 1m
   ```

   ```bash
   helm upgrade kbo oci://ghcr.io/shavell/charts/kbo --version 0.6.0 -n kbo-system \
     --reset-then-reuse-values -f kbo-monitoring.yaml
   kubectl -n kbo-system get servicemonitor kbo
   ```

   `--reset-then-reuse-values` needs Helm 3.14 or newer
   ([deployment.md](../deployment.md#upgrades)). Without the
   CustomResourceDefinition the upgrade fails, and changes nothing,
   with
   `no matches for kind "ServiceMonitor" in version "monitoring.coreos.com/v1"`.

   **With a plain scrape configuration**, keep the endpoints of the
   Service:

   ```yaml
   scrape_configs:
     - job_name: kbo
       kubernetes_sd_configs:
         - role: endpoints
           namespaces:
             names: [kbo-system]
       relabel_configs:
         - source_labels: [__meta_kubernetes_service_name, __meta_kubernetes_endpoint_port_name]
           regex: kbo-metrics;metrics
           action: keep
         - source_labels: [__meta_kubernetes_pod_name]
           target_label: pod
   ```

   Both scrape every manager pod. Only the replica that holds the lease
   `kbo-manager` serves the `kbo_*` metrics; a standby serves the
   runtime's metrics with `leader_election_master_status` 0. So scrape
   the pods, not the Service address, when `replicaCount` is above 1.

3. Check in Prometheus that the target is up and that
   `kbo_storage_ready` has one series per BackupStorage.

## Turn on the alerts

1. Add the rule values to `kbo-monitoring.yaml`:

   ```yaml
   prometheusRule:
     enabled: true
     labels:
       prometheus: main
     severity: warning
     maxBackupAgeSeconds: 93600
   ```

   - `labels`: those your Prometheus selects rules by.
   - `severity`: the `severity` label of every alert.
   - `maxBackupAgeSeconds`: how old a schedule's newest completed
     backup may be; the default, 26 hours, suits a daily schedule. Set
     it to your longest interval plus a margin: a weekly schedule
     otherwise alerts a day after each run.

2. Apply it with the same `helm upgrade` as above, then:

   ```bash
   kubectl -n kbo-system get prometheusrule kbo
   ```

   Without the CustomResourceDefinitions, render the rules into a
   rules file for Prometheus instead:

   ```bash
   helm template kbo oci://ghcr.io/shavell/charts/kbo --version 0.6.0 --kube-version 1.35.0 \
     --set prometheusRule.enabled=true --show-only templates/prometheusrule.yaml |
     python3 -c 'import sys, yaml; d = yaml.safe_load(sys.stdin); yaml.safe_dump({"groups": d["spec"]["groups"]}, sys.stdout)' \
     >kbo-rules.yaml
   ```

3. Check that Prometheus loaded the group `kbo` with four rules. The
   chart's own unit tests of the rules run with `make alert-test`.

## Metrics

The manager computes these from the objects at every scrape, so they
are right after a restart too. A series exists only for objects that
exist: without any Restore there is no `kbo_restores`, and a phase no
Backup is in has no `kbo_backups` series. A list that fails leaves its
metrics out of that scrape.

| Metric | Labels | Meaning |
|---|---|---|
| `kbo_storage_ready` | `storage`, `type` | 1 when the BackupStorage is `Ready` (its gateway answered the last probe), 0 otherwise; `type` is `S3`, `NFS` or `PVC` |
| `kbo_storage_backups` | `storage` | Restorable backups found in the storage at its last import scan (`syncPeriod`, default `10m`), so it lags behind `kbo_backups` |
| `kbo_backups` | `storage`, `phase` | Backup objects by phase: `Pending`, `InProgress`, `Completed`, `PartiallyFailed`, `Failed`, `Deleting` |
| `kbo_backup_last_success_timestamp_seconds` | `storage`, `schedule` | Completion time (Unix seconds) of the newest `Completed` Backup; `schedule=""` for Backups without a schedule label: made by hand or imported |
| `kbo_backup_last_success_size_bytes` | `storage`, `schedule` | Stored size of that Backup |
| `kbo_backup_last_success_duration_seconds` | `storage`, `schedule` | Its run time, from start to completion |
| `kbo_schedule_last_backup_failed` | `schedule` | 1 when the newest finished Backup labelled with the schedule is `Failed` or `PartiallyFailed`, 0 when it is `Completed`; no series before the first run ends |
| `kbo_schedule_suspended` | `schedule` | 1 when the BackupSchedule is suspended; one series per BackupSchedule |
| `kbo_schedule_next_run_timestamp_seconds` | `schedule` | Time of the next run; no series while the schedule is suspended or invalid |
| `kbo_restores` | `phase` | Restore objects by phase |

`kbo_backup_last_success_*` and `kbo_schedule_last_backup_failed`
follow the label `kbo.kubebench.io/schedule` of the Backups: they stay
after the BackupSchedule is deleted, as long as its Backups do. A
`PartiallyFailed` Backup never counts as a success.

Of the controller runtime's metrics these help most; the controllers
are `backup`, `backupschedule`, `backupstorage` and `restore`:

| Metric | Watch for |
|---|---|
| `controller_runtime_reconcile_errors_total{controller=…}` | A steady rate: the API server or a gateway refuses the operator |
| `workqueue_depth{name=…}` | A queue that keeps growing |
| `leader_election_master_status{name="kbo-manager"}` | 1 on exactly one pod |
| `process_resident_memory_bytes`, `go_goroutines` | Growth over days |

## Alerts

The chart's group `kbo` has four alerts. Each has a runbook below:
what it means, what usually causes it, what to check and how to fix
it. [Troubleshooting](../troubleshooting.md) has more on each message.

### KboBackupFailed

```promql
kbo_schedule_last_backup_failed == 1
```

Fires after 5 minutes: "The last backup of schedule `<schedule>`
failed".

**Meaning.** The newest finished Backup of the schedule, by completion
time, is `Failed` (nothing usable stored) or `PartiallyFailed`
(restorable, but a part or claim is missing). The alert ends when a
newer run completes.

**Likely causes**, by the Backup's message:

- `gave up after 6h0m0s: BackupStorage s3 is not ready: …`: the
  storage was not ready for the whole `timeout`; see
  [KboStorageUnavailable](#kbostorageunavailable).
- `BackupStorage s3 is read-only`, `… is being deleted`.
- `datastore: …`, `manifests: …`, `volumes: 1 of 3 failed`: a part or
  a claim failed; a pre-backup hook that fails fails the claims of its
  pod.
- `a backup named <backup> already exists in the storage; nothing was written`:
  another cluster writes to the same prefix.
- `the storage could not be reached before the run's timeout: …`.

**Check.**

```bash
kubectl get backups -l kbo.kubebench.io/schedule=nightly --sort-by=.status.startTime -o wide
kubectl describe backup nightly-20261209230000     # Events: Failed, PartiallyFailed, HookFailed, SnapshotUnavailable
kubectl get backup nightly-20261209230000 \
  -o jsonpath='{range .status.volumes.items[*]}{.namespace}/{.name} {.phase} {.message}{"\n"}{end}'
kubectl get jobs -A -l kbo.kubebench.io/backup=nightly-20261209230000
```

The Jobs of failed agents stay for a day;
`kubectl logs job/<job> -n <namespace>` says more.

**Fix.** Remove the cause, then wait for the next run or take a
one-off Backup with the template's spec. Until then the newest
`Completed` backup is your recovery point.

### KboBackupTooOld

```promql
(time() - max by (schedule) (kbo_backup_last_success_timestamp_seconds{schedule!=""})) > 93600
unless on (schedule) kbo_schedule_suspended == 1
```

Fires after 10 minutes: "Schedule `<schedule>` has no completed backup
for `<duration>`". `93600` is `prometheusRule.maxBackupAgeSeconds`.

**Meaning.** The newest `Completed` Backup of a schedule that is not
suspended is older than the threshold. Unlike `KboBackupFailed`, it
also fires when runs do not happen at all.

**Likely causes.**

- Runs fail or partially fail (`KboBackupFailed` fires too).
- Runs are skipped: `SkippedRun` Events (the previous run still runs,
  `concurrencyPolicy: Forbid`) or `MissedRun` Events
  (`startingDeadlineSeconds` passed).
- Runs wait in `Pending` for a storage that is not ready.
- The schedule runs less often than the threshold.
- The schedule was deleted and its Backups are still there: their
  label keeps the series alive, and nothing suspends it.

**Check.**

```bash
kubectl get backupschedule nightly -o wide
kubectl describe backupschedule nightly            # Ready condition; Events SkippedRun, MissedRun
kubectl get backups -l kbo.kubebench.io/schedule=nightly --sort-by=.status.startTime -o wide
```

**Fix.** Make the runs complete (see the causes above); keep the
template's `timeout` below the interval; raise `maxBackupAgeSeconds`
for long intervals. For a deleted schedule, delete its Backups, or keep
them as one-off backups by removing the label:

```bash
kubectl label backups -l kbo.kubebench.io/schedule=nightly kbo.kubebench.io/schedule-
```

### KboScheduleNeverSucceeded

```promql
kbo_schedule_suspended == 0
unless on (schedule) kbo_backup_last_success_timestamp_seconds
```

Fires after `maxBackupAgeSeconds` (`93600s`): "Schedule `<schedule>`
has never completed a backup".

**Meaning.** A schedule that is not suspended has no `Completed`
Backup among its Backup objects, and has had none for the threshold.

**Likely causes.**

- Every run failed.
- The schedule never runs: its `Ready` condition is `False` with
  reason `InvalidSchedule`, for example
  `time zone "Europe/Atlantis": unknown time zone Europe/Atlantis`.
  The API server checks only the length of `schedule` and
  `timeZone`; the operator finds the mistake.
- Its first run is later than the threshold (`@monthly`).
- After a [rebuild](disaster-recovery.md#whole-cluster-lost): imported
  Backups carry no schedule label, so a restored schedule counts from
  its own first run.

**Check.**

```bash
kubectl get backupschedule nightly -o jsonpath='{.status.conditions}{"\n"}'
kubectl get backups -l kbo.kubebench.io/schedule=nightly -o wide
```

**Fix.** Correct `schedule` (five cron fields or a descriptor) or
`timeZone` (an IANA name); fix the runs as for `KboBackupFailed`.

### KboStorageUnavailable

```promql
kbo_storage_ready == 0
```

Fires after 15 minutes: "BackupStorage `<storage>` is not ready".

**Meaning.** The storage is `Pending` or `Unavailable`. New Backups to
it wait in `Pending` with `BackupStorage s3 is not ready: …` and fail
after their `timeout`; Restores from it wait; no backups are imported.

**Likely causes**, by the reason of the `Ready` condition:

| Reason | Message |
|---|---|
| `SecretNotFound` | `Secret kbo-system/<secret> with the S3 credentials does not exist` (or the encryption keys, the CA bundle) |
| `SecretInvalid` | `Secret kbo-system/<secret> has no key "accessKeyId"`; age keys that cannot be used |
| `ClaimNotFound` | `PersistentVolumeClaim kbo-system/<claim> does not exist` |
| `GatewayNotReady` | `The storage gateway is starting`, `… is being created`, `… does not start: <reason>` |
| `StorageUnavailable` | `The storage cannot be used: <probe error>` |

The gateway probes the storage every minute; a gateway whose probe
fails is not ready. When that happens from the gateway's start (wrong
credentials, a missing bucket), the operator cannot ask it, and the
message stays `The storage gateway is starting`: the cause is then in
the gateway's log as `storage probe failed`.

**Check.**

```bash
kubectl get backupstorage s3 -o wide
kubectl get backupstorage s3 -o jsonpath='{.status.conditions[?(@.type=="Ready")]}{"\n"}'
kubectl -n kbo-system get pods -l kbo.kubebench.io/storage=s3
kubectl -n kbo-system logs deploy/kbo-gateway-s3 | grep 'storage probe failed' | tail -1
kubectl -n kbo-system describe pod -l kbo.kubebench.io/storage=s3
```

The log line names the cause, for example wrong credentials:

```text
{"time":"…","level":"WARN","msg":"storage probe failed","error":"write: storage access denied: … (SignatureDoesNotMatch)"}
```

**Fix.** Create or correct the Secret in `kbo-system` (the gateway
restarts with it), the bucket, the endpoint, the NFS export's options
or permissions; see
[troubleshooting.md](../troubleshooting.md#storages). The alert ends
when the storage is `Ready`, which records a `Ready` Event.

## Useful queries

```promql
# Age of the newest completed backup per schedule: the recovery point you have now
time() - max by (schedule) (kbo_backup_last_success_timestamp_seconds{schedule!=""})

# Schedules whose newest finished run failed or partially failed
kbo_schedule_last_backup_failed == 1

# Schedules that are not suspended and will not run (InvalidSchedule)
kbo_schedule_suspended == 0 unless on (schedule) kbo_schedule_next_run_timestamp_seconds

# Suspended schedules
kbo_schedule_suspended == 1

# Run time of the newest completed backup per schedule, to compare with the interval
kbo_backup_last_success_duration_seconds{schedule!=""}

# Stored size of the newest completed backup per schedule
kbo_backup_last_success_size_bytes{schedule!=""}

# Backups waiting for their storage
kbo_backups{phase="Pending"} > 0

# Failed or partially failed Backup objects per storage
sum by (storage) (kbo_backups{phase=~"Failed|PartiallyFailed"})

# Restores that did not complete
kbo_restores{phase=~"Failed|PartiallyFailed"}

# Backups found in each storage at its last scan
kbo_storage_backups

# No kbo metrics at all: the manager is down or not scraped
absent(kbo_storage_ready)

# Reconcile errors per controller
sum by (controller) (rate(controller_runtime_reconcile_errors_total{controller=~"backup|backupschedule|backupstorage|restore"}[15m]))
```

When the manager is down, every `kbo_*` series disappears and the
chart's alerts resolve. These rules cover that and two other gaps; put
the group into a rules file, or under `spec.groups` of a
PrometheusRule of your own:

```yaml
groups:
  - name: kbo-extra
    rules:
      - alert: KboMetricsMissing
        expr: absent(kbo_storage_ready)
        for: 15m
        labels:
          severity: warning
        annotations:
          summary: "No kbo metrics: the manager is down, not scraped, or no BackupStorage exists"
      - alert: KboScheduleCannotRun
        expr: kbo_schedule_suspended == 0 unless on (schedule) kbo_schedule_next_run_timestamp_seconds
        for: 15m
        labels:
          severity: warning
        annotations:
          summary: "Schedule {{ $labels.schedule }} has no next run; see its Ready condition"
      - alert: KboBackupsPending
        expr: kbo_backups{phase="Pending"} > 0
        for: 30m
        labels:
          severity: warning
        annotations:
          summary: "{{ $value }} backups to storage {{ $labels.storage }} wait for it"
```

## Events and conditions

kbo's kinds are cluster-scoped, so their Events are in the namespace
`default`. `kubectl describe` shows them with the object; all warnings:

```bash
kubectl get events -n default --field-selector involvedObject.apiVersion=kbo.kubebench.io/v1alpha1,type=Warning
```

Events last as long as the API server keeps them (one hour by
default); the status and the metrics stay.

| Kind | Reason | Type | When |
|---|---|---|---|
| BackupStorage | `Ready` | Normal | The storage became ready |
| BackupStorage | `SecretNotFound`, `SecretInvalid`, `ClaimNotFound`, `GatewayNotReady`, `StorageUnavailable` | Warning | A ready storage stopped being ready; a storage that never was ready records none |
| BackupStorage | `Imported`, `ImportFailed` | Normal, Warning | The scan imported a backup, or could not |
| Backup | `Started`, `Completed` | Normal | The run started, or completed with its size |
| Backup | `PartiallyFailed`, `Failed` | Warning | The run ended so, with its message |
| Backup | `HookFailed`, `SnapshotUnavailable` | Warning | A hook failed; a claim is read live instead of from a snapshot |
| Backup | `Expired` | Normal | Its `ttl` passed |
| Backup | `DeletionWaits` | Normal or Warning | Its deletion waits for Backups whose incremental copies are based on it |
| BackupSchedule | `Created`, `Pruned` | Normal | A run was created; retention deleted a Backup |
| BackupSchedule | `SkippedRun`, `MissedRun` | Warning | A run was skipped (one still runs) or missed (`startingDeadlineSeconds`) |
| Restore | `Started`, `Completed` | Normal | The restore started or completed |
| Restore | `PartiallyFailed`, `Failed` | Warning | The restore ended so, with its message |

Conditions:

| Kind | Condition | Reasons |
|---|---|---|
| BackupStorage | `Ready` | `Ready` (True); `SecretNotFound`, `SecretInvalid`, `ClaimNotFound`, `GatewayNotReady`, `StorageUnavailable` (False) |
| BackupSchedule | `Ready` | `Scheduled`, `Suspended` (True); `InvalidSchedule` (False) |
| Backup, Restore | `Complete` | `Completed` (True); `InProgress`, `PartiallyFailed`, `Failed` (False) |
| Backup, Restore | `Failed` | `PartiallyFailed`, `Failed` (True, with the message); `InProgress`, `Completed` (False) |

`kubectl wait --for=condition=Complete` therefore returns only for
`Completed`; a `PartiallyFailed` run sets `Failed`.

## Checks without Prometheus

```bash
kubectl get kbb,kbs,kbst -o wide
```

```text
NAME                                             STORAGE   PHASE             SIZE      STARTED   EXPIRES   AGE   ETCD        MANIFESTS   VOLUMES           MESSAGE
backup.kbo.kubebench.io/nightly-20261208230000   s3        Completed         4.6 MiB   34h                 34h   Completed   Completed   Completed
backup.kbo.kubebench.io/nightly-20261209230000   s3        PartiallyFailed   4.1 MiB   10h                 10h   Completed   Completed   PartiallyFailed   volumes: 1 of 3 failed

NAME                                      SCHEDULE    SUSPEND   LAST BACKUP              LAST PHASE        LAST SUCCESS   NEXT                   AGE
backupschedule.kbo.kubebench.io/nightly   0 2 * * *             nightly-20261209230000   PartiallyFailed   34h            2026-12-10T23:00:00Z   40d

NAME                                TYPE   TARGET                             PHASE   ENCRYPTED   BACKUPS   AGE   MESSAGE
backupstorage.kbo.kubebench.io/s3   S3     s3://backups/clusters/production   Ready   true        2         40d
```

- Backups: `PHASE` and `MESSAGE`, and the phase of each part.
- Schedules: `LAST PHASE` is `Completed`, `LAST SUCCESS` is younger
  than the interval, `NEXT` is set (empty when suspended or invalid).
- Storages: `PHASE` is `Ready`; otherwise `MESSAGE` says why.
- `kubectl get kbo -o wide` adds the Restores.

For a cron job outside the cluster, this prints the schedules that are
not suspended and have no completed backup younger than 26 hours,
including those that never had one:

```bash
kubectl get backupschedules -o json | jq -r --argjson max 93600 '
  .items[] | select(.spec.suspend != true)
  | select((.status.lastSuccessfulTime // "1970-01-01T00:00:00Z" | fromdate) < (now - $max))
  | .metadata.name'
```

## Verify

- Prometheus shows the kbo target up, and `kbo_storage_ready` is 1 for
  every storage.
- The group `kbo` is loaded with `KboBackupFailed`, `KboBackupTooOld`,
  `KboScheduleNeverSucceeded` and `KboStorageUnavailable`, and none
  fires.
- An alert reaches you. A storage whose Secret does not exist is not
  ready at once, and `KboStorageUnavailable` fires 15 minutes later:

  ```yaml
  apiVersion: kbo.kubebench.io/v1alpha1
  kind: BackupStorage
  metadata:
    name: alert-test
  spec:
    readOnly: true
    syncPeriod: 0s
    s3:
      endpoint: https://s3.example.com
      bucket: alert-test
      credentialsSecretRef:
        name: alert-test-missing
  ```

  ```bash
  kubectl apply -f alert-test.yaml
  kubectl get backupstorage alert-test -o wide
  # alert-test   S3   s3://alert-test   Unavailable   …   Secret kbo-system/alert-test-missing with the S3 credentials does not exist
  kubectl delete backupstorage alert-test       # after the alert arrived
  ```

## Limits and pitfalls

- **When the manager is down, kbo's metrics are gone** and the chart's
  alerts resolve or never fire. Add `KboMetricsMissing` above, or an
  alert on the target's `up`.
- Only the leader serves `kbo_*`. A scrape of the Service address with
  two replicas reaches the standby half of the time.
- The chart's alerts watch schedules and storages. Backups made by
  hand and restores raise none; use the queries above.
- One `maxBackupAgeSeconds` for every schedule: long intervals need a
  larger value, or rules of your own per schedule.
- A deleted schedule whose Backups remain keeps its series:
  `KboBackupTooOld` fires once its newest backup is older than the
  threshold, and `KboBackupFailed` stays if its last run failed.
- `PartiallyFailed` counts as failed for `KboBackupFailed` and never
  as a success for the age alerts, although the backup is restorable.
- `kbo_storage_backups` changes only at the import scan.
- A storage that never was ready records no Warning Event; watch the
  alert or the phase.
- An invalid schedule is accepted by the API server and only shows in
  its `Ready` condition and in the missing next run; the chart alerts
  on it only after `maxBackupAgeSeconds`.
- The metrics endpoint has no authentication and names every storage
  and schedule; keep it inside the cluster network.

## Related

- [Disaster recovery](disaster-recovery.md): what to do when the
  backups you monitor are needed.
- [Schedules and retention](schedules-and-retention.md): `SkippedRun`,
  `MissedRun` and runs that overlap.
- [Encryption](encryption.md): `SecretInvalid` after a bad key Secret.
- [Troubleshooting](../troubleshooting.md): every message and its fix.
- [Metrics](../configuration.md#metrics) and
  [chart values](../configuration.md#helm-chart-values) in
  configuration.md;
  [FAQ](../faq.md#how-do-i-get-told-when-backups-fail).
