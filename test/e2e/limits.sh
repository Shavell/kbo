#!/usr/bin/env bash
# End-to-end test of the limits of a run (spec.bandwidth, the resources of
# each part, spec.priorityClassName, spec.compression) on a throwaway k3d
# cluster with a storage of type pvc (test/e2e/limits.yaml):
#
#   1. the chart is installed with agents.resources and
#      agents.priorityClassName of its own; a claim holds 200 MiB of
#      random data;
#   2. a Backup of that claim at 10Mi: its agent pod carries the share
#      (the whole limit), the run's priority class and the resources of
#      spec.volumes; the gateway receives the archive at about 10 MiB/s,
#      so the run takes about 20 s;
#   3. a Restore of it into another namespace at 10Mi: its agent pod has
#      the operator's priority class and the resources of spec.volumes;
#      the gateway sends the archive at about 10 MiB/s, and the restored
#      data is the backed-up data;
#   4. a Backup of the manifests and both claims at 30Mi: its three agents
#      start together and get 10Mi each, with the operator's defaults;
#   5. a Backup with less than 64Ki is refused.
#
# Usage: test/e2e/limits.sh [--keep]
# Needs: docker, k3d, kubectl, helm, jq. Nothing outside the names
# prefixed "kbo-e2e-limits" (KBO_E2E_PREFIX) is created or touched; every
# kubectl and helm call names the kubeconfig of the test cluster.
# KBO_E2E_API_PORT pins the host port of the API server.

set -Eeuo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
e2e="$root/test/e2e"
prefix="${KBO_E2E_PREFIX:-kbo-e2e-limits}"
network=$prefix
work="$(mktemp -d)"
kc="$work/kubeconfig"
keep=0
[[ "${1:-}" == "--keep" ]] && keep=1
image="${KBO_E2E_IMAGE:-$prefix:e2e}"
k3s_image="${K3S_IMAGE:-rancher/k3s:v1.35.5-k3s1}"
mib=1048576

log() { printf '\n=== %s\n' "$*"; }
fail() { printf 'FAIL: %s\n' "$*" >&2; exit 1; }
k() { kubectl --kubeconfig "$kc" "$@"; }
h() { helm --kubeconfig "$kc" "$@"; }

cleanup() {
  local status=$?
  if ((status != 0)) && [[ -f "$kc" ]]; then
    log "diagnostics"
    k get kbo,jobs,pods -A -o wide 2>&1 | tail -40 || true
    k get backups,restores -o yaml 2>&1 | grep -E '^  name:|phase:|message:' | head -60 || true
    k -n kbo-system logs deploy/kbo --tail=80 2>&1 || true
  fi
  if ((keep)); then
    echo "kept: cluster $prefix, kubeconfig $kc"
  else
    k3d cluster delete "$prefix" >/dev/null 2>&1 || true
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

phase() { k get "$1" "$2" -o jsonpath='{.status.phase}' 2>/dev/null; }

# finished <kind> <name>: waits for a final phase and fails unless it is
# Completed.
finished() {
  local deadline=$((SECONDS + 300))
  until [[ "$(phase "$1" "$2")" =~ ^(Completed|PartiallyFailed|Failed)$ ]]; do
    ((SECONDS < deadline)) || fail "$1 $2 did not finish"
    sleep 2
  done
  [[ "$(phase "$1" "$2")" == Completed ]] || { k get "$1" "$2" -o yaml; fail "$1 $2 is $(phase "$1" "$2")"; }
}

# step <name>: applies the objects of a step of test/e2e/limits.yaml.
step() { k apply -f "$e2e/limits.yaml" -l "e2e-step=$1" >/dev/null; }

# seconds <duration>: a duration as the gateway logs it ("20.512s",
# "1m2.5s") in seconds.
seconds() {
  local minutes=0 rest=$1
  if [[ $rest =~ ^([0-9]+)m([0-9.]+)s$ ]]; then
    minutes=${BASH_REMATCH[1]} rest=${BASH_REMATCH[2]}
  elif [[ $rest =~ ^([0-9.]+)s$ ]]; then
    rest=${BASH_REMATCH[1]}
  else
    fail "unexpected duration $1"
  fi
  awk -v m="$minutes" -v s="$rest" 'BEGIN { printf "%.3f", m * 60 + s }'
}

# transfer <method> <subject>: the gateway's log line of the transfer of
# the first chunk of a volume archive by the agent with that subject.
transfer() {
  k -n kbo-system logs deploy/kbo-gateway-pvc --tail=-1 |
    jq -c --arg m "$1" --arg s "$2" \
      'select(.msg == "request" and .method == $m and .subject == $s and (.path | endswith("/data.tar.zst.00000")))' |
    tail -1
}

# within <value> <low> <high>: whether low <= value <= high.
within() { awk -v v="$1" -v lo="$2" -v hi="$3" 'BEGIN { exit !(v >= lo && v <= hi) }'; }

# check_pod <namespace> <selector> <bandwidth> <bytes per second>
# <priority class> <resources>: waits for the pod of an agent and checks
# its share of the bandwidth (annotation and environment), its priority
# class and its resources.
check_pod() {
  local ns=$1 selector=$2 bandwidth=$3 bytes=$4 class=$5 resources=$6 pod got
  wait_for 120 bash -c "kubectl --kubeconfig '$kc' -n '$ns' get pods -l '$selector' -o name | grep -q ." ||
    fail "no agent pod $selector in $ns"
  pod="$(k -n "$ns" get pods -l "$selector" -o json | jq -c '.items[0]')"
  got="$(jq -r '.metadata.annotations["kbo.kubebench.io/bandwidth"] // ""' <<<"$pod")"
  [[ "$got" == "$bandwidth" ]] || fail "$selector: bandwidth annotation $got, want $bandwidth"
  got="$(jq -r '.spec.containers[0].env[] | select(.name == "KBO_BANDWIDTH") | .value' <<<"$pod")"
  [[ "$got" == "$bytes" ]] || fail "$selector: KBO_BANDWIDTH=$got, want $bytes"
  got="$(jq -r '.spec.priorityClassName // ""' <<<"$pod")"
  [[ "$got" == "$class" ]] || fail "$selector: priority class $got, want $class"
  got="$(jq -cS '.spec.containers[0].resources' <<<"$pod")"
  [[ "$got" == "$(jq -cS . <<<"$resources")" ]] || fail "$selector: resources $got, want $resources"
  echo "$selector: bandwidth $bandwidth, priority class $class (priority $(jq -r .spec.priority <<<"$pod")), resources $got"
}

log "image and cluster"
docker build -q --build-arg VERSION=e2e -t "$image" "$root" >/dev/null
docker network create "$network" >/dev/null
port_args=()
[[ -n "${KBO_E2E_API_PORT:-}" ]] && port_args=(--api-port "127.0.0.1:$KBO_E2E_API_PORT")
k3d cluster create "$prefix" --image "$k3s_image" --servers 1 --agents 0 --no-lb --network "$network" "${port_args[@]}" \
  --kubeconfig-update-default=false --kubeconfig-switch-context=false --wait --timeout 300s >/dev/null
k3d kubeconfig get "$prefix" >"$kc"
chmod 600 "$kc"
k3d image import "$image" -c "$prefix" >/dev/null
k create namespace kbo-system >/dev/null
k label namespace kbo-system pod-security.kubernetes.io/enforce=privileged >/dev/null
default_resources='{"requests": {"cpu": "60m", "memory": "70Mi"}, "limits": {"memory": "900Mi"}}'
h install kbo "$root/charts/kbo" -n kbo-system \
  --set image.repository="${image%:*}" --set image.tag="${image##*:}" --set image.pullPolicy=Never \
  --set agents.resources.requests.cpu=60m --set agents.resources.requests.memory=70Mi \
  --set agents.resources.limits.memory=900Mi --set agents.priorityClassName=kbo-agents \
  --wait --timeout 420s >/dev/null
step setup
wait_for 180 bash -c "[[ \$(kubectl --kubeconfig '$kc' get backupstorage pvc -o jsonpath='{.status.phase}') == Ready ]]" ||
  fail "storage pvc is not ready"
k -n data rollout status deploy/filler --timeout=300s >/dev/null
wait_for 300 k -n data exec deploy/filler -- test -s /big/random.sha256 || fail "the filler did not write its data"
want_sum="$(k -n data exec deploy/filler -- cat /big/random.sha256)"

log "a backup at 10Mi"
step backup
check_pod data kbo.kubebench.io/backup=limited 10Mi 10485760 kbo-backup \
  '{"requests": {"cpu": "100m", "memory": "96Mi"}, "limits": {"cpu": "1", "memory": "512Mi"}}'
finished backup limited
stored="$(k get backup limited -o json | jq '.status.volumes.items[] | select(.name == "big") | .storedBytes')"
line="$(transfer PUT backup/limited/volume/data/big)"
[[ -n "$line" ]] || fail "the gateway logged no upload of the archive"
took="$(seconds "$(jq -r .duration <<<"$line")")"
rate="$(awk -v b="$stored" -v s="$took" -v m="$mib" 'BEGIN { printf "%.2f", b / s / m }')"
run="$(k get backup limited -o json | jq '(.status.completionTime | fromdate) - (.status.startTime | fromdate)')"
echo "backup: $((stored / mib)) MiB uploaded in $took s: $rate MiB/s at a limit of 10 MiB/s; the run took $run s"
within "$rate" 8 10.6 || fail "the backup uploaded at $rate MiB/s, want about 10"
within "$run" 19 90 || fail "the backup took $run s, want about 20"

log "a restore at 10Mi"
step restore
check_pod restored kbo.kubebench.io/restore=limited-restore 10Mi 10485760 kbo-agents \
  '{"requests": {"cpu": "150m", "memory": "80Mi"}, "limits": {"memory": "640Mi"}}'
finished restore limited-restore
line="$(transfer GET restore/limited-restore/volume/restored/big)"
[[ -n "$line" ]] || fail "the gateway logged no download of the archive"
sent="$(jq -r .sent <<<"$line")"
took="$(seconds "$(jq -r .duration <<<"$line")")"
rate="$(awk -v b="$sent" -v s="$took" -v m="$mib" 'BEGIN { printf "%.2f", b / s / m }')"
echo "restore: $((sent / mib)) MiB sent in $took s: $rate MiB/s at a limit of 10 MiB/s"
# The gateway is done when the last bytes are in the socket buffers, a
# little before the agent has read them.
within "$rate" 8 11 || fail "the restore downloaded at $rate MiB/s, want about 10"
step verify
wait_for 120 bash -c "[[ \$(kubectl --kubeconfig '$kc' -n restored get pod checker -o jsonpath='{.status.phase}') == Succeeded ]]" ||
  fail "the checker did not finish"
got_sum="$(k -n restored logs checker)"
[[ "$got_sum" == "$want_sum" ]] || fail "the restored data has SHA-256 $got_sum, want $want_sum"

log "a backup of three agents at 30Mi"
step split
wait_for 120 bash -c "[[ \$(kubectl --kubeconfig '$kc' get jobs -A -l kbo.kubebench.io/backup=split -o name | wc -l) == 3 ]]" ||
  fail "the three agents of split did not start"
jobs="$(k get jobs -A -l kbo.kubebench.io/backup=split -o json)"
jq -r '.items[] | "\(.metadata.labels["app.kubernetes.io/component"]) \(.metadata.annotations["kbo.kubebench.io/volume"] // "-"): \(.metadata.annotations["kbo.kubebench.io/bandwidth"])"' <<<"$jobs"
[[ "$(jq -r '[.items[].metadata.annotations["kbo.kubebench.io/bandwidth"]] | unique | join(" ")' <<<"$jobs")" == 10Mi ]] ||
  fail "the agents of split do not share 30Mi equally"
[[ "$(jq -r '[.items[].spec.template.spec.priorityClassName] | unique | join(" ")' <<<"$jobs")" == kbo-agents ]] ||
  fail "the agents of split do not have the operator's priority class"
[[ "$(jq -cS '[.items[].spec.template.spec.containers[0].resources] | unique' <<<"$jobs")" == "$(jq -ncS --argjson r "$default_resources" '[$r]')" ]] ||
  fail "the agents of split do not have the operator's resources"
finished backup split

log "a bandwidth below 64Ki"
if out="$(k apply --dry-run=server -f "$e2e/limits.yaml" -l e2e-step=refused 2>&1)"; then
  fail "a Backup with a bandwidth of 1Ki was accepted"
fi
[[ "$out" == *"bandwidth must be at least 64Ki"* ]] || fail "unexpected refusal: $out"

log "PASS"
