#!/usr/bin/env bash
# End-to-end test of the datastore restore procedures of docs/deployment.md
# on throwaway k3d clusters, one with the SQLite datastore and one with
# embedded etcd:
#
#   1. back up the datastore with kbo; create a ConfigMap afterwards;
#   2. download the snapshot with "kbo storage download";
#   3. restore it the documented way: SQLite by replacing state.db while
#      the server is stopped, etcd with k3s --cluster-reset;
#   4. check that the cluster is back at the backup (the ConfigMap made
#      before it exists, the one made after it does not) and that the
#      Backup, which the snapshot holds unfinished, takes its finished
#      status from the storage instead of failing or deleting its data.
#
# Usage: test/e2e/datastore-restore.sh [--keep]
# Needs: docker, k3d, kubectl, helm, go. Creates only objects whose names
# start with the prefix (KBO_E2E_PREFIX, default kbo-dsr). KBO_E2E_API_PORT
# pins the API server ports of the clusters to it and the next port.
set -Eeuo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
prefix="${KBO_E2E_PREFIX:-kbo-dsr}"
network=$prefix
work="$(mktemp -d)"
keep=0
[[ "${1:-}" == "--keep" ]] && keep=1
image="${KBO_E2E_IMAGE:-ghcr.io/shavell/kbo:e2e}"
k3s_image="${K3S_IMAGE:-rancher/k3s:v1.35.5-k3s1}"
s3_image="${S3_IMAGE:-versity/versitygw:v1.11.0}"
access_key=kbodsraccesskey00001
secret_key=kbodsrsecretkey000000000000000000000001

log() { printf '\n=== %s\n' "$*"; }
fail() { printf 'FAIL: %s\n' "$*" >&2; exit 1; }

cleanup() {
  local status=$?
  if ((status != 0)) && [[ -n "${KUBECONFIG:-}" ]]; then
    kubectl get kbo -o wide 2>&1 || true
    kubectl -n kbo-system logs deploy/kbo --tail=40 2>&1 || true
  fi
  if ((keep)); then
    echo "kept: clusters $prefix-sqlite $prefix-etcd, files in $work"
  else
    k3d cluster delete "$prefix-sqlite" "$prefix-etcd" >/dev/null 2>&1 || true
    docker rm -f "$prefix-s3" >/dev/null 2>&1 || true
    docker network rm "$network" >/dev/null 2>&1 || true
    # The clusters' data directories belong to root inside the nodes.
    docker run --rm --entrypoint find -v "$work:/work" "$k3s_image" /work -mindepth 1 -delete >/dev/null 2>&1 || true
    rm -rf "$work" 2>/dev/null || true
  fi
  exit "$status"
}
trap cleanup EXIT

wait_for() {
  local deadline=$((SECONDS + $1)); shift
  until "$@" >/dev/null 2>&1; do
    ((SECONDS < deadline)) || return 1
    sleep 3
  done
}

log "image and S3 server"
docker build -q --build-arg VERSION=e2e -t "$image" "$root" >/dev/null
go build -o "$work/kbo" "$root/cmd/kbo"
docker network create "$network" >/dev/null
docker run -d --name "$prefix-s3" --network "$network" --network-alias s3 \
  -e ROOT_ACCESS_KEY=$access_key -e ROOT_SECRET_KEY=$secret_key --tmpfs /data:rw,size=1g \
  "$s3_image" --port :7070 posix /data >/dev/null
s3_ip="$(docker inspect "$prefix-s3" --format "{{(index .NetworkSettings.Networks \"$network\").IPAddress}}")"
wait_for 60 curl -sf -o /dev/null --aws-sigv4 "aws:amz:us-east-1:s3" --user "$access_key:$secret_key" -X PUT "http://$s3_ip:7070/kbo"
export AWS_ACCESS_KEY_ID=$access_key AWS_SECRET_ACCESS_KEY=$secret_key
storage_flags=(--s3-endpoint "http://$s3_ip:7070" --s3-bucket kbo)

# cluster <name> [k3d args...]: a one-server cluster whose server data
# directory and k3s drop-in configuration directory are on the host.
cluster() {
  local name=$1; shift
  local port_args=() offset=0
  [[ $name == etcd ]] && offset=1
  [[ -n "${KBO_E2E_API_PORT:-}" ]] && port_args=(--api-port "127.0.0.1:$((KBO_E2E_API_PORT + offset))")
  mkdir -p "$work/$name/db" "$work/$name/conf"
  k3d cluster create "$prefix-$name" --image "$k3s_image" --servers 1 --agents 0 --no-lb --network "$network" "${port_args[@]}" \
    -v "$work/$name/db:/var/lib/rancher/k3s/server/db@server:0" \
    -v "$work/$name/conf:/etc/rancher/k3s/config.yaml.d@server:0" \
    --kubeconfig-update-default=false --kubeconfig-switch-context=false --wait --timeout 300s "$@" >/dev/null
  refresh_kubeconfig "$name"
  k3d image import "$image" -c "$prefix-$name" >/dev/null
  kubectl create namespace kbo-system >/dev/null
  kubectl label namespace kbo-system pod-security.kubernetes.io/enforce=privileged >/dev/null
  helm install kbo "$root/charts/kbo" -n kbo-system --kubeconfig "$KUBECONFIG" \
    --set image.repository="${image%:*}" --set image.tag="${image##*:}" --set image.pullPolicy=Never \
    --wait --timeout 420s >/dev/null
  kubectl apply -f - >/dev/null <<EOF
apiVersion: v1
kind: Secret
metadata: {name: s3, namespace: kbo-system}
stringData: {accessKeyId: $access_key, secretAccessKey: $secret_key}
---
apiVersion: kbo.kubebench.io/v1alpha1
kind: BackupStorage
metadata: {name: s3}
spec: {prefix: $name, s3: {endpoint: "http://s3:7070", bucket: kbo, credentialsSecretRef: {name: s3}}}
EOF
  wait_for 180 bash -c "[ \"\$(kubectl get backupstorage s3 -o jsonpath='{.status.phase}')\" = Ready ]" ||
    fail "storage of $name is not ready"
}

refresh_kubeconfig() {
  k3d kubeconfig get "$prefix-$1" >"$work/$1.kubeconfig"
  chmod 600 "$work/$1.kubeconfig"
  export KUBECONFIG="$work/$1.kubeconfig"
}

# back_up <name> <datastore>: backs up the datastore, makes a ConfigMap
# after it and downloads the snapshot to $work/<name>/db/kbo-snapshot.db.
back_up() {
  kubectl create configmap before --from-literal=k=v >/dev/null
  kubectl apply -f - >/dev/null <<'EOF'
apiVersion: kbo.kubebench.io/v1alpha1
kind: Backup
metadata: {name: datastore}
spec: {storageRef: {name: s3}, manifests: {enabled: false}, volumes: {enabled: false}}
EOF
  wait_for 300 bash -c "kubectl get backup datastore -o jsonpath='{.status.phase}' | grep -q Completed" ||
    fail "the backup of $1 did not complete"
  [[ "$(kubectl get backup datastore -o jsonpath='{.status.etcd.datastore}')" == "$2" ]] || fail "datastore of $1 is not $2"
  kubectl create configmap after --from-literal=k=v >/dev/null
  "$work/kbo" storage download datastore etcd -o "$work/$1/db/kbo-snapshot.db" "${storage_flags[@]}" --prefix "$1"
}

# check <name>: the cluster is back at the backup, and the Backup is
# Completed with its data intact.
check() {
  wait_for 180 kubectl get --raw /readyz || fail "the API server of $1 did not come back"
  wait_for 60 kubectl get configmap before || fail "$1: the ConfigMap made before the backup is missing"
  ! kubectl get configmap after >/dev/null 2>&1 || fail "$1: the ConfigMap made after the backup still exists"
  wait_for 240 bash -c "[ \"\$(kubectl get backup datastore -o jsonpath='{.status.phase}')\" = Completed ]" ||
    fail "$1: the Backup is $(kubectl get backup datastore -o jsonpath='{.status.phase}') after the restore, want Completed"
  "$work/kbo" storage verify datastore "${storage_flags[@]}" --prefix "$1"
}

log "SQLite: back up"
cluster sqlite
back_up sqlite SQLite
log "SQLite: restore (replace state.db while the server is stopped)"
k3d cluster stop "$prefix-sqlite" >/dev/null
db="$work/sqlite/db"
mv "$db/state.db" "$db/state.db.before"
rm -f "$db/state.db-wal" "$db/state.db-shm"
mv "$db/kbo-snapshot.db" "$db/state.db"
k3d cluster start "$prefix-sqlite" >/dev/null
refresh_kubeconfig sqlite
check sqlite

log "etcd: back up"
cluster etcd --k3s-arg "--cluster-init@server:0"
back_up etcd Etcd
log "etcd: restore (k3s --cluster-reset with the snapshot)"
node="k3d-$prefix-etcd-server-0"
k3d cluster stop "$prefix-etcd" >/dev/null
printf 'cluster-reset: true\ncluster-reset-restore-path: /var/lib/rancher/k3s/server/db/kbo-snapshot.db\n' \
  >"$work/etcd/conf/90-restore.yaml"
docker start "$node" >/dev/null
wait_for 300 bash -c "docker logs $node 2>&1 | grep -q 'restart without --cluster-reset'" || fail "k3s did not reset the cluster"
rm -f "$work/etcd/conf/90-restore.yaml"
k3d cluster stop "$prefix-etcd" >/dev/null
k3d cluster start "$prefix-etcd" >/dev/null
refresh_kubeconfig etcd
check etcd

log "PASS"
