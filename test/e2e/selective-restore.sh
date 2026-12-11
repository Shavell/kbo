#!/usr/bin/env bash
# End-to-end test of selective restores on a throwaway k3d cluster with an
# S3-compatible server in a container (test/e2e/selective-workload.yaml,
# test/e2e/selective-runs.yaml):
#
#   1. an application with a claim of several files and directories and a
#      few objects is backed up in full, then incrementally after changes
#      (a file changed, one deleted, one added);
#   2. two files are damaged and a ConfigMap the application reads is
#      deleted; the ConfigMap alone is restored, and nothing else changes;
#   3. the two files are restored in place from the chain (one from each
#      copy) and one of them also into another claim below a directory:
#      the checksums equal the backup, every other file keeps its inode
#      and modification time, the other claim holds just that file; the
#      two volume agents share the restore's bandwidth equally (the object
#      restore of step 2 runs at the smallest bandwidth);
#   4. an object and a path the backup lacks (a file the chain deleted)
#      are reported and nothing is written; a directory restored without
#      overwrite into a claim that has part of it keeps what is there; the
#      full copy still restores the file the chain deleted.
#
# Usage: test/e2e/selective-restore.sh [--keep]
# Needs: docker, k3d, kubectl, helm, jq, curl. Nothing outside the names
# prefixed "kbo-e2e-sel" (KBO_E2E_PREFIX) is created or touched; every
# kubectl and helm call names the kubeconfig of the test cluster.
# KBO_E2E_API_PORT pins the host port of the API server.

set -Eeuo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
e2e="$root/test/e2e"
prefix="${KBO_E2E_PREFIX:-kbo-e2e-sel}"
network=$prefix
work="$(mktemp -d)"
kc="$work/kubeconfig"
keep=0
[[ "${1:-}" == "--keep" ]] && keep=1
image="${KBO_E2E_IMAGE:-$prefix:e2e}"
k3s_image="${K3S_IMAGE:-rancher/k3s:v1.35.5-k3s1}"
s3_image="${S3_IMAGE:-versity/versitygw:v1.11.0}"
# The keys of test/e2e/selective-workload.yaml.
access_key=kboselaccesskey00001
secret_key=kboselsecretkey0000000000000000000000001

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
    echo "kept: cluster $prefix-a, kubeconfig $kc"
  else
    k3d cluster delete "$prefix-a" >/dev/null 2>&1 || true
    docker rm -f "$prefix-s3" >/dev/null 2>&1 || true
    docker network rm "$network" >/dev/null 2>&1 || true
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

# finished <kind> <name> [want]: waits for a final phase and fails unless
# it matches want (Completed by default; a regular expression).
finished() {
  local want="${3:-Completed}" deadline=$((SECONDS + 300))
  until [[ "$(phase "$1" "$2")" =~ ^(Completed|PartiallyFailed|Failed)$ ]]; do
    ((SECONDS < deadline)) || fail "$1 $2 did not finish"
    sleep 3
  done
  [[ "$(phase "$1" "$2")" =~ ^($want)$ ]] || { k get "$1" "$2" -o yaml; fail "$1 $2 is $(phase "$1" "$2"), want $want"; }
}

# run <kind> <name> [want]: applies the backup or restore of that name
# from test/e2e/selective-runs.yaml and waits for it.
run() {
  k apply -f "$e2e/selective-runs.yaml" -l "name=$2" >/dev/null
  finished "$1" "$2" "${3:-Completed}"
}

# item <restore> <claim> <field>: a field of the restore's volume item.
item() { k get restore "$1" -o json | jq -r ".status.volumes.items[] | select(.name == \"$2\") | .$3 // empty"; }

# scale <deployment> <replicas>: scales a Deployment of "sel" and waits
# until its pods run, or until none is left.
scale() {
  k -n sel scale "deploy/$1" --replicas="$2" >/dev/null
  if (($2 > 0)); then
    k -n sel rollout status "deploy/$1" --timeout=180s >/dev/null
  else
    wait_for 120 bash -c "[[ -z \$(kubectl --kubeconfig '$kc' -n sel get pods -l app=$1 -o name) ]]" || fail "the pods of $1 did not end"
  fi
}

# state <deployment> <dir>: a line per file and link below dir of the
# Deployment's pod: path, inode, modification time, and the checksum of a
# file or the target of a link.
state() {
  # shellcheck disable=SC2016 # expanded by the shell in the pod
  k -n sel exec "deploy/$1" -- sh -c '
    cd "$1" && find . ! -type d | sort | while read -r p; do
      if [ -L "$p" ]; then echo "$p $(stat -c "%i %Y" "$p") -> $(readlink "$p")"
      else echo "$p $(stat -c "%i %Y" "$p") $(sha256sum "$p" | cut -c1-64)"; fi
    done' sh "$2"
}

# entries <dir>: every path below dir of the claim "compare", sorted.
entries() { k -n sel exec deploy/inspect -- sh -c "cd '$1' && find . -mindepth 1 | sort"; }

# sum <state file> <path>: the checksum of a path in a state.
sum() { awk -v p="./$2" '$1 == p { print $4 }' "$1"; }

log "image and S3 server"
docker build -q --build-arg VERSION=e2e -t "$image" "$root" >/dev/null
docker network create "$network" >/dev/null
docker run -d --name "$prefix-s3" --network "$network" --network-alias s3 \
  -e ROOT_ACCESS_KEY=$access_key -e ROOT_SECRET_KEY=$secret_key --tmpfs /data:rw,size=1g \
  "$s3_image" --port :7070 posix /data >/dev/null
s3_ip="$(docker inspect "$prefix-s3" --format "{{(index .NetworkSettings.Networks \"$network\").IPAddress}}")"
wait_for 60 curl -sf -o /dev/null --aws-sigv4 "aws:amz:us-east-1:s3" --user "$access_key:$secret_key" -X PUT "http://$s3_ip:7070/kbo"

log "cluster"
port_args=()
[[ -n "${KBO_E2E_API_PORT:-}" ]] && port_args=(--api-port "127.0.0.1:$KBO_E2E_API_PORT")
k3d cluster create "$prefix-a" --image "$k3s_image" --servers 1 --agents 0 --no-lb --network "$network" "${port_args[@]}" \
  --kubeconfig-update-default=false --kubeconfig-switch-context=false --wait --timeout 300s >/dev/null
k3d kubeconfig get "$prefix-a" >"$kc"
chmod 600 "$kc"
k3d image import "$image" -c "$prefix-a" >/dev/null
k create namespace kbo-system >/dev/null
k label namespace kbo-system pod-security.kubernetes.io/enforce=privileged >/dev/null
h install kbo "$root/charts/kbo" -n kbo-system \
  --set image.repository="${image%:*}" --set image.tag="${image##*:}" --set image.pullPolicy=Never \
  --wait --timeout 420s >/dev/null
k apply -f "$e2e/selective-workload.yaml" >/dev/null
wait_for 180 bash -c "[[ \$(kubectl --kubeconfig '$kc' get backupstorage s3 -o jsonpath='{.status.phase}') == Ready ]]" || fail "storage s3 is not ready"
k -n sel rollout status deploy/app --timeout=180s >/dev/null
wait_for 60 k -n sel exec deploy/app -- test -e /data/.initialized || fail "the workload did not write its data"
app() { k -n sel exec deploy/app -- sh -c "$1"; }

log "a full and an incremental backup"
run backup sel-full
app 'echo "alpha v2" > /data/a.txt; rm /data/b.txt; echo foxtrot > /data/dir/f.txt'
run backup sel-inc
copy="$(k get backup sel-inc -o json | jq -r '.status.volumes.items[] | select(.name == "data") | "\(.type) \(.parent)"')"
[[ "$copy" == "Incremental sel-full" ]] || fail "the copy of sel-inc is \"$copy\", want Incremental on sel-full"
state app /data >"$work/backup.state"

log "damage: two files and an object"
app 'echo garbage > /data/a.txt; echo garbage > /data/dir/deep/d.txt'
other_version="$(k -n sel get configmap other -o jsonpath='{.metadata.resourceVersion}')"
k -n sel delete configmap settings >/dev/null
state app /data >"$work/damaged.state"

log "restore of the object alone"
run restore sel-object
[[ "$(k -n sel get configmap settings -o jsonpath='{.data.colour}/{.data.size}')" == blue/large ]] || fail "the ConfigMap is not restored"
[[ "$(k -n sel get configmap other -o jsonpath='{.metadata.resourceVersion}')" == "$other_version" ]] || fail "the restore changed another object"
[[ "$(k get restore sel-object -o jsonpath='{.status.manifests.created}')" == 1 ]] || fail "sel-object created $(k get restore sel-object -o jsonpath='{.status.manifests.created}') objects, want 1"
[[ -z "$(k get restore sel-object -o jsonpath='{.status.volumes}')" ]] || fail "sel-object restored volumes"
state app /data | diff -u "$work/damaged.state" - || fail "the object restore changed the volume"
echo "the ConfigMap is back, nothing else changed"

log "restore of the two files in place and into another claim"
scale app 0
k apply -f "$e2e/selective-runs.yaml" -l name=sel-files >/dev/null
# The restore's 512Ki, split between its two volume agents.
wait_for 120 bash -c "[[ \$(kubectl --kubeconfig '$kc' get jobs -n sel -l kbo.kubebench.io/restore=sel-files -o name | wc -l) == 2 ]]" ||
  fail "the two volume agents of sel-files did not start"
shares="$(k get jobs -n sel -l kbo.kubebench.io/restore=sel-files -o json | jq -r '[.items[].metadata.annotations["kbo.kubebench.io/bandwidth"]] | join(" ")')"
[[ "$shares" == "256Ki 256Ki" ]] || fail "the volume agents of sel-files have the bandwidth shares \"$shares\", want 256Ki each"
echo "two volume agents at 256Ki each"
finished restore sel-files
[[ "$(item sel-files data files)" == 2 ]] || fail "sel-files restored $(item sel-files data files) entries into data, want 2"
[[ "$(item sel-files compare sourceClaim)" == data ]] || fail "the item of compare does not name its source claim"
scale app 1
state app /data >"$work/repaired.state"
for p in a.txt dir/deep/d.txt; do
  [[ -n "$(sum "$work/backup.state" "$p")" && "$(sum "$work/repaired.state" "$p")" == "$(sum "$work/backup.state" "$p")" ]] ||
    fail "$p has the checksum $(sum "$work/repaired.state" "$p"), want $(sum "$work/backup.state" "$p")"
done
[[ "$(app 'cat /data/a.txt')" == "alpha v2" ]] || fail "a.txt is not the newest version of the chain"
[[ "$(app 'stat -c %a /data/dir/deep/d.txt')" == 640 ]] || fail "d.txt did not get its mode back"
# Every other file and link: the same inode, time and contents.
diff -u <(grep -v -e '^\./a\.txt ' -e '^\./dir/deep/d\.txt ' "$work/damaged.state") \
  <(grep -v -e '^\./a\.txt ' -e '^\./dir/deep/d\.txt ' "$work/repaired.state") || fail "the restore rewrote files it was not asked for"
[[ "$(wc -l <"$work/repaired.state")" -gt 8 ]] || fail "the volume holds too few files: $(cat "$work/repaired.state")"
echo "$(wc -l <"$work/repaired.state") files and links: 2 repaired, the others untouched"
scale inspect 1
[[ "$(entries /compare | tr '\n' ' ')" == "./restored ./restored/dir ./restored/dir/deep ./restored/dir/deep/d.txt " ]] ||
  fail "the claim compare holds $(entries /compare | tr '\n' ' ')"
[[ "$(state inspect /compare | awk '{print $4}')" == "$(sum "$work/backup.state" dir/deep/d.txt)" ]] || fail "d.txt in compare differs from the backup"
scale inspect 0

log "what the backup does not hold"
run restore sel-missing 'PartiallyFailed|Failed'
k get restore sel-missing -o jsonpath='{.status.message}{"\n"}'
[[ "$(k get restore sel-missing -o jsonpath='{.status.manifests.failed}')" == 1 ]] || fail "the missing object is not counted as failed"
[[ "$(item sel-missing compare phase)" == Failed && "$(item sel-missing compare message)" == *'nothing at "b.txt"'* ]] ||
  fail "the path the chain deleted: $(item sel-missing compare phase) $(item sel-missing compare message)"
k get restore sel-missing -o yaml | grep -q "no such object" || fail "the restore does not say which object is missing"

log "a directory without overwrite into a claim that has part of it"
run restore sel-keep
[[ "$(item sel-keep compare files)" == 2 && "$(item sel-keep compare skippedFiles)" == 3 ]] ||
  fail "sel-keep restored $(item sel-keep compare files) and skipped $(item sel-keep compare skippedFiles), want 2 (c.txt, f.txt) and 3 (dir, dir/deep, d.txt)"
run restore sel-full-file
scale inspect 1
[[ "$(entries /compare | tr '\n' ' ')" == "./from-full ./from-full/b.txt ./restored ./restored/dir ./restored/dir/c.txt ./restored/dir/deep ./restored/dir/deep/d.txt ./restored/dir/f.txt " ]] ||
  fail "the claim compare holds $(entries /compare | tr '\n' ' ')"
[[ "$(k -n sel exec deploy/inspect -- cat /compare/from-full/b.txt)" == bravo ]] || fail "b.txt of the full copy is not restored"
[[ "$(k -n sel exec deploy/inspect -- cat /compare/restored/dir/f.txt)" == foxtrot ]] || fail "f.txt of the incremental copy is not restored"
scale inspect 0
k get restores

log "PASS"
