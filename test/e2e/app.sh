#!/usr/bin/env bash
# End-to-end test of application backups (spec.applications) on a
# throwaway k3d cluster with an S3-compatible server in a container:
#
#   1. a local Helm chart (test/e2e/app-chart: a Deployment, a Secret, a
#      ConfigMap, a claim and a Service) is installed as the release
#      "shop", next to a Deployment of the same namespace that is not part
#      of it, and a StatefulSet "db" with two replicas in "db";
#   2. a Backup of the release stores its objects, its storage Secret and
#      its claim, and nothing of the unrelated Deployment; a Backup of the
#      StatefulSet stores the claims of both replicas;
#   3. the namespace "shop" is deleted and restored: the objects and the
#      claim's data are back, "helm list" shows the release, "helm upgrade"
#      works, and the unrelated Deployment stays gone;
#   4. the namespace "db" is deleted and restored: both replicas run on
#      their own data again;
#   5. a restore of the release with a namespace mapping is refused.
#
# Usage: test/e2e/app.sh [--keep]
# Needs: docker, k3d, kubectl, helm, jq, curl. Nothing outside the names
# prefixed "kbo-e2e-app" (KBO_E2E_PREFIX) is created or touched; every
# kubectl and helm call names the kubeconfig of the test cluster.
# KBO_E2E_API_PORT pins the host port of the API server.

set -Eeuo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
e2e="$root/test/e2e"
prefix="${KBO_E2E_PREFIX:-kbo-e2e-app}"
network=$prefix
work="$(mktemp -d)"
kc="$work/kubeconfig"
keep=0
[[ "${1:-}" == "--keep" ]] && keep=1
image="${KBO_E2E_IMAGE:-$prefix:e2e}"
k3s_image="${K3S_IMAGE:-rancher/k3s:v1.35.5-k3s1}"
s3_image="${S3_IMAGE:-versity/versitygw:v1.11.0}"
# The keys of test/e2e/app-storage.yaml.
access_key=kboappaccesskey00001
secret_key=kboappsecretkey0000000000000000000000001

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
# it is want (Completed by default).
finished() {
  local want="${3:-Completed}" deadline=$((SECONDS + 300))
  until [[ "$(phase "$1" "$2")" =~ ^(Completed|PartiallyFailed|Failed)$ ]]; do
    ((SECONDS < deadline)) || fail "$1 $2 did not finish"
    sleep 3
  done
  [[ "$(phase "$1" "$2")" == "$want" ]] || { k get "$1" "$2" -o yaml; fail "$1 $2 is $(phase "$1" "$2"), want $want"; }
}

# claims <backup>: the claims the backup copied, "<namespace>/<name>" sorted.
claims() { k get backup "$1" -o json | jq -r '[.status.volumes.items[] | "\(.namespace)/\(.name)"] | sort | join(" ")'; }

# delete_namespace <name>: deletes a namespace and waits until it is gone.
delete_namespace() {
  k delete namespace "$1" --wait=false >/dev/null
  wait_for 180 bash -c "! kubectl --kubeconfig '$kc' get namespace '$1'" || fail "namespace $1 is not deleted"
}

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
k apply -f "$e2e/app-storage.yaml" >/dev/null
wait_for 180 bash -c "[[ \$(kubectl --kubeconfig '$kc' get backupstorage s3 -o jsonpath='{.status.phase}') == Ready ]]" || fail "storage s3 is not ready"

log "applications"
h install shop "$e2e/app-chart" -n shop --create-namespace --wait --timeout 300s >/dev/null
# A label of the namespace the release depends on: it comes back with the
# Namespace object of the closure.
k label namespace shop pod-security.kubernetes.io/warn=baseline >/dev/null
k apply -f "$e2e/app-workloads.yaml" >/dev/null
k -n shop rollout status deploy/unrelated --timeout=180s >/dev/null
k -n db rollout status statefulset/db --timeout=300s >/dev/null
k -n shop exec deploy/shop-web -- sh -c 'echo "release data" > /data/file'
for i in 0 1; do
  [[ "$(k -n db exec "db-$i" -- cat /data/ordinal)" == "db-$i" ]] || fail "db-$i did not write its ordinal"
done

log "backup of the Helm release"
k apply -f "$e2e/app-backups.yaml" >/dev/null
finished backup app-release
k get backup app-release -o jsonpath='{.status.applications}' | jq .
[[ "$(claims app-release)" == "shop/shop-data" ]] || fail "app-release copied the claims $(claims app-release), want shop/shop-data"
objects="$(k get backup app-release -o jsonpath='{.status.applications[0].objects}')"
for kind in ConfigMap=1 Deployment=1 Namespace=1 PersistentVolumeClaim=1 Secret=2 Service=1; do
  [[ ", $objects," == *", $kind,"* ]] || fail "app-release stored $objects, want $kind"
done
[[ "$(k get backup app-release -o jsonpath='{.status.applications[0].claims}')" == 1 ]] || fail "app-release does not record its claim"
[[ "$(k get backup app-release -o jsonpath='{.status.etcd}')" == "" ]] || fail "app-release took a datastore snapshot"

log "backup of the StatefulSet"
finished backup app-sts
[[ "$(claims app-sts)" == "db/data-db-0 db/data-db-1" ]] || fail "app-sts copied the claims $(claims app-sts), want both replicas'"
k get backup app-sts -o jsonpath='{.status.applications[0].objects}{"\n"}'

log "restore of the Helm release after its namespace was deleted"
delete_namespace shop
k apply -f "$e2e/app-restores.yaml" -l name=app-release >/dev/null
finished restore app-release
k -n shop rollout status deploy/shop-web --timeout=180s >/dev/null
[[ "$(k -n shop exec deploy/shop-web -- cat /data/file)" == "release data" ]] || fail "the claim's data is not restored"
[[ "$(k -n shop exec deploy/shop-web -- printenv message)" == hello ]] || fail "the ConfigMap is not restored"
[[ "$(k -n shop exec deploy/shop-web -- printenv token)" == app-token ]] || fail "the Secret is not restored"
k -n shop get service shop-web >/dev/null || fail "the Service is not restored"
[[ "$(k get namespace shop -o jsonpath='{.metadata.labels.pod-security\.kubernetes\.io/warn}')" == baseline ]] ||
  fail "the namespace is restored without its labels"
if k -n shop get deployment unrelated >/dev/null 2>&1 || k -n shop get configmap unrelated >/dev/null 2>&1; then
  fail "the restore brought back what is not part of the release"
fi
h list -n shop -o json | jq -e '.[] | select(.name == "shop" and .status == "deployed")' >/dev/null ||
  fail "helm list does not show the release: $(h list -n shop -a 2>&1)"
h upgrade shop "$e2e/app-chart" -n shop --set message=upgraded --wait --timeout 300s >/dev/null || fail "helm upgrade failed"
[[ "$(h list -n shop -o json | jq -r '.[] | select(.name == "shop") | .revision')" == 2 ]] || fail "the upgrade is not revision 2"
k -n shop rollout status deploy/shop-web --timeout=180s >/dev/null
[[ "$(k -n shop get configmap shop-config -o jsonpath='{.data.message}')" == upgraded ]] || fail "the upgrade did not change the ConfigMap"
[[ "$(k -n shop exec deploy/shop-web -- cat /data/file)" == "release data" ]] || fail "the upgrade lost the claim's data"
echo "release restored, listed and upgraded"

log "restore of the StatefulSet after its namespace was deleted"
delete_namespace db
k apply -f "$e2e/app-restores.yaml" -l name=app-sts >/dev/null
finished restore app-sts
k -n db rollout status statefulset/db --timeout=300s >/dev/null
for i in 0 1; do
  [[ "$(k -n db exec "db-$i" -- cat /data/ordinal)" == "db-$i" ]] || fail "db-$i does not run on its own data"
done
echo "both replicas run on their restored claims"

log "a namespace mapping that would move the release is refused"
k apply -f "$e2e/app-restores.yaml" -l name=app-release-mapped >/dev/null
deadline=$((SECONDS + 300))
until [[ "$(phase restore app-release-mapped)" =~ ^(Completed|PartiallyFailed|Failed)$ ]]; do
  ((SECONDS < deadline)) || fail "restore app-release-mapped did not finish"
  sleep 3
done
[[ "$(phase restore app-release-mapped)" != Completed ]] || fail "the mapped restore completed"
k get restore app-release-mapped -o yaml | grep -q "would move the storage of Helm releases" ||
  { k get restore app-release-mapped -o yaml; fail "the mapped restore does not say why it was refused"; }
if k -n shop-copy get secrets -o name 2>/dev/null | grep -q sh.helm.release; then
  fail "the mapped restore moved the release's storage"
fi

log "PASS"
