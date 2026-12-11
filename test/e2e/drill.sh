#!/usr/bin/env bash
# Disaster-recovery drill of a real application on throwaway k3d clusters,
# with an S3-compatible server in a container and an encrypted storage:
#
#   1. cluster "a" (1 server, 2 agents): PostgreSQL with freeze/thaw backup
#      hooks and a writer Job that inserts a row every 100 ms, a file
#      writer on a second claim, and ConfigMaps, Secrets, Services, an
#      Ingress, RBAC objects, a CRD and custom resources
#      (test/e2e/drill-workload.yaml, test/e2e/drill-writer.yaml);
#   2. a BackupSchedule every minute (incremental mode Auto, fullEvery 3,
#      keepLast 4) runs DRILL_RUNS times (default 8) while the writers run;
#      each run's copy types and sizes are printed;
#   3. the writers stop and one more run takes the final backup, an
#      incremental one; the database's rows and the files' checksums are
#      recorded;
#   4. cluster "a" is deleted. Cluster "b" gets kbo and the same storage
#      with the same key, imports the backups and restores both namespaces
#      from the final backup (clusterResources All): PostgreSQL passes
#      amcheck and holds exactly the final rows, the files are identical,
#      every other object is back without its old identity, and the
#      workloads become ready; kbo's own schedule stays out of the
#      restore, and comes back only from a Restore that names its type;
#   5. an older backup of the series is restored into another namespace:
#      its database recovers, passes amcheck and holds exactly the rows the
#      final database has up to its newest one, written before its
#      pre-backup hook froze the table.
#
# Usage: test/e2e/drill.sh [--keep]     (--keep leaves the cluster and server running)
# Environment: KBO_E2E_PREFIX (default kbo-e2e-drill) prefixes every
# cluster, container, network and image; KBO_E2E_API_PORT pins the API
# server ports of the clusters to it and the next port; DRILL_RUNS.
# Needs: docker, k3d, kubectl, helm, go, jq, curl. The default kubeconfig is
# never used. Takes about 13 minutes.

set -Eeuo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
prefix="${KBO_E2E_PREFIX:-kbo-e2e-drill}"
network=$prefix
work="$(mktemp -d)"
keep=0
[[ "${1:-}" == "--keep" ]] && keep=1
image="${KBO_E2E_IMAGE:-$prefix:e2e}"
k3s_image="${K3S_IMAGE:-rancher/k3s:v1.35.5-k3s1}"
s3_image="${S3_IMAGE:-versity/versitygw:v1.11.0}"
# Single-platform copies of the workload images: "k3d image import" fails
# on multi-platform images of a containerd image store.
pg_image=$prefix-postgres:17
busybox_image=$prefix-busybox:1.37
runs="${DRILL_RUNS:-8}"
api_port="${KBO_E2E_API_PORT:-}"
access_key=kbodrillaccesskey0001
secret_key=kbodrillsecretkey00000000000000000000001
kc=""

log() { printf '\n=== %s (%ds)\n' "$*" "$SECONDS"; }
fail() { printf 'FAIL: %s\n' "$*" >&2; exit 1; }
k() { kubectl --kubeconfig "$kc" "$@"; }

cleanup() {
  local status=$?
  if ((status != 0)) && [[ -n "$kc" && -f "$kc" ]]; then
    log "diagnostics"
    k get kbo,jobs,pods -A -o wide 2>&1 | tail -60 || true
    k -n kbo-system logs deploy/kbo --tail=80 2>&1 || true
  fi
  if ((keep)); then
    echo "kept: clusters $prefix-a $prefix-b, server $prefix-s3, work directory $work"
  else
    k3d cluster delete "$prefix-a" "$prefix-b" >/dev/null 2>&1 || true
    docker rm -f "$prefix-s3" >/dev/null 2>&1 || true
    docker network rm "$network" >/dev/null 2>&1 || true
    docker rmi "$pg_image" "$busybox_image" >/dev/null 2>&1 || true
    rm -rf "$work"
  fi
  exit "$status"
}
trap cleanup EXIT

# wait_for <seconds> <command...>: retries the command every 3 seconds.
wait_for() {
  local deadline=$((SECONDS + $1)); shift
  until "$@" >/dev/null 2>&1; do
    ((SECONDS < deadline)) || { "$@" || true; return 1; }
    sleep 3
  done
}

phase() { k get "$1" "$2" -o jsonpath='{.status.phase}' 2>/dev/null; }
phase_is() { [[ "$(phase "$1" "$2")" == "$3" ]]; }

# finished <kind> <name> [seconds]: waits for a final phase and fails unless Completed.
finished() {
  local deadline=$((SECONDS + ${3:-600}))
  until [[ "$(phase "$1" "$2")" =~ ^(Completed|PartiallyFailed|Failed)$ ]]; do
    ((SECONDS < deadline)) || fail "$1 $2 did not finish"
    sleep 3
  done
  phase_is "$1" "$2" Completed || { k get "$1" "$2" -o yaml; fail "$1 $2 is $(phase "$1" "$2")"; }
}

# psql_in <namespace> <database> <sql>: one value per row, as the superuser.
psql_in() { k -n "$1" exec deploy/postgres -c postgres -- psql -U postgres -d "$2" -Atq -v ON_ERROR_STOP=1 -c "$3"; }

# db_state <namespace> [max id]: rows, highest id and seq, and a checksum of
# every row of ticks (up to the id) and of the ballast table.
db_state() {
  local where=""
  [[ -n "${2:-}" ]] && where="WHERE id <= $2"
  psql_in "$1" app "SELECT count(*), max(id), max(seq), md5(string_agg(id || ',' || seq || ',' || ts || ',' || pad, ';' ORDER BY id)) FROM ticks $where" | tr '|' ' '
  psql_in "$1" app "SELECT count(*), md5(string_agg(id || payload, ',' ORDER BY id)) FROM ballast" | tr '|' ' '
}

# db_check <namespace>: amcheck of every B-tree index, heap verification of
# both tables, and a write.
db_check() {
  psql_in "$1" app "CREATE EXTENSION IF NOT EXISTS amcheck" >/dev/null
  psql_in "$1" app "SELECT bt_index_check(c.oid, true) FROM pg_index i JOIN pg_class c ON c.oid = i.indexrelid JOIN pg_am am ON am.oid = c.relam WHERE am.amname = 'btree' AND c.relpersistence <> 't'" >/dev/null ||
    fail "amcheck found a corrupt index in $1"
  [[ "$(psql_in "$1" app "SELECT (SELECT count(*) FROM verify_heapam('ticks')) + (SELECT count(*) FROM verify_heapam('ballast'))")" == 0 ]] ||
    fail "verify_heapam found corruption in $1"
  psql_in "$1" app "CREATE TABLE after_restore (id int); INSERT INTO after_restore VALUES (1); DROP TABLE after_restore" >/dev/null ||
    fail "the database in $1 does not take writes"
}

# files_state <namespace>: every entry of the file writer's volume with
# type, mode, owner, size, link target and checksum.
files_state() {
  # shellcheck disable=SC2016 # expanded by the shell in the pod
  k -n "$1" exec deploy/writer -- sh -c '
    cd /data && find . | sort | while read -r p; do
      if [ -L "$p" ]; then echo "$p link $(stat -c "%u:%g" "$p") -> $(readlink "$p")"
      elif [ -d "$p" ]; then echo "$p dir $(stat -c "%a %u:%g" "$p")"
      else echo "$p file $(stat -c "%a %u:%g %s" "$p") $(sha256sum "$p" | cut -c1-64)"; fi
    done'
}

# objects <namespace...>: the objects of the drill apart from the workloads,
# without what the cluster assigns.
objects() {
  local ns
  for ns in "$@"; do
    k -n "$ns" get configmaps,secrets,services,ingresses,serviceaccounts,roles,rolebindings,widgets.drill.kbo.test,deployments,persistentvolumeclaims -o json |
      jq -S --arg ns "$ns" '[.items[]
        | select(.metadata.name != "kube-root-ca.crt")
        | select((.type // "") != "kubernetes.io/service-account-token")
        | {kind, name: .metadata.name, labels: ((.metadata.labels // {}) | del(."kbo.kubebench.io/restore")),
           data, stringData, rules, roleRef, subjects,
           spec: ((.spec // {}) | del(.clusterIP, .clusterIPs, .volumeName, .template.metadata.annotations."kubectl.kubernetes.io/restartedAt"))}]'
  done
  k get crd/widgets.drill.kbo.test clusterrole/drill-widget-reader clusterrolebinding/drill-widget-reader -o json |
    jq -S '[.items[] | {kind, name: .metadata.name, rules, roleRef, subjects, spec: (.spec // {} | del(.conversion))}]'
}

backups_of_schedule() { k get backups -l kbo.kubebench.io/schedule=drill -o jsonpath='{range .items[*]}{.metadata.name}{"\n"}{end}' | sort; }

# describe_backup <name>: one line per backup: phase, size, format and the
# type, depth and stored bytes of each volume copy.
describe_backup() {
  k get backup "$1" -o json | jq -r '
    def mib: (. // 0) / 1048576 * 10 | round / 10 | tostring + " MiB";
    [.metadata.name, .status.phase, ("total " + (.status.storedBytes | mib)), ("format " + (.status.formatVersion | tostring)),
     ("etcd " + (.status.etcd.storedBytes | mib)), ("manifests " + (.status.manifests.storedBytes | mib)),
     (.status.volumes.items[] | "\(.namespace)/\(.name) \(.type) depth \(.depth // 0) stored \(.storedBytes | mib) of \(.bytes | mib) saved \(.bytesSaved | mib)"),
     ("took " + (((.status.completionTime | fromdate) - (.status.startTime | fromdate)) | tostring) + "s")] | join(" | ")'
}

# pg_type <backup>: the copy type of pg/pg-data in the backup.
pg_type() { k get backup "$1" -o json | jq -r '.status.volumes.items[] | select(.namespace == "pg" and .name == "pg-data") | .type'; }

# run_schedule: lets the schedule start one backup, waits for it and
# prints its name.
run_schedule() {
  local before name deadline
  before="$(backups_of_schedule)"
  k patch backupschedule drill --type merge -p '{"spec":{"suspend":false}}' >/dev/null
  deadline=$((SECONDS + 150))
  until name="$(comm -13 <(echo "$before") <(backups_of_schedule) | tail -1)" && [[ -n "$name" ]]; do
    ((SECONDS < deadline)) || fail "the schedule started no backup"
    sleep 2
  done
  k patch backupschedule drill --type merge -p '{"spec":{"suspend":true}}' >/dev/null
  finished backup "$name" >&2
  echo "$name"
}

# cluster <name>: creates a cluster with two agents and installs the chart.
cluster() {
  local name=$1 port_args=()
  [[ -n "$api_port" ]] && port_args=(--api-port "127.0.0.1:$((api_port + $2))")
  k3d cluster create "$prefix-$name" --image "$k3s_image" --servers 1 --agents 2 --no-lb --network "$network" \
    "${port_args[@]}" --kubeconfig-update-default=false --kubeconfig-switch-context=false --wait --timeout 300s >/dev/null
  kc="$work/$name.kubeconfig"
  k3d kubeconfig get "$prefix-$name" >"$kc"
  chmod 600 "$kc"
  k3d image import "$image" "$pg_image" "$busybox_image" -c "$prefix-$name" >/dev/null
  k create namespace kbo-system >/dev/null
  k label namespace kbo-system pod-security.kubernetes.io/enforce=privileged >/dev/null
  helm install kbo "$root/charts/kbo" -n kbo-system --kubeconfig "$kc" \
    --set image.repository="${image%:*}" --set image.tag="${image##*:}" --set image.pullPolicy=Never \
    --wait --timeout 420s >/dev/null
  k -n kbo-system create secret generic s3-credentials \
    --from-literal=accessKeyId="$access_key" --from-literal=secretAccessKey="$secret_key" >/dev/null
  k -n kbo-system create secret generic drill-age --from-file=identity="$work/age-identity.txt" >/dev/null
  k apply -f - >/dev/null <<'EOF'
apiVersion: kbo.kubebench.io/v1alpha1
kind: BackupStorage
metadata: {name: dr}
spec:
  prefix: drill
  syncPeriod: 30s
  s3: {endpoint: "http://s3:7070", bucket: kbo, credentialsSecretRef: {name: s3-credentials}}
  encryption: {secretRef: {name: drill-age}}
EOF
  wait_for 180 phase_is backupstorage dr Ready || fail "storage dr is not ready"
  [[ "$(k get backupstorage dr -o jsonpath='{.status.encrypted}')" == true ]] || fail "storage dr does not report encryption"
}

log "image and S3 server"
docker build -q --build-arg VERSION=drill -t "$image" "$root" >/dev/null
echo "FROM postgres:17" | docker build -q -t "$pg_image" - >/dev/null
echo "FROM busybox:1.37" | docker build -q -t "$busybox_image" - >/dev/null
docker network create "$network" >/dev/null
docker run -d --name "$prefix-s3" --network "$network" --network-alias s3 \
  -e ROOT_ACCESS_KEY=$access_key -e ROOT_SECRET_KEY=$secret_key --tmpfs /data:rw,size=4g \
  "$s3_image" --port :7070 posix /data >/dev/null
s3_ip="$(docker inspect "$prefix-s3" --format "{{(index .NetworkSettings.Networks \"$network\").IPAddress}}")"
wait_for 60 curl -sf -o /dev/null --aws-sigv4 "aws:amz:us-east-1:s3" --user "$access_key:$secret_key" -X PUT "http://$s3_ip:7070/kbo"
go build -o "$work/kbo" "$root/cmd/kbo"
"$work/kbo" storage keygen >"$work/age-identity.txt"
export AWS_ACCESS_KEY_ID=$access_key AWS_SECRET_ACCESS_KEY=$secret_key
storage_flags=(--s3-endpoint "http://$s3_ip:7070" --s3-bucket kbo --prefix drill --age-identity "$work/age-identity.txt")

log "cluster a"
cluster a 0
workload() { sed -e "s#image: postgres:17#image: $pg_image#" -e "s#image: busybox:1.37#image: $busybox_image#" "$root/test/e2e/$1"; }
# The custom resources need the CRD of the same file to be established.
workload drill-workload.yaml | k apply -f - >/dev/null 2>&1 || true
k wait --for condition=Established crd/widgets.drill.kbo.test --timeout=60s >/dev/null
workload drill-workload.yaml | k apply -f - >/dev/null
k -n pg rollout status deploy/postgres --timeout=300s >/dev/null
k -n files rollout status deploy/writer --timeout=180s >/dev/null
wait_for 120 psql_in pg app "SELECT 1 FROM ticks LIMIT 0" || fail "the database was not initialized"
workload drill-writer.yaml | k apply -f - >/dev/null
wait_for 120 bash -c "[[ \$(kubectl --kubeconfig '$kc' -n pg exec deploy/postgres -- psql -U postgres -d app -Atc 'SELECT count(*) FROM ticks') -gt 20 ]]" ||
  fail "the writer does not write"
objects pg files >"$work/objects-a.json"
k -n pg get configmaps,secrets,services,deployments,widgets.drill.kbo.test -o jsonpath='{range .items[*]}{.metadata.uid}{"\n"}{end}' >"$work/uids-a.txt"

log "schedule: $runs runs while the writers run"
k apply -f - >/dev/null <<'EOF'
apiVersion: kbo.kubebench.io/v1alpha1
kind: BackupSchedule
metadata: {name: drill}
spec:
  schedule: "@every 1m"
  fullEvery: 3
  retention: {keepLast: 4}
  template:
    spec:
      storageRef: {name: dr}
      volumes:
        incremental: {mode: Auto}
EOF
declare -A seen=()
seen_order=()
deadline=$((SECONDS + runs * 150))
while ((${#seen_order[@]} < runs)); do
  ((SECONDS < deadline)) || fail "only ${#seen_order[@]} of $runs runs finished"
  for b in $(backups_of_schedule); do
    [[ -n "${seen[$b]:-}" ]] && continue
    p="$(phase backup "$b")"
    [[ "$p" =~ ^(Completed|PartiallyFailed|Failed)$ ]] || continue
    seen[$b]=1
    seen_order+=("$b")
    [[ "$p" == Completed ]] || { k get backup "$b" -o yaml; fail "scheduled backup $b is $p"; }
    describe_backup "$b" | tee -a "$work/runs.txt"
    echo "  rows at the end: $(psql_in pg app 'SELECT count(*) FROM ticks')"
  done
  sleep 5
done
k patch backupschedule drill --type merge -p '{"spec":{"suspend":true}}' >/dev/null
wait_for 300 bash -c "! kubectl --kubeconfig '$kc' get backups -l kbo.kubebench.io/schedule=drill -o jsonpath='{.items[*].status.phase}' | grep -qE 'Pending|InProgress'" ||
  fail "a scheduled backup does not finish"
types="$(for b in "${seen_order[@]}"; do k get backup "$b" -o json 2>/dev/null | jq -r '.status.volumes.items[] | select(.name == "pg-data") | .type' || echo pruned; done | tr '\n' ' ')"
echo "pg-data copies of the runs still present: $types"
grep -q Incremental <<<"$types" || fail "no run copied incrementally"
kept="$(backups_of_schedule | wc -l)"
((kept >= 4 && kept <= 6)) || fail "retention keeps $kept backups, want 4 to 6 (keepLast 4 plus the parents of a chain)"

! k -n pg logs deploy/postgres | grep -q 'terminating any other active server processes' ||
  fail "PostgreSQL restarted after a crash while the schedule ran"
[[ "$(k -n pg get pods -l app=ticker -o jsonpath='{.items[*].status.containerStatuses[0].restartCount}')" == 0 ]] ||
  fail "the writer lost its connection while the schedule ran"

log "final backup with the writers stopped"
k -n pg delete job ticker --wait --timeout=120s >/dev/null
wait_for 120 bash -c "[[ -z \$(kubectl --kubeconfig '$kc' -n pg get pods -l app=ticker -o name) ]]" || fail "the writer pod is still there"
k -n files exec deploy/writer -- touch /data/STOP
sleep 3
final=""
for _ in 1 2 3; do
  final="$(run_schedule)"
  describe_backup "$final" | tee -a "$work/runs.txt"
  [[ "$(pg_type "$final")" == Incremental ]] && break
done
[[ "$(pg_type "$final")" == Incremental ]] || fail "the final backup $final has no incremental copy"
db_state pg >"$work/db-final.txt"
files_state files >"$work/files-final.txt"
echo "final backup $final; database: $(head -1 "$work/db-final.txt"); files: $(wc -l <"$work/files-final.txt") entries"
"$work/kbo" storage verify "$final" "${storage_flags[@]}" | tee "$work/verify.txt"
grep -q 'chain of' "$work/verify.txt" || fail "verify did not check the chain of $final"
"$work/kbo" storage download "$final" manifests -o "$work/manifests.tar" "${storage_flags[@]}"
mkdir "$work/manifests"
tar -xf "$work/manifests.tar" -C "$work/manifests"
stale="$(grep -rlE '^\s*(uid|resourceVersion|creationTimestamp|managedFields|ownerReferences|generation):|^status:' \
  "$work/manifests/namespaces/pg" "$work/manifests/namespaces/files" || true)"
[[ -z "$stale" ]] || fail "stored manifests keep cluster-assigned fields: $stale"

# The older backup restored in step 5: the oldest incremental one still
# kept. Its freeze times bound the rows it may hold.
mid=""
for b in $(backups_of_schedule); do
  [[ "$b" != "$final" && "$(pg_type "$b")" == Incremental ]] && { mid=$b; break; }
done
[[ -n "$mid" ]] || fail "no older incremental backup is kept"
hook_json="$(k get backup "$mid" -o json | jq -c '.status.volumes.hooks[] | select(.namespace == "pg") | .preBackup')"
echo "older backup $mid, pre-backup hook: $hook_json"
echo "S3 bucket: $(docker exec "$prefix-s3" du -sh /data/kbo | cut -f1)"

log "cluster a is lost"
k3d cluster delete "$prefix-a" >/dev/null
lost_at=$SECONDS

log "cluster b: same storage, same key"
cluster b 1
wait_for 300 bash -c "[[ \$(kubectl --kubeconfig '$kc' get backup '$final' -o jsonpath='{.status.phase}') == Completed ]]" ||
  fail "the final backup was not imported"
wait_for 60 kubectl --kubeconfig "$kc" get backup "$mid" || fail "the older backup was not imported"
echo "imported: $(k get backups -l kbo.kubebench.io/imported=true --no-headers | wc -l) backups"

log "restore both namespaces from $final"
k apply -f - >/dev/null <<EOF
apiVersion: kbo.kubebench.io/v1alpha1
kind: Restore
metadata: {name: dr}
spec:
  backupRef: {name: $final}
  includedNamespaces: [pg, files]
  manifests: {clusterResources: All}
EOF
finished restore dr 900
k get restore dr -o json | jq -c '{phase: .status.phase, manifests: .status.manifests, volumes: (.status.volumes | del(.items))}'
k -n pg rollout status deploy/postgres --timeout=300s >/dev/null
k -n files rollout status deploy/writer --timeout=180s >/dev/null
echo "the workloads are ready $((SECONDS - lost_at))s after cluster a was lost"
db_check pg
db_state pg >"$work/db-restored.txt"
diff -u "$work/db-final.txt" "$work/db-restored.txt" || fail "the restored database differs from the final one"
files_state files >"$work/files-restored.txt"
diff -u "$work/files-final.txt" "$work/files-restored.txt" || fail "the restored files differ"
objects pg files >"$work/objects-b.json"
diff -u <(jq 'map(select(.name != "ticker"))' "$work/objects-a.json") "$work/objects-b.json" ||
  fail "the restored objects differ"
k -n pg get configmaps,secrets,services,deployments,widgets.drill.kbo.test -o jsonpath='{range .items[*]}{.metadata.uid}{"\n"}{end}' >"$work/uids-b.txt"
[[ -z "$(comm -12 <(sort "$work/uids-a.txt") <(sort "$work/uids-b.txt"))" ]] || fail "a restored object kept its old uid"
[[ "$(k -n pg get configmap pg-hooks -o jsonpath='{.metadata.labels.kbo\.kubebench\.io/restore}')" == dr ]] ||
  fail "a restored object lacks the restore label"
[[ "$(k -n pg get replicasets --no-headers | wc -l) $(k -n pg get pods -l app=postgres --no-headers | wc -l)" == "1 1" ]] ||
  fail "restored owned objects next to their owners: $(k -n pg get replicasets,pods --no-headers)"
! k -n pg get job ticker >/dev/null 2>&1 || fail "the writer Job is back although it was deleted before the final backup"
echo "database $(head -1 "$work/db-restored.txt"), $(wc -l <"$work/files-restored.txt") files and $(jq -s "map(length) | add" "$work/objects-b.json") objects equal"
# kbo's own objects are in the backup, but a full restore leaves them out.
tar -tf "$work/manifests.tar" | grep -q '^cluster/kbo.kubebench.io/backupschedules/drill.yaml$' ||
  fail "the backup does not hold the schedule"
! k get backupschedule drill >/dev/null 2>&1 || fail "a restore with clusterResources All brought back kbo's schedule"

log "restore the older backup $mid into pg-old"
k apply -f - >/dev/null <<EOF
apiVersion: kbo.kubebench.io/v1alpha1
kind: Restore
metadata: {name: old}
spec:
  backupRef: {name: $mid}
  includedNamespaces: [pg]
  namespaceMapping: {pg: pg-old}
  manifests: {excludedResources: [jobs.batch]}
EOF
finished restore old 900
k -n pg-old rollout status deploy/postgres --timeout=300s >/dev/null
db_check pg-old
db_state pg-old >"$work/db-old.txt"
read -r old_rows old_max _ <"$work/db-old.txt"
db_state pg "$old_max" >"$work/db-prefix.txt"
diff -u "$work/db-prefix.txt" "$work/db-old.txt" || fail "the older database is not the final one up to id $old_max"
old_ts="$(psql_in pg-old app "SELECT extract(epoch FROM max(ts))::numeric(20,3) FROM ticks")"
frozen_from="$(jq -r '.startTime | fromdate' <<<"$hook_json")"
frozen_at="$(jq -r '.completionTime | fromdate' <<<"$hook_json")"
echo "older backup: $old_rows rows up to id $old_max, the newest at $old_ts; table frozen between $frozen_from and $frozen_at"
awk -v t="$old_ts" -v a="$frozen_from" -v b="$frozen_at" 'BEGIN { exit !(t >= a - 2 && t <= b + 1) }' ||
  fail "the newest row of the older backup ($old_ts) was not written right before its freeze ($frozen_from to $frozen_at)"
k -n pg-old logs deploy/postgres | grep -E 'not properly shut down|redo done|ready to accept' | head -5 || true

log "restore the schedule, named by its type"
k apply -f - >/dev/null <<EOF
apiVersion: kbo.kubebench.io/v1alpha1
kind: Restore
metadata: {name: dr-schedules}
spec:
  backupRef: {name: $final}
  manifests:
    clusterResources: All
    includedResources: [backupschedules.kbo.kubebench.io]
  volumes: {enabled: false}
EOF
finished restore dr-schedules 300
k patch backupschedule drill --type merge -p '{"spec":{"suspend":true}}' >/dev/null 2>&1 ||
  fail "a Restore that names the schedules' type did not bring the schedule back"
[[ "$(k get backupschedule drill -o jsonpath='{.metadata.labels.kbo\.kubebench\.io/restore}')" == dr-schedules ]] ||
  fail "the restored schedule lacks the restore label"

log "PASS"
cat "$work/runs.txt"
