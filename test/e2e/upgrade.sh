#!/usr/bin/env bash
# Upgrade test of kbo on a throwaway k3d cluster, with an S3-compatible
# server and an NFS server in containers:
#
#   1. the release KBO_UPGRADE_FROM (default v0.4.0), built from its git
#      tag, is installed with four storages (S3 and NFS, each plain and
#      encrypted) and takes full backups (storage format 1) of a workload
#      with two volumes; a schedule runs;
#   2. "helm upgrade" to the current code while a slow backup runs and the
#      schedule keeps going: no Backup may fail or get stuck; the slow
#      backup's agent of the old release finishes on the old gateway,
#      whose update waits for it (the storage's GatewayUpToDate condition
#      and message), and every gateway runs the new image afterwards;
#   3. after the upgrade the old backups verify, download and restore; the
#      schedule continues and, once configured, copies incrementally
#      (format 2); the old binary refuses the format-2 backup with a clear
#      message;
#   4. metrics and the chart's alert rules, evaluated by a Prometheus in
#      the cluster: a schedule whose backups fail partially raises
#      KboScheduleNeverSucceeded and KboBackupFailed.
#
# Usage: test/e2e/upgrade.sh [--keep]
# Environment: KBO_E2E_PREFIX (default kbo-e2e-upgrade) prefixes every
# cluster, container, network, volume and image; KBO_E2E_API_PORT pins the
# API server port; KBO_UPGRADE_FROM.
# Needs: docker, k3d, kubectl, helm, go, git, jq, curl, python3 with PyYAML.
# The NFS server loads the host's nfsd kernel module (it runs privileged).
# The default kubeconfig is never used.

set -Eeuo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
prefix="${KBO_E2E_PREFIX:-kbo-e2e-upgrade}"
from="${KBO_UPGRADE_FROM:-v0.4.0}"
network=$prefix
work="$(mktemp -d)"
kc="$work/kubeconfig"
keep=0
[[ "${1:-}" == "--keep" ]] && keep=1
old_image="$prefix:old"
new_image="$prefix:new"
busybox_image="$prefix-busybox:1.37"
prom_image="$prefix-prometheus:v3"
k3s_image="${K3S_IMAGE:-rancher/k3s:v1.35.5-k3s1}"
s3_image="${S3_IMAGE:-versity/versitygw:v1.11.0}"
api_port="${KBO_E2E_API_PORT:-}"
access_key=kboupgradeaccesskey01
secret_key=kboupgradesecretkey000000000000000000001

log() { printf '\n=== %s (%ds)\n' "$*" "$SECONDS"; }
fail() { printf 'FAIL: %s\n' "$*" >&2; exit 1; }
k() { kubectl --kubeconfig "$kc" "$@"; }

cleanup() {
  local status=$?
  [[ -n "${watcher:-}" ]] && kill "$watcher" 2>/dev/null
  if ((status != 0)) && [[ -f "$kc" ]]; then
    log "diagnostics"
    k get kbo,jobs,pods -A -o wide 2>&1 | tail -60 || true
    k -n kbo-system logs deploy/kbo --tail=80 2>&1 || true
  fi
  if ((keep)); then
    echo "kept: cluster $prefix-c, servers $prefix-s3 $prefix-nfs, work directory $work"
  else
    k3d cluster delete "$prefix-c" >/dev/null 2>&1 || true
    docker rm -f "$prefix-s3" "$prefix-nfs" >/dev/null 2>&1 || true
    docker volume rm "$prefix-nfs" >/dev/null 2>&1 || true
    docker network rm "$network" >/dev/null 2>&1 || true
    docker rmi "$busybox_image" "$prom_image" >/dev/null 2>&1 || true
    rm -rf "$work"
  fi
  exit "$status"
}
trap cleanup EXIT

wait_for() {
  local deadline=$((SECONDS + $1)); shift
  until "$@" >/dev/null 2>&1; do
    ((SECONDS < deadline)) || { "$@" || true; return 1; }
    sleep 3
  done
}

phase() { k get "$1" "$2" -o jsonpath='{.status.phase}' 2>/dev/null; }
phase_is() { [[ "$(phase "$1" "$2")" == "$3" ]]; }

finished() {
  local deadline=$((SECONDS + ${3:-600}))
  until [[ "$(phase "$1" "$2")" =~ ^(Completed|PartiallyFailed|Failed)$ ]]; do
    ((SECONDS < deadline)) || fail "$1 $2 did not finish"
    sleep 3
  done
  phase_is "$1" "$2" Completed || { k get "$1" "$2" -o yaml; fail "$1 $2 is $(phase "$1" "$2")"; }
}

backups_of_schedule() { k get backups -l "kbo.kubebench.io/schedule=$1" -o jsonpath='{range .items[*]}{.metadata.name}{"\n"}{end}' | sort; }

# next_run <schedule>: waits for the schedule's next backup and prints its name.
next_run() {
  local before name deadline
  before="$(backups_of_schedule "$1")"
  deadline=$((SECONDS + 150))
  until name="$(comm -13 <(echo "$before") <(backups_of_schedule "$1") | tail -1)" && [[ -n "$name" ]]; do
    ((SECONDS < deadline)) || fail "schedule $1 started no backup"
    sleep 2
  done
  finished backup "$name" >&2
  echo "$name"
}

item() { k get backup "$1" -o json | jq -r ".status.volumes.items[] | select(.name == \"$2\") | .$3"; }
item_is() { [[ "$(item "$1" "$2" "$3")" == "$4" ]]; }

# The gateway of a storage: the image of its pod template, a new template
# waiting for runs, and the new image rolled out.
gateway_image() { k -n kbo-system get deploy "kbo-gateway-$1" -o jsonpath='{.spec.template.spec.containers[0].image}'; }
up_to_date() { k get backupstorage "$1" -o jsonpath='{.status.conditions[?(@.type=="GatewayUpToDate")].reason}'; }
update_waits() { [[ "$(up_to_date "$1")" == WaitingForRuns ]]; }
gateway_updated() {
  [[ "$(gateway_image "$1")" == "$new_image" && "$(up_to_date "$1")" == UpToDate ]] &&
    k -n kbo-system rollout status deploy "kbo-gateway-$1" --timeout=5s
}

# tree <namespace>: every entry of the volume "data" of the Deployment "app".
tree() {
  # shellcheck disable=SC2016 # expanded by the shell in the pod
  k -n "$1" exec deploy/app -- sh -c '
    cd /data && find . | sort | while read -r p; do
      if [ -L "$p" ]; then echo "$p link $(stat -c "%u:%g" "$p") -> $(readlink "$p")"
      elif [ -d "$p" ]; then echo "$p dir $(stat -c "%a %u:%g" "$p")"
      else echo "$p file $(stat -c "%a %u:%g %s" "$p") $(sha256sum "$p" | cut -c1-64)"; fi
    done'
}

log "images ($from and the current code) and servers"
mkdir "$work/old"
git -C "$root" archive "$from" | tar -x -C "$work/old"
docker build -q --build-arg VERSION="${from#v}" -t "$old_image" "$work/old" >/dev/null
docker build -q --build-arg VERSION=upgrade -t "$new_image" "$root" >/dev/null
echo "FROM busybox:1.37" | docker build -q -t "$busybox_image" - >/dev/null
echo "FROM prom/prometheus:v3.5.0" | docker build -q -t "$prom_image" - >/dev/null
docker build -q -t "$prefix-nfs:latest" "$root/test/e2e/nfs-server" >/dev/null
(cd "$work/old" && go build -o "$work/kbo-old" ./cmd/kbo)
go build -o "$work/kbo" "$root/cmd/kbo"
docker network create "$network" >/dev/null
docker run -d --name "$prefix-s3" --network "$network" --network-alias s3 \
  -e ROOT_ACCESS_KEY=$access_key -e ROOT_SECRET_KEY=$secret_key --tmpfs /data:rw,size=3g \
  "$s3_image" --port :7070 posix /data >/dev/null
docker volume create "$prefix-nfs" >/dev/null
docker run -d --name "$prefix-nfs" --network "$network" --network-alias nfs --privileged \
  -v "$prefix-nfs:/nfsroot" "$prefix-nfs:latest" >/dev/null
wait_for 60 docker exec "$prefix-nfs" test -d /nfsroot/export/as
docker exec "$prefix-nfs" chown 65532:65532 /nfsroot/export/as
# kbo storage reads the NFS export from a copy: the volume's directory on
# the host is readable by root only (CI runners are not root).
nfs_dir="$work/nfs-export"
copy_nfs() { rm -rf "$nfs_dir" && docker cp -q "$prefix-nfs:/nfsroot/export/as" "$nfs_dir"; }
s3_ip="$(docker inspect "$prefix-s3" --format "{{(index .NetworkSettings.Networks \"$network\").IPAddress}}")"
wait_for 60 curl -sf -o /dev/null --aws-sigv4 "aws:amz:us-east-1:s3" --user "$access_key:$secret_key" -X PUT "http://$s3_ip:7070/kbo"
"$work/kbo" storage keygen >"$work/age-identity.txt"
export AWS_ACCESS_KEY_ID=$access_key AWS_SECRET_ACCESS_KEY=$secret_key
age=(--age-identity "$work/age-identity.txt")
# flags <storage>: the kbo storage flags of a storage.
flags() {
  case $1 in
    s3) echo --s3-endpoint "http://$s3_ip:7070" --s3-bucket kbo --prefix up ;;
    s3-enc) echo --s3-endpoint "http://$s3_ip:7070" --s3-bucket kbo --prefix up-enc ;;
    nfs) echo --dir "$nfs_dir" --prefix plain ;;
    nfs-enc) echo --dir "$nfs_dir" --prefix enc ;;
  esac
}

log "cluster with kbo $from"
port_args=()
[[ -n "$api_port" ]] && port_args=(--api-port "127.0.0.1:$api_port")
k3d cluster create "$prefix-c" --image "$k3s_image" --servers 1 --agents 1 --no-lb --network "$network" \
  "${port_args[@]}" --kubeconfig-update-default=false --kubeconfig-switch-context=false --wait --timeout 300s >/dev/null
k3d kubeconfig get "$prefix-c" >"$kc"
chmod 600 "$kc"
k3d image import "$old_image" "$new_image" "$busybox_image" "$prom_image" -c "$prefix-c" >/dev/null
k create namespace kbo-system >/dev/null
k label namespace kbo-system pod-security.kubernetes.io/enforce=privileged >/dev/null
helm install kbo "$work/old/charts/kbo" -n kbo-system --kubeconfig "$kc" \
  --set image.repository="${old_image%:*}" --set image.tag="${old_image##*:}" --set image.pullPolicy=Never \
  --wait --timeout 420s >/dev/null
k -n kbo-system create secret generic s3-credentials \
  --from-literal=accessKeyId="$access_key" --from-literal=secretAccessKey="$secret_key" >/dev/null
k -n kbo-system create secret generic age-keys --from-file=identity="$work/age-identity.txt" >/dev/null
k apply -f - >/dev/null <<'EOF'
apiVersion: kbo.kubebench.io/v1alpha1
kind: BackupStorage
metadata: {name: s3}
spec:
  prefix: up
  s3: {endpoint: "http://s3:7070", bucket: kbo, credentialsSecretRef: {name: s3-credentials}}
---
apiVersion: kbo.kubebench.io/v1alpha1
kind: BackupStorage
metadata: {name: s3-enc}
spec:
  prefix: up-enc
  s3: {endpoint: "http://s3:7070", bucket: kbo, credentialsSecretRef: {name: s3-credentials}}
  encryption: {secretRef: {name: age-keys}}
---
apiVersion: kbo.kubebench.io/v1alpha1
kind: BackupStorage
metadata: {name: nfs}
spec:
  prefix: plain
  nfs: {server: nfs, path: /export/as, mountOptions: ["nfsvers=4.1"]}
---
apiVersion: kbo.kubebench.io/v1alpha1
kind: BackupStorage
metadata: {name: nfs-enc}
spec:
  prefix: enc
  nfs: {server: nfs, path: /export/as, mountOptions: ["nfsvers=4.1"]}
  encryption: {secretRef: {name: age-keys}}
EOF
for s in s3 s3-enc nfs nfs-enc; do wait_for 180 phase_is backupstorage "$s" Ready || fail "storage $s is not ready"; done

log "workload and backups with $from"
sed "s#image: busybox:1.37#image: $busybox_image#" >"$work/app.yaml" <<'EOF'
apiVersion: v1
kind: Namespace
metadata: {name: app}
---
apiVersion: v1
kind: PersistentVolumeClaim
metadata: {name: data, namespace: app}
spec:
  accessModes: [ReadWriteOnce]
  resources: {requests: {storage: 1Gi}}
---
apiVersion: v1
kind: PersistentVolumeClaim
metadata: {name: bulk, namespace: app}
spec:
  accessModes: [ReadWriteOnce]
  resources: {requests: {storage: 1Gi}}
---
apiVersion: v1
kind: ConfigMap
metadata: {name: settings, namespace: app}
data: {mode: upgrade}
---
apiVersion: apps/v1
kind: Deployment
metadata: {name: app, namespace: app}
spec:
  replicas: 1
  strategy: {type: Recreate}
  selector: {matchLabels: {app: app}}
  template:
    metadata: {labels: {app: app}}
    spec:
      securityContext: {runAsUser: 1000, runAsGroup: 1000, fsGroup: 1000, fsGroupChangePolicy: OnRootMismatch}
      containers:
        - name: app
          image: busybox:1.37
          command:
            - sh
            - -c
            - |
              if [ ! -e /data/.initialized ]; then
                mkdir -p /data/dir
                dd if=/dev/urandom of=/data/big.bin bs=1M count=16 2>/dev/null
                echo one > /data/a.txt
                echo two > /data/dir/b.txt && chmod 640 /data/dir/b.txt
                ln -s a.txt /data/link
                touch /data/.initialized
              fi
              [ -e /bulk/blob.bin ] || dd if=/dev/urandom of=/bulk/blob.bin bs=1M count=200 2>/dev/null
              exec sleep infinity
          readinessProbe:
            exec: {command: [test, -e, /bulk/blob.bin]}
          volumeMounts: [{name: data, mountPath: /data}, {name: bulk, mountPath: /bulk}]
      volumes:
        - {name: data, persistentVolumeClaim: {claimName: data}}
        - {name: bulk, persistentVolumeClaim: {claimName: bulk}}
EOF
k apply -f "$work/app.yaml" >/dev/null
k -n app rollout status deploy/app --timeout=180s >/dev/null
# The 200 MiB of "bulk" are copied only by the slow backup.
k -n app annotate pvc bulk kbo.kubebench.io/exclude=true >/dev/null
for s in s3 s3-enc nfs nfs-enc; do
  k apply -f - >/dev/null <<EOF
apiVersion: kbo.kubebench.io/v1alpha1
kind: Backup
metadata: {name: old-$s}
spec:
  storageRef: {name: $s}
  manifests: {includedNamespaces: [app]}
  volumes: {includedNamespaces: [app]}
EOF
done
for s in s3 s3-enc nfs nfs-enc; do
  finished backup "old-$s"
  [[ "$(k get backup "old-$s" -o jsonpath='{.status.formatVersion}')" == 1 ]] || fail "old-$s does not have format 1"
done
k apply -f - >/dev/null <<'EOF'
apiVersion: kbo.kubebench.io/v1alpha1
kind: BackupSchedule
metadata: {name: up}
spec:
  schedule: "@every 1m"
  retention: {keepLast: 3}
  template:
    spec:
      storageRef: {name: s3}
      etcd: {enabled: false}
      manifests: {includedNamespaces: [app]}
      volumes: {includedNamespaces: [app]}
EOF
old_run="$(next_run up)"
echo "scheduled with $from: $old_run"
tree app >"$work/app.tree"
metrics_before="$(k get --raw /api/v1/namespaces/kbo-system/services/kbo-metrics:metrics/proxy/metrics | grep '^kbo_' | sed 's/[{ ].*//' | sort -u)"

log "upgrade while a slow backup runs"
k -n app annotate pvc bulk kbo.kubebench.io/exclude- >/dev/null
k apply -f - >/dev/null <<'EOF'
apiVersion: kbo.kubebench.io/v1alpha1
kind: Backup
metadata: {name: inflight}
spec:
  storageRef: {name: nfs}
  etcd: {enabled: false}
  manifests: {includedNamespaces: [app]}
  volumes:
    includedNamespaces: [app]
    resources: {requests: {cpu: 10m, memory: 64Mi}, limits: {cpu: 10m, memory: 256Mi}}
EOF
# Its own copy of "bulk", not one of the schedule's, slowed down by its
# CPU limit (10m, the smallest CPU quota) to about two minutes.
wait_for 120 item_is inflight bulk phase InProgress || fail "the slow backup does not copy bulk"
# Every phase any Backup shows during and after the upgrade.
(while :; do
  kubectl --kubeconfig "$kc" get backups -o jsonpath='{range .items[*]}{.metadata.name} {.status.phase}{"\n"}{end}' 2>/dev/null
  sleep 2
done) >"$work/phases.txt" &
watcher=$!
upgrade_start=$SECONDS
# --reuse-values (Helm before 3.14 has no --reset-then-reuse-values) keeps
# the old chart's defaults: values the new chart added are unset.
helm upgrade kbo "$root/charts/kbo" -n kbo-system --kubeconfig "$kc" --reuse-values \
  --set image.repository="${new_image%:*}" --set image.tag="${new_image##*:}" --wait --timeout 420s >/dev/null
echo "helm upgrade took $((SECONDS - upgrade_start))s; the slow backup is $(phase backup inflight), its copy of bulk $(item inflight bulk phase)"
k get clusterrole kbo -o json | jq -e '.rules[] | select(.resources | index("pods/exec"))' >/dev/null ||
  fail "the operator may not run hooks after helm upgrade --reuse-values"
k -n kbo-system logs deploy/kbo | grep -m1 'starting manager' || true
# The new manager keeps the gateway of nfs, with the image of $from, while
# the agent of $from copies bulk through it: a new gateway would break the
# upload, and an agent of $from does not wait for a restarting gateway.
wait_for 120 update_waits nfs ||
  fail "storage nfs shows no gateway update waiting for the slow backup, which is $(phase backup inflight): $(k get backupstorage nfs -o jsonpath='{.status.message}')"
waiting="$(k get backupstorage nfs -o jsonpath='{.status.message}')"
echo "nfs: $waiting"
[[ "$waiting" == "A gateway update waits for "*"Backup inflight"* ]] || fail "the message of nfs does not name the slow backup: $waiting"
phase_is backupstorage nfs Ready || fail "storage nfs is $(phase backupstorage nfs) while its update waits"
[[ "$(gateway_image nfs)" == "$old_image" ]] || fail "the gateway of nfs runs $(gateway_image nfs) while the slow backup runs"
# Otherwise the slow backup did not run across the upgrade, and this test
# proved nothing.
item_is inflight bulk phase InProgress || fail "the slow backup copied bulk before the new manager took over: $(item inflight bulk phase)"
wait_for 900 bash -c "kubectl --kubeconfig '$kc' get backup inflight -o jsonpath='{.status.phase}' | grep -qE 'Completed|Failed'" ||
  fail "the slow backup is stuck at $(phase backup inflight)"
phase_is backup inflight Completed || fail "the slow backup is $(phase backup inflight): $(k get backup inflight -o jsonpath='{.status.message}')"
echo "the slow backup of $from completed $((SECONDS - upgrade_start))s after the upgrade began"
k -n app annotate pvc bulk kbo.kubebench.io/exclude=true >/dev/null
# Then every gateway runs the new image: nfs once the slow backup ended, s3
# between two runs of the schedule.
for s in s3 s3-enc nfs nfs-enc; do
  wait_for 300 gateway_updated "$s" ||
    fail "the gateway of $s runs $(gateway_image "$s"): $(k get backupstorage "$s" -o jsonpath='{.status.message}')"
  wait_for 180 phase_is backupstorage "$s" Ready || fail "storage $s is not ready after the upgrade"
done
new_run="$(next_run up)"
echo "scheduled after the upgrade: $new_run"
kill "$watcher"
watcher=""
if grep -E ' (Failed|PartiallyFailed)$' "$work/phases.txt" | sort -u | grep .; then fail "a Backup failed during the upgrade"; fi

log "agents of the current code wait for a restarting gateway"
k -n kbo-system rollout restart deploy/kbo-gateway-nfs >/dev/null
k apply -f - >/dev/null <<'EOF'
apiVersion: kbo.kubebench.io/v1alpha1
kind: Backup
metadata: {name: gateway-restart}
spec:
  storageRef: {name: nfs}
  etcd: {enabled: false}
  manifests: {includedNamespaces: [app]}
  volumes: {includedNamespaces: [app]}
EOF
finished backup gateway-restart
for b in old-s3 old-s3-enc old-nfs old-nfs-enc; do phase_is backup "$b" Completed || fail "$b is $(phase backup "$b") after the upgrade"; done
# The retention of the current code prunes the scheduled backup of the old
# version like any other, data included.
if ! k get backup "$old_run" >/dev/null 2>&1; then
  # shellcheck disable=SC2046
  wait_for 60 bash -c "! '$work/kbo' storage show '$old_run' $(flags s3)" || fail "the data of the pruned $old_run is still in the storage"
  echo "the retention pruned $old_run of $from with its data"
fi

log "old backups after the upgrade"
copy_nfs
for s in s3 s3-enc nfs nfs-enc; do
  # shellcheck disable=SC2046 # the flags are words
  "$work/kbo" storage verify "old-$s" $(flags "$s") "${age[@]}" >/dev/null || fail "old-$s does not verify"
  # shellcheck disable=SC2046
  "$work/kbo" storage download "old-$s" volume/app/data -o "$work/old-$s.tar" $(flags "$s") "${age[@]}"
  [[ "$(tar -xOf "$work/old-$s.tar" big.bin | sha256sum | cut -c1-64)" == "$(grep '^./big.bin ' "$work/app.tree" | awk '{print $NF}')" ]] ||
    fail "big.bin of old-$s differs"
done
echo "the four backups of $from verify and download"
for s in s3-enc nfs; do
  k apply -f - >/dev/null <<EOF
apiVersion: kbo.kubebench.io/v1alpha1
kind: Restore
metadata: {name: from-old-$s}
spec:
  backupRef: {name: old-$s}
  includedNamespaces: [app]
  namespaceMapping: {app: app-$s}
EOF
done
for s in s3-enc nfs; do
  finished restore "from-old-$s"
  k -n "app-$s" rollout status deploy/app --timeout=300s >/dev/null
  diff -u "$work/app.tree" <(tree "app-$s") || fail "the tree restored from old-$s differs"
done
echo "old-s3-enc and old-nfs restore with the current code"

log "the schedule switches to incremental copies"
k patch backupschedule up --type merge -p '{"spec":{"fullEvery":3,"template":{"spec":{"volumes":{"incremental":{"mode":"Auto"}}}}}}' >/dev/null
k -n app exec deploy/app -- sh -c 'echo changed > /data/a.txt; echo new > /data/new.txt'
r1="$(next_run up)"
k -n app exec deploy/app -- sh -c 'echo again >> /data/new.txt'
r2="$(next_run up)"
for b in "$r1" "$r2"; do
  echo "$b: data $(item "$b" data type) depth $(item "$b" data depth) stored $(item "$b" data storedBytes) parent $(item "$b" data parent); format $(k get backup "$b" -o jsonpath='{.status.formatVersion}')"
done
# A copy of the current code has a file index whatever its mode, so the
# first incremental copy may be based on a full copy taken after the
# upgrade; never on one of the old version, which has none.
inc=""
for b in "$r1" "$r2"; do
  [[ "$(item "$b" data type)" == Incremental ]] || continue
  inc=$b
  parent="$(item "$b" data parent)"
  [[ "$(k get backup "$parent" -o jsonpath='{.status.version}')" != "${from#v}" ]] || fail "$b is incremental on $parent of $from"
  [[ "$(k get backup "$b" -o jsonpath='{.status.formatVersion}')" == 2 ]] || fail "$b does not have format 2"
done
[[ -n "$inc" ]] || fail "neither $r1 nor $r2 is incremental"
r2=$inc

log "$from refuses format 2"
# shellcheck disable=SC2046
if out="$("$work/kbo-old" storage verify "$r2" $(flags s3) 2>&1)"; then fail "kbo $from verified a format-2 backup: $out"; fi
echo "kbo $from: $out"
grep -q 'format 2' <<<"$out" || fail "kbo $from does not say why it refuses $r2"
# shellcheck disable=SC2046
if out="$("$work/kbo-old" storage download "$r2" volume/app/data -o "$work/r2.tar" $(flags s3) 2>&1)"; then fail "kbo $from downloaded a format-2 backup"; fi
grep -q 'format 2' <<<"$out" || fail "kbo $from does not say why it refuses to download $r2: $out"

log "metrics and alerts"
metrics="$(k get --raw /api/v1/namespaces/kbo-system/services/kbo-metrics:metrics/proxy/metrics)"
missing="$(comm -23 <(echo "$metrics_before") <(grep '^kbo_' <<<"$metrics" | sed 's/[{ ].*//' | sort -u))"
[[ -z "$missing" ]] || fail "series of $from are gone after the upgrade: $missing"
grep -q '^kbo_backup_last_success_timestamp_seconds{schedule="up",storage="s3"}' <<<"$metrics" || fail "no last-success metric of schedule up"
grep -q '^kbo_storage_ready{storage="nfs-enc",type="NFS"} 1' <<<"$metrics" || fail "kbo_storage_ready of nfs-enc is not 1"
helm template kbo "$root/charts/kbo" --kube-version 1.35.0 --set prometheusRule.enabled=true --set prometheusRule.maxBackupAgeSeconds=120 \
  --show-only templates/prometheusrule.yaml |
  python3 -c 'import sys, yaml; d = yaml.safe_load(sys.stdin); yaml.safe_dump({"groups": d["spec"]["groups"]}, sys.stdout)' >"$work/rules.yaml"
k create namespace monitoring >/dev/null
k -n monitoring create configmap prometheus --from-file=rules.yaml="$work/rules.yaml" \
  --from-literal=prometheus.yml="$(printf '%s\n' 'global: {scrape_interval: 10s, evaluation_interval: 10s}' \
    'rule_files: [/etc/prometheus/rules.yaml]' \
    'scrape_configs: [{job_name: kbo, static_configs: [{targets: ["kbo-metrics.kbo-system:8080"]}]}]')" >/dev/null
k apply -f - >/dev/null <<EOF
apiVersion: v1
kind: Pod
metadata: {name: prometheus, namespace: monitoring, labels: {app: prometheus}}
spec:
  containers:
    - name: prometheus
      image: $prom_image
      args: [--config.file=/etc/prometheus/prometheus.yml]
      ports: [{name: http, containerPort: 9090}]
      volumeMounts: [{name: config, mountPath: /etc/prometheus}]
  volumes: [{name: config, configMap: {name: prometheus}}]
---
apiVersion: v1
kind: Service
metadata: {name: prometheus, namespace: monitoring}
spec:
  selector: {app: prometheus}
  ports: [{name: http, port: 9090, targetPort: http}]
---
apiVersion: v1
kind: Namespace
metadata: {name: hookfail}
---
apiVersion: v1
kind: PersistentVolumeClaim
metadata: {name: data, namespace: hookfail}
spec:
  accessModes: [ReadWriteOnce]
  resources: {requests: {storage: 1Gi}}
---
apiVersion: v1
kind: Pod
metadata:
  name: app
  namespace: hookfail
  annotations: {kbo.kubebench.io/pre-backup: "exit 3"}
spec:
  containers:
    - {name: app, image: $busybox_image, command: [sleep, infinity], volumeMounts: [{name: data, mountPath: /data}]}
  volumes: [{name: data, persistentVolumeClaim: {claimName: data}}]
---
apiVersion: kbo.kubebench.io/v1alpha1
kind: BackupSchedule
metadata: {name: hookfail}
spec:
  schedule: "@every 1m"
  template:
    spec:
      storageRef: {name: s3}
      etcd: {enabled: false}
      manifests: {enabled: false}
      volumes: {includedNamespaces: [hookfail]}
EOF
k -n monitoring wait --for=condition=Ready pod/prometheus --timeout=180s >/dev/null
prom() { k get --raw "/api/v1/namespaces/monitoring/services/prometheus:http/proxy/api/v1/$1"; }
wait_for 240 bash -c "kubectl --kubeconfig '$kc' get backups -l kbo.kubebench.io/schedule=hookfail -o jsonpath='{.items[*].status.phase}' | grep -qE 'PartiallyFailed|Failed'" ||
  fail "the schedule hookfail did not fail partially"
hook_exit="$(k get backups -l kbo.kubebench.io/schedule=hookfail -o json | jq -r '[.items[].status.volumes.hooks[]?.preBackup.exitCode] | map(select(. != null)) | first')"
[[ "$hook_exit" == 3 ]] || { k get backups -l kbo.kubebench.io/schedule=hookfail -o json | jq '.items[].status.volumes'; fail "the hook did not run (exit code $hook_exit, want 3)"; }
[[ "$(prom rules | jq -r '[.data.groups[].rules[] | .health] | unique | join(",")')" == ok ]] || { prom rules; fail "an alert rule is not healthy"; }
alerts() { prom alerts | jq -r '.data.alerts[] | "\(.labels.alertname) \(.labels.schedule // .labels.storage) \(.state)"' | sort; }
wait_for 240 bash -c "kubectl --kubeconfig '$kc' get --raw /api/v1/namespaces/monitoring/services/prometheus:http/proxy/api/v1/alerts | grep -q KboBackupFailed" ||
  fail "KboBackupFailed is not raised"
wait_for 240 bash -c "kubectl --kubeconfig '$kc' get --raw /api/v1/namespaces/monitoring/services/prometheus:http/proxy/api/v1/alerts | jq -e '.data.alerts[] | select(.labels.alertname == \"KboScheduleNeverSucceeded\" and .labels.schedule == \"hookfail\" and .state == \"firing\")'" ||
  fail "KboScheduleNeverSucceeded does not fire for hookfail"
alerts
! alerts | grep -qE ' (up|s3|s3-enc|nfs|nfs-enc) ' || fail "an alert about a healthy schedule or storage"

log "PASS"
