#!/usr/bin/env bash
# Fault injection test of kbo on a throwaway k3d cluster (one server, two
# agents) with an S3-compatible server and an NFS server in containers.
# Each scenario starts a backup or a restore, injects one fault while it
# runs and checks the invariants afterwards:
#
#   1. a Backup that is Completed or PartiallyFailed verifies in full
#      ("kbo storage verify");
#   2. a restore that is Completed restored the data byte for byte;
#   3. the run reaches a final phase within its timeout;
#   4. nothing is left behind: no agent Job or pod still running, no
#      pending multipart upload, no temporary file on the NFS export;
#   5. a post-backup hook that was owed ran;
#   6. the data of kept backups stays;
#   7. the next run after the fault works normally.
#
# Scenarios (all by default, or the ones named on the command line):
#   operator-kill       the manager is killed while a backup is planned,
#                       while full and incremental copies run, during a
#                       restore and while a Backup is deleted
#   operator-leader     two manager replicas, the leader is killed mid-run
#   gateway-kill        the gateway pod of S3 is killed mid-copy and
#                       mid-restore
#   s3-outage           the S3 server stops for 30 s during incremental
#                       copies and during a restore
#   s3-down             the S3 server stays down past the run's timeout
#   nfs-disconnect      the NFS server leaves the network for 40 s during
#                       a backup and during a restore
#   nfs-down            the NFS server stays away past the run's timeout
#   nfs-full            the NFS export is full
#   job-delete          a volume agent's Job is deleted by hand
#   backup-delete       a running Backup with hooks is deleted
#   node-stop           the node of a volume agent stops
#   credentials         the storage's credentials Secret changes mid-run
#   corrupt             a stored chunk is damaged; verify and restore fail
#   schedule            the manager is killed during a scheduled run with
#                       incremental copies; later runs and retention work
#   apiserver           the server node (API server) stops for 30 s mid-run
#
# Usage: test/e2e/chaos.sh [--keep] [scenario...]
# Needs: docker, k3d, kubectl, helm, go, jq, curl. The NFS server loads the
# host's nfsd kernel module (it runs privileged). Nothing outside the names
# prefixed "kbo-e2e-chaos" (KBO_E2E_PREFIX) is created or touched; the
# default kubeconfig is never used. KBO_CHAOS_WORK=<dir> reuses the
# environment in <dir> (and keeps it), or creates it there.
# KBO_E2E_API_PORT pins the host port of the API server.
set -Eeuo pipefail
unset KUBECONFIG

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
prefix="${KBO_E2E_PREFIX:-kbo-e2e-chaos}"
network=$prefix
cluster=$prefix-a
keep=0
[[ "${1:-}" == "--keep" ]] && { keep=1; shift; }
reuse=0
if [[ -n "${KBO_CHAOS_WORK:-}" ]]; then
  work=$KBO_CHAOS_WORK keep=1
  mkdir -p "$work"
  [[ -f "$work/kubeconfig" ]] && reuse=1
else
  work="$(mktemp -d)"
fi
image="${KBO_E2E_IMAGE:-ghcr.io/shavell/kbo:e2e}"
k3s_image="${K3S_IMAGE:-rancher/k3s:v1.35.5-k3s1}"
s3_image="${S3_IMAGE:-versity/versitygw:v1.11.0}"
access_key=kbochaosaccesskey0001
secret_key=kbochaossecretkey000000000000000000000001
all_scenarios=(operator-kill operator-leader gateway-kill s3-outage s3-down nfs-disconnect nfs-down nfs-full
  job-delete backup-delete node-stop credentials corrupt schedule apiserver)

log() { printf '\n=== %s\n' "$*"; }
note() { printf -- '--- %s\n' "$*"; }
fail() { printf 'FAIL: %s\n' "$*" >&2; exit 1; }

cleanup() {
  local status=$?
  if ((status != 0)) && [[ -f "$work/kubeconfig" ]]; then
    log "diagnostics"
    KUBECONFIG="$work/kubeconfig" kubectl get kbo,jobs,pods -A -o wide 2>&1 | tail -40 || true
    KUBECONFIG="$work/kubeconfig" kubectl -n kbo-system logs deploy/kbo --tail=60 2>&1 || true
  fi
  # A fault that was injected is undone, whatever happened.
  docker start "$prefix-s3" "$prefix-nfs" "k3d-$cluster-server-0" "k3d-$cluster-agent-0" "k3d-$cluster-agent-1" >/dev/null 2>&1 || true
  docker network connect --alias nfs "$network" "$prefix-nfs" >/dev/null 2>&1 || true
  if ((keep)); then
    echo "kept: cluster $cluster, servers $prefix-s3 $prefix-nfs; reuse with KBO_CHAOS_WORK=$work"
  else
    k3d cluster delete "$cluster" >/dev/null 2>&1 || true
    docker rm -f "$prefix-s3" "$prefix-nfs" >/dev/null 2>&1 || true
    docker volume rm "$prefix-nfs" "$prefix-s3" >/dev/null 2>&1 || true
    docker network rm "$network" >/dev/null 2>&1 || true
    rm -rf "$work"
  fi
  exit "$status"
}
trap cleanup EXIT

# wait_for <seconds> <command...>: retries the command every 2 seconds.
wait_for() {
  local deadline=$((SECONDS + $1)); shift
  until "$@" >/dev/null 2>&1; do
    ((SECONDS < deadline)) || { "$@" || true; return 1; }
    sleep 2
  done
}

# ---------------------------------------------------------------- setup

setup() {
  log "image and servers"
  docker build -q --build-arg VERSION=e2e -t "$image" "$root" >/dev/null
  docker build -q -t "$prefix-nfs:latest" "$root/test/e2e/nfs-server" >/dev/null
  CGO_ENABLED=0 go build -o "$work/kbo" "$root/cmd/kbo"
  docker network create "$network" >/dev/null
  docker volume create "$prefix-s3" >/dev/null
  docker run -d --name "$prefix-s3" --network "$network" --network-alias s3 \
    -e ROOT_ACCESS_KEY=$access_key -e ROOT_SECRET_KEY=$secret_key -v "$prefix-s3:/data" \
    "$s3_image" --port :7070 posix /data >/dev/null
  # The export is a small tmpfs, so that it can be filled.
  docker volume create --driver local --opt type=tmpfs --opt device=tmpfs --opt o=size=3g "$prefix-nfs" >/dev/null
  docker run -d --name "$prefix-nfs" --network "$network" --network-alias nfs --privileged \
    -v "$prefix-nfs:/nfsroot" "$prefix-nfs:latest" >/dev/null
  wait_for 60 docker exec "$prefix-nfs" test -d /nfsroot/export/as
  docker exec "$prefix-nfs" chown 65532:65532 /nfsroot/export/as
  docker cp "$work/kbo" "$prefix-nfs:/usr/local/bin/kbo" >/dev/null
  s3_ip="$(docker inspect "$prefix-s3" --format "{{(index .NetworkSettings.Networks \"$network\").IPAddress}}")"
  echo "$s3_ip" >"$work/s3-ip"
  wait_for 60 s3curl -X PUT "http://$s3_ip:7070/kbo"

  log "cluster"
  local api=()
  # KBO_E2E_API_PORT pins the host port of the API server (default: a free one).
  [[ -n "${KBO_E2E_API_PORT:-}" ]] && api=(--api-port "127.0.0.1:$KBO_E2E_API_PORT")
  k3d cluster create "$cluster" --image "$k3s_image" --servers 1 --agents 2 --no-lb --network "$network" "${api[@]}" \
    --kubeconfig-update-default=false --kubeconfig-switch-context=false --wait --timeout 300s >/dev/null
  k3d kubeconfig get "$cluster" >"$work/kubeconfig"
  chmod 600 "$work/kubeconfig"
  export KUBECONFIG="$work/kubeconfig"
  k3d image import "$image" -c "$cluster" >/dev/null
  kubectl create namespace kbo-system >/dev/null
  kubectl label namespace kbo-system pod-security.kubernetes.io/enforce=privileged >/dev/null
  helm install kbo "$root/charts/kbo" -n kbo-system --kubeconfig "$KUBECONFIG" \
    --set image.repository="${image%:*}" --set image.tag="${image##*:}" --set image.pullPolicy=Never \
    --wait --timeout 420s >/dev/null
  kubectl apply -f - >/dev/null <<EOF
apiVersion: v1
kind: Secret
metadata: {name: s3-credentials, namespace: kbo-system}
stringData: {accessKeyId: $access_key, secretAccessKey: $secret_key}
---
apiVersion: kbo.kubebench.io/v1alpha1
kind: BackupStorage
metadata: {name: s3}
spec:
  prefix: chaos
  s3: {endpoint: "http://s3:7070", bucket: kbo, credentialsSecretRef: {name: s3-credentials}}
---
apiVersion: kbo.kubebench.io/v1alpha1
kind: BackupStorage
metadata: {name: nfs}
spec:
  nfs: {server: nfs, path: /export/as, mountOptions: ["nfsvers=4.1"]}
EOF
  wait_for 180 storage_ready s3 || fail "storage s3 is not ready"
  wait_for 180 storage_ready nfs || fail "storage nfs is not ready"

  log "workload"
  workload
}

# workload: namespace data, two pods with hooks and three local-path claims
# of random data, pinned to the two agent nodes.
workload() {
  sed -e "s/NODE0/k3d-$cluster-agent-0/" -e "s/NODE1/k3d-$cluster-agent-1/" <<'EOF' | kubectl apply -f - >/dev/null
apiVersion: v1
kind: Namespace
metadata: {name: data}
---
apiVersion: v1
kind: PersistentVolumeClaim
metadata: {name: one, namespace: data}
spec: {accessModes: [ReadWriteOnce], resources: {requests: {storage: 1Gi}}}
---
apiVersion: v1
kind: PersistentVolumeClaim
metadata: {name: two, namespace: data}
spec: {accessModes: [ReadWriteOnce], resources: {requests: {storage: 1Gi}}}
---
apiVersion: v1
kind: PersistentVolumeClaim
metadata: {name: three, namespace: data}
spec: {accessModes: [ReadWriteOnce], resources: {requests: {storage: 1Gi}}}
---
apiVersion: v1
kind: Pod
metadata:
  name: app
  namespace: data
  annotations:
    kbo.kubebench.io/pre-backup: 'echo pre >> /tmp/hooks.log'
    kbo.kubebench.io/post-backup: 'echo post >> /tmp/hooks.log'
spec:
  nodeSelector: {kubernetes.io/hostname: NODE0}
  terminationGracePeriodSeconds: 1
  containers:
    - name: main
      image: busybox:1.37
      command: [sh, -c, 'touch /tmp/hooks.log; for d in /one /two; do [ -e $d/done ] || { for i in 1 2 3 4; do dd if=/dev/urandom of=$d/file$i bs=1M count=40 2>/dev/null; done; touch $d/done; }; done; exec sleep infinity']
      volumeMounts: [{name: one, mountPath: /one}, {name: two, mountPath: /two}]
  volumes:
    - {name: one, persistentVolumeClaim: {claimName: one}}
    - {name: two, persistentVolumeClaim: {claimName: two}}
---
apiVersion: v1
kind: Pod
metadata: {name: other, namespace: data}
spec:
  nodeSelector: {kubernetes.io/hostname: NODE1}
  terminationGracePeriodSeconds: 1
  containers:
    - name: main
      image: busybox:1.37
      command: [sh, -c, '[ -e /three/done ] || { for i in 1 2 3 4; do dd if=/dev/urandom of=/three/file$i bs=1M count=40 2>/dev/null; done; touch /three/done; }; exec sleep infinity']
      volumeMounts: [{name: three, mountPath: /three}]
  volumes:
    - {name: three, persistentVolumeClaim: {claimName: three}}
EOF
  kubectl -n data wait --for=condition=Ready pod/app pod/other --timeout=300s >/dev/null
  wait_for 300 bash -c 'kubectl -n data exec app -- test -e /two/done && kubectl -n data exec other -- test -e /three/done'
}

# ---------------------------------------------------------------- helpers

s3curl() { curl -sf --aws-sigv4 "aws:amz:us-east-1:s3" --user "$access_key:$secret_key" "$@"; }
storage_ready() { [[ "$(kubectl get backupstorage "$1" -o jsonpath='{.status.phase}')" == Ready ]]; }
phase() { kubectl get "$1" "$2" -o jsonpath='{.status.phase}' 2>/dev/null; }
is_final() { [[ "$(phase "$1" "$2")" =~ ^(Completed|PartiallyFailed|Failed)$ ]]; }
kbo_s3() { "$work/kbo" storage "$@" --s3-endpoint "http://$s3_ip:7070" --s3-bucket kbo --prefix chaos; }
kbo_nfs() { docker exec "$prefix-nfs" kbo storage "$@" --dir /nfsroot/export/as; }
manager_selector=app.kubernetes.io/instance=kbo,app.kubernetes.io/name=kbo

# backup <name> <storage> [incremental mode] [hooks] [timeout]: starts a
# backup of the namespace data whose volume agents are slowed down, so
# that a fault reliably hits a copy in progress.
backup() {
  kubectl apply -f - >/dev/null <<EOF
apiVersion: kbo.kubebench.io/v1alpha1
kind: Backup
metadata: {name: $1}
spec:
  storageRef: {name: $2}
  timeout: ${5:-10m}
  manifests: {includedNamespaces: [data]}
  volumes:
    includedNamespaces: [data]
    parallelism: 3
    hooks: {enabled: ${4:-true}}
    incremental: {mode: ${3:-Never}}
    resources: {requests: {cpu: 20m, memory: 64Mi}, limits: {cpu: 20m, memory: 512Mi}}
EOF
}

# restore <name> <backup> <target namespace> [timeout]: restores the
# claims of namespace data and everything but its pods into the target.
restore() {
  kubectl apply -f - >/dev/null <<EOF
apiVersion: kbo.kubebench.io/v1alpha1
kind: Restore
metadata: {name: $1}
spec:
  backupRef: {name: $2}
  timeout: ${4:-10m}
  includedNamespaces: [data]
  namespaceMapping: {data: $3}
  manifests: {excludedResources: [pods]}
  volumes: {resources: {requests: {cpu: 20m, memory: 64Mi}, limits: {cpu: 20m, memory: 512Mi}}}
EOF
}

# wait_final <kind> <name> <seconds>: invariant 3, the run ends in time.
wait_final() {
  wait_for "$3" is_final "$1" "$2" || { kubectl get "$1" "$2" -o yaml | tail -60; fail "$1 $2 did not finish within $3 s"; }
  note "$1 $2: $(phase "$1" "$2") $(kubectl get "$1" "$2" -o jsonpath='{.status.message}')"
}

# wait_copying <backup> [seconds]: until a volume agent of the backup runs,
# then the given time more.
wait_copying() {
  wait_for 180 bash -c "kubectl get pods -n data -l kbo.kubebench.io/backup=$1 --field-selector=status.phase=Running -o name | grep -q ." ||
    fail "no volume agent of $1 started"
  sleep "${2:-8}"
}

# sums <namespace>: checksums of the files of the claims one, two and
# three, read by a pod per claim.
sums() {
  local c
  for c in one two three; do
    kubectl apply -f - >/dev/null <<EOF
apiVersion: v1
kind: Pod
metadata: {name: sums-$c, namespace: $1}
spec:
  terminationGracePeriodSeconds: 0
  containers:
    - {name: main, image: busybox:1.37, command: [sleep, "3600"], volumeMounts: [{name: v, mountPath: /$c}]}
  volumes: [{name: v, persistentVolumeClaim: {claimName: $c}}]
EOF
  done
  kubectl -n "$1" wait --for=condition=Ready pod/sums-one pod/sums-two pod/sums-three --timeout=180s >/dev/null ||
    fail "the claims of $1 cannot be read"
  for c in one two three; do
    kubectl -n "$1" exec "sums-$c" -- sh -c "cd / && find $c -type f | sort | xargs sha256sum"
  done
  kubectl -n "$1" delete pod sums-one sums-two sums-three --wait=false >/dev/null
}

# change_data: a new file instead of an older one, and a changed file.
change_data() {
  kubectl -n data exec app -- sh -c "find /one -name 'extra-*' -delete; dd if=/dev/urandom of=/one/extra-$RANDOM bs=1M count=20 2>/dev/null; dd if=/dev/urandom of=/two/file1 bs=1M count=40 2>/dev/null"
}

# hook_log: the hooks pod app ran, in order.
hook_log() { kubectl -n data exec app -- cat /tmp/hooks.log | tr '\n' ' '; }
# hooks_settled: the last hook that ran is a post-backup hook (or none
# ran). A pre-backup hook may run twice when the manager dies right after
# it started it (hooks must be idempotent, docs/design.md §5.4); the
# workload must never be left quiesced.
hooks_settled() { [[ "$(kubectl -n data exec app -- tail -n 1 /tmp/hooks.log)" != pre ]]; }

# check_hooks: invariant 5, a post-backup hook ran after the last
# pre-backup hook.
check_hooks() {
  wait_for 60 hooks_settled || fail "hooks of pod app: $(hook_log): the post-backup hook is missing"
}

pending_uploads() { s3curl "http://$s3_ip:7070/kbo?uploads" | grep -o '<Key>[^<]*</Key>' || true; }
no_pending_uploads() { [[ -z "$(pending_uploads)" ]]; }
nfs_temporary() { docker exec "$prefix-nfs" find /nfsroot/export -name '*~*.tmp' 2>/dev/null || true; }

# stored <storage> <backup>: lists the backup's stored objects.
stored() {
  case $1 in
    s3) s3curl "http://$s3_ip:7070/kbo?list-type=2&prefix=chaos/backups/$2/" | grep -o '<Key>[^<]*</Key>' || true ;;
    nfs) docker exec "$prefix-nfs" sh -c "cd /nfsroot/export/as/backups/$2 2>/dev/null && find . -type f" || true ;;
  esac
}
nothing_stored() { [[ -z "$(stored "$1" "$2")" ]]; }
# only_open_files <storage> <backup>: nothing stored but NFS client files
# (.nfs*) of objects deleted while open.
only_open_files() { ! stored "$1" "$2" | grep -qv '/\.nfs[0-9a-f]*$'; }

# check_backup <name> <storage>: invariants 1 and 4 for a finished Backup.
check_backup() {
  local name=$1 storage=$2 p v
  p="$(phase backup "$name")"
  case $p in
    Completed|PartiallyFailed)
      if [[ $storage == s3 ]]; then kbo_s3 verify "$name" >/dev/null; else kbo_nfs verify "$name" >/dev/null; fi ||
        fail "backup $name is $p but does not verify"
      # Every volume the status calls Completed is in the storage.
      for v in $(kubectl get backup "$name" -o json | jq -r '.status.volumes.items[]? | select(.phase == "Completed") | "\(.namespace)/\(.name)"'); do
        stored "$storage" "$name" | grep -q "volumes/$v/artifact.json" || fail "backup $name: volume $v is Completed but not stored"
      done ;;
    Failed)
      # A failed run removes what it stored, once the storage is ready.
      # Files the gateway still held open when they were deleted stay on an
      # NFS export as .nfs* until it closes them; the operator retries the
      # deletion until they are gone, which takes longer on slow runners.
      wait_for 120 only_open_files "$storage" "$name" || { stored "$storage" "$name" | head; fail "backup $name Failed but left data behind"; }
      wait_for 300 nothing_stored "$storage" "$name" || { stored "$storage" "$name" | head; fail "backup $name Failed but left files the gateway held open"; } ;;
    *) fail "backup $name is $p" ;;
  esac
  check_leftovers "kbo.kubebench.io/backup=$name"
}

# check_leftovers <selector>: invariant 4.
check_leftovers() {
  wait_for 90 bash -c "[ -z \"\$(kubectl get pods -A -l $1 --field-selector=status.phase!=Succeeded,status.phase!=Failed -o name)\" ]" ||
    fail "pods of $1 still run: $(kubectl get pods -A -l "$1" -o wide)"
  [[ -z "$(kubectl get jobs -A -l "$1" -o jsonpath='{.items[?(@.status.active)].metadata.name}')" ]] || fail "jobs of $1 still active"
  [[ -z "$(kubectl get pvc -A -l "app.kubernetes.io/component=volume-snapshot,$1" -o name 2>/dev/null)" ]] || fail "temporary claims of $1 remain"
  wait_for 60 no_pending_uploads || fail "pending multipart uploads: $(pending_uploads)"
  [[ -z "$(nfs_temporary)" ]] || fail "temporary files on the NFS export: $(nfs_temporary)"
}

# check_restore <restore> <namespace> <file with the wanted sums>: invariant 2.
check_restore() {
  if [[ "$(phase restore "$1")" == Completed ]]; then
    sums "$2" >"$work/got"
    diff -q "$3" "$work/got" >/dev/null || { diff "$3" "$work/got" | head; fail "restore $1 is Completed with different data"; }
  fi
  check_leftovers "kbo.kubebench.io/restore=$1"
  kubectl delete namespace "$2" --wait=false >/dev/null 2>&1 || true
}

# next_run <storage>: invariant 7, a normal run after the fault.
next_run() {
  local name=next-$id-$((++runs))
  last=$name
  backup "$name" "$1" Auto
  wait_final backup "$name" 900
  [[ "$(phase backup "$name")" == Completed ]] || fail "the run after the fault is $(phase backup "$name")"
  check_backup "$name" "$1"
  check_hooks
}

kill_manager() { kubectl -n kbo-system delete pods -l "$manager_selector" --grace-period=0 --force >/dev/null 2>&1 || true; }
kill_gateway() {
  kubectl -n kbo-system delete pods -l "app.kubernetes.io/component=gateway,kbo.kubebench.io/storage=$1" --grace-period=0 --force >/dev/null 2>&1 || true
}
manager_ready() { kubectl -n kbo-system rollout status deploy/kbo --timeout=5s; }

# restore_fault <backup> <command...>: restores the backup into a new
# namespace, runs the command while its volumes are restored and checks
# the outcome (invariants 2 to 4). The data must not have changed since
# the backup.
restore_fault() {
  local b=$1 r=$1-r ns=r-$1
  shift
  sums data >"$work/want-$r"
  restore "$r" "$b" "$ns"
  wait_for 300 restore_running "$r" || fail "restore $r did not start its volume agents"
  sleep 5
  "$@"
  wait_final restore "$r" 900
  check_restore "$r" "$ns" "$work/want-$r"
}
s3_outage() { docker stop "$prefix-s3" >/dev/null; sleep "$1"; docker start "$prefix-s3" >/dev/null; }
nfs_outage() {
  docker network disconnect "$network" "$prefix-nfs"
  sleep "$1"
  docker network connect --alias nfs "$network" "$prefix-nfs"
}

manager_back() { wait_for 180 manager_ready || fail "the manager did not come back"; }
restore_running() {
  [[ -n "$(kubectl get pods -A -l "kbo.kubebench.io/restore=$1,app.kubernetes.io/component=volume-restore" --field-selector=status.phase=Running -o name)" ]]
}
# first_job <backup>: the namespace/name of one of the backup's volume Jobs.
first_job() { kubectl get jobs -n data -l "kbo.kubebench.io/backup=$1" -o jsonpath='{.items[0].metadata.name}'; }
expect_phase() {
  [[ "$(phase "$1" "$2")" =~ ^($3)$ ]] || fail "$1 $2 is $(phase "$1" "$2"), want $3"
}

# ---------------------------------------------------------------- scenarios

# The manager is killed while a full backup is planned and while it
# copies, while an incremental backup copies, while a restore runs and
# while a Backup whose data another backup depends on is deleted.
scenario_operator_kill() {
  local full=opk-full-$id inc=opk-inc-$id r=opk-r-$id
  sums data >"$work/want-$full"
  backup "$full" s3 Never
  sleep 0.5
  kill_manager
  manager_back
  wait_copying "$full" 5
  kill_manager
  manager_back
  wait_final backup "$full" 900
  # A pre-backup hook that ran while the manager was killed counts as
  # failed (its outcome is unknown, docs/design.md §5.4): the volumes of
  # its pod may fail, the others complete.
  expect_phase backup "$full" "Completed|PartiallyFailed"
  check_backup "$full" s3
  check_hooks

  change_data
  sums data >"$work/want-$inc"
  backup "$inc" s3 Auto
  wait_copying "$inc" 3
  kill_manager
  manager_back
  wait_final backup "$inc" 900
  expect_phase backup "$inc" Completed
  check_backup "$inc" s3
  check_hooks
  [[ "$(kubectl get backup "$inc" -o jsonpath='{.status.volumes.items[*].parent}')" == *"$full"* ]] ||
    fail "backup $inc has no incremental copy on $full"

  restore "$r" "$inc" "r-$id"
  wait_for 300 restore_running "$r" || fail "restore $r did not start its volume agents"
  sleep 3
  kill_manager
  manager_back
  wait_final restore "$r" 900
  expect_phase restore "$r" Completed
  check_restore "$r" "r-$id" "$work/want-$inc"

  # The parent waits for its incremental child (invariant 6), also across
  # a restart of the manager.
  kubectl delete backup "$full" --wait=false >/dev/null
  kill_manager
  manager_back
  wait_for 60 bash -c "kubectl get backup $full -o jsonpath='{.status.phase}' | grep -q Deleting" ||
    fail "the parent $full does not wait for $inc"
  kbo_s3 verify "$inc" >/dev/null || fail "$inc does not verify while its parent is deleted"
  kubectl delete backup "$inc" --wait=false >/dev/null
  sleep 1
  kill_manager
  manager_back
  wait_for 300 bash -c "! kubectl get backup $full $inc -o name 2>/dev/null | grep -q ." || fail "the deleted Backups stay"
  { nothing_stored s3 "$full" && nothing_stored s3 "$inc"; } || fail "deleted backups left data behind"
  check_leftovers "kbo.kubebench.io/backup=$inc"
  next_run s3
}

# Two manager replicas; the leader is killed while copies run.
scenario_operator_leader() {
  local b=leader-$id holder
  kubectl -n kbo-system scale deploy/kbo --replicas=2 >/dev/null
  manager_back
  backup "$b" s3 Never
  wait_copying "$b" 5
  holder="$(kubectl -n kbo-system get lease kbo-manager -o jsonpath='{.spec.holderIdentity}')"
  note "leader ${holder%%_*}"
  kubectl -n kbo-system delete pod "${holder%%_*}" --grace-period=0 --force >/dev/null 2>&1
  wait_final backup "$b" 900
  expect_phase backup "$b" Completed
  check_backup "$b" s3
  check_hooks
  kubectl -n kbo-system scale deploy/kbo --replicas=1 >/dev/null
  manager_back
  next_run s3
}

# The gateway of S3 is killed while it receives multipart uploads.
scenario_gateway_kill() {
  local b=gwk-$id
  backup "$b" s3 Never
  wait_copying "$b" 10
  kill_gateway s3
  wait_final backup "$b" 900
  check_backup "$b" s3
  check_hooks
  wait_for 180 storage_ready s3
  next_run s3
  restore_fault "$last" kill_gateway s3
  wait_for 180 storage_ready s3
}

# S3 is down for 30 s during incremental copies, and again during a
# restore: the runs recover or fail the copies, and they end.
scenario_s3_outage() {
  local b=s3o-$id
  change_data
  backup "$b" s3 Auto
  wait_copying "$b" 8
  s3_outage 30
  wait_final backup "$b" 900
  check_backup "$b" s3
  check_hooks
  wait_for 180 storage_ready s3
  next_run s3
  restore_fault "$last" s3_outage 30
  wait_for 180 storage_ready s3
}

# S3 stays down past the run's timeout of 3 minutes.
scenario_s3_down() {
  local b=s3d-$id start
  backup "$b" s3 Never true 3m
  wait_copying "$b" 8
  start=$SECONDS
  docker stop "$prefix-s3" >/dev/null
  # The post-backup hook is owed once the copies failed, storage or not.
  wait_for 240 hooks_settled || fail "the post-backup hook did not run while the storage is down"
  wait_final backup "$b" 300
  note "the run ended $((SECONDS - start)) s after S3 stopped"
  docker start "$prefix-s3" >/dev/null
  wait_for 180 storage_ready s3
  check_backup "$b" s3
  next_run s3
}

# The NFS server leaves the network for 40 s while a copy writes to it,
# and again while a restore reads from it.
scenario_nfs_disconnect() {
  local b=nfsd-$id
  backup "$b" nfs Never
  wait_copying "$b" 8
  nfs_outage 40
  wait_final backup "$b" 900
  check_backup "$b" nfs
  check_hooks
  wait_for 300 storage_ready nfs
  next_run nfs
  restore_fault "$last" nfs_outage 40
  wait_for 300 storage_ready nfs
}

# The NFS server stays off the network past the run's timeout of 3
# minutes; a backup to S3 started meanwhile is not held up by it.
scenario_nfs_down() {
  local b=nfsx-$id other=nfsx-s3-$id start
  backup "$b" nfs Never true 3m
  wait_copying "$b" 8
  start=$SECONDS
  docker network disconnect "$network" "$prefix-nfs"
  backup "$other" s3 Never
  wait_final backup "$other" 600
  expect_phase backup "$other" Completed
  wait_final backup "$b" 420
  note "the run ended $((SECONDS - start)) s after the NFS server left"
  check_hooks
  docker network connect --alias nfs "$network" "$prefix-nfs"
  wait_for 600 storage_ready nfs || fail "storage nfs is not ready after the NFS server came back"
  check_backup "$b" nfs
  check_backup "$other" s3
  next_run nfs
}

# The NFS export fills up while a backup writes to it.
scenario_nfs_full() {
  local b=nfsf-$id free
  free="$(docker exec "$prefix-nfs" df -m /nfsroot | awk 'NR == 2 { print $4 }')"
  # Leave room for about one volume.
  docker exec "$prefix-nfs" dd if=/dev/zero of=/nfsroot/filler bs=1M count=$((free - 200)) 2>/dev/null
  backup "$b" nfs Never true 4m
  wait_final backup "$b" 600
  check_hooks
  [[ "$(phase backup "$b")" != Completed ]] || fail "backup $b is Completed on a full export"
  docker exec "$prefix-nfs" find /nfsroot -maxdepth 1 -name filler -delete
  wait_for 300 storage_ready nfs || fail "storage nfs is not ready after space was freed"
  check_backup "$b" nfs
  next_run nfs
}

# A volume agent's Job of a backup without hooks is deleted by hand while
# it copies.
scenario_job_delete() {
  local b=jobd-$id
  backup "$b" s3 Never false
  wait_copying "$b" 5
  kubectl -n data delete job "$(first_job "$b")" --wait=false >/dev/null
  wait_final backup "$b" 900
  expect_phase backup "$b" PartiallyFailed
  check_backup "$b" s3
  check_hooks
  next_run s3
}

# A Backup with hooks is deleted while it copies: the post-backup hook
# runs, nothing stays behind.
scenario_backup_delete() {
  local b=bkd-$id
  backup "$b" s3 Never
  wait_copying "$b" 5
  kubectl delete backup "$b" --wait=false >/dev/null
  wait_for 300 bash -c "! kubectl get backup $b -o name 2>/dev/null | grep -q ." || fail "the deleted Backup $b stays"
  check_hooks
  wait_for 120 nothing_stored s3 "$b" || fail "the deleted backup $b left data behind"
  check_leftovers "kbo.kubebench.io/backup=$b"
  next_run s3
}

# The node of the volume agent of claim three stops for 90 s.
scenario_node_stop() {
  local b=node-$id node
  backup "$b" s3 Never true 5m
  wait_copying "$b" 5
  node="$(kubectl -n data get pods -l "kbo.kubebench.io/backup=$b" -o json |
    jq -r '.items[] | select(.metadata.annotations["kbo.kubebench.io/volume"] == "data/three") | .spec.nodeName' | head -1)"
  [[ -n $node ]] || fail "no agent copies data/three"
  docker stop "$node" >/dev/null
  sleep 90
  docker start "$node" >/dev/null
  wait_final backup "$b" 600
  check_hooks
  kubectl wait --for=condition=Ready "node/$node" --timeout=300s >/dev/null
  check_backup "$b" s3
  kubectl -n data wait --for=condition=Ready pod/other --timeout=300s >/dev/null
  next_run s3
}

# The credentials of the S3 storage are replaced by wrong ones mid-run, and
# set right again afterwards.
scenario_credentials() {
  local b=cred-$id
  backup "$b" s3 Never true 4m
  wait_copying "$b" 5
  kubectl -n kbo-system patch secret s3-credentials --type merge -p '{"stringData":{"secretAccessKey":"wrong-wrong-wrong-wrong-wrong-wrong-wrong"}}' >/dev/null
  wait_final backup "$b" 600
  check_hooks
  kubectl -n kbo-system patch secret s3-credentials --type merge -p "{\"stringData\":{\"secretAccessKey\":\"$secret_key\"}}" >/dev/null
  wait_for 300 storage_ready s3 || fail "storage s3 is not ready with the right credentials"
  check_backup "$b" s3
  next_run s3
}

# A stored chunk is damaged: verify fails, the restore does not report the
# damaged volume restored.
scenario_corrupt() {
  local b=corr-$id r=corr-r-$id chunk
  backup "$b" s3 Never
  wait_final backup "$b" 900
  expect_phase backup "$b" Completed
  chunk=/data/kbo/chaos/backups/$b/volumes/data/two/data.tar.zst.00000
  docker exec "$prefix-s3" sh -c "printf 'XXXXXXXX' | dd of=$chunk bs=1 seek=1048576 conv=notrunc 2>/dev/null"
  ! kbo_s3 verify "$b" >/dev/null 2>&1 || fail "verify accepts a damaged chunk"
  restore "$r" "$b" "r-$id"
  wait_final restore "$r" 900
  expect_phase restore "$r" "PartiallyFailed|Failed"
  [[ "$(kubectl get restore "$r" -o json | jq -r '.status.volumes.items[] | select(.name == "two") | .phase')" == Failed ]] ||
    fail "the volume with the damaged chunk is not Failed"
  check_restore "$r" "r-$id" /dev/null
  kubectl delete backup "$b" --wait=false >/dev/null
}

# A schedule with incremental copies and retention: the manager is killed
# during a scheduled run; the next scheduled runs complete, and retention
# never removes data a kept backup needs.
scenario_schedule() {
  local s=sch-$id first b
  kubectl apply -f - >/dev/null <<EOF
apiVersion: kbo.kubebench.io/v1alpha1
kind: BackupSchedule
metadata: {name: $s}
spec:
  schedule: "*/2 * * * *"
  concurrencyPolicy: Forbid
  fullEvery: 3
  retention: {keepLast: 2}
  template:
    spec:
      storageRef: {name: s3}
      timeout: 10m
      manifests: {includedNamespaces: [data]}
      volumes:
        includedNamespaces: [data]
        incremental: {mode: Auto}
        resources: {requests: {cpu: 20m, memory: 64Mi}, limits: {cpu: 20m, memory: 512Mi}}
EOF
  wait_for 200 bash -c "kubectl get backups -l kbo.kubebench.io/schedule=$s -o name | grep -q ." || fail "schedule $s does not run"
  first="$(kubectl get backups -l "kbo.kubebench.io/schedule=$s" -o jsonpath='{.items[0].metadata.name}')"
  wait_copying "$first" 3
  kill_manager
  manager_back
  wait_final backup "$first" 900
  check_backup "$first" s3
  # Three more runs: incremental copies, a full one, retention.
  wait_for 600 bash -c "kubectl get backups -l kbo.kubebench.io/schedule=$s -o json |
    jq -e --arg first $first '[.items[] | select(.metadata.name != \$first and .status.phase == \"Completed\")] | length >= 1'" ||
    fail "schedule $s does not complete a run after the fault"
  sleep 360
  kubectl patch backupschedule "$s" --type merge -p '{"spec":{"suspend":true}}' >/dev/null
  # Retention prunes after the last run ended; what it keeps must verify.
  wait_for 900 bash -c "! kubectl get backups -l kbo.kubebench.io/schedule=$s -o jsonpath='{.items[*].status.phase}' | grep -q InProgress" ||
    fail "a run of schedule $s does not end"
  sleep 20
  for b in $(kubectl get backups -l "kbo.kubebench.io/schedule=$s" -o jsonpath='{.items[*].metadata.name}'); do
    if [[ "$(phase backup "$b")" =~ Completed|PartiallyFailed ]]; then
      kbo_s3 verify "$b" >/dev/null || fail "kept backup $b of schedule $s does not verify"
    fi
  done
  check_hooks
  kubectl delete backupschedule "$s" >/dev/null
}

# The server node (the API server and the datastore) stops for 30 s while
# copies run.
scenario_apiserver() {
  local b=api-$id
  backup "$b" s3 Never
  wait_copying "$b" 5
  docker stop "k3d-$cluster-server-0" >/dev/null
  sleep 30
  docker start "k3d-$cluster-server-0" >/dev/null
  wait_for 300 kubectl get --raw /readyz || fail "the API server did not come back"
  manager_back
  wait_final backup "$b" 900
  check_backup "$b" s3
  check_hooks
  next_run s3
}

# ---------------------------------------------------------------- main

runs=0 last=
id="$(date +%H%M%S)"
export AWS_ACCESS_KEY_ID=$access_key AWS_SECRET_ACCESS_KEY=$secret_key
if ((reuse)); then
  export KUBECONFIG="$work/kubeconfig"
  s3_ip="$(cat "$work/s3-ip")"
else
  setup
fi
scenarios=("$@")
((${#scenarios[@]})) || scenarios=("${all_scenarios[@]}")
for s in "${scenarios[@]}"; do
  [[ $s == none ]] && continue
  log "scenario $s"
  "scenario_${s//-/_}"
done
log PASS
