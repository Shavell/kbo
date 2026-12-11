#!/usr/bin/env bash
# End-to-end test of kbo on a kubeadm cluster: a kind cluster (kind builds
# its nodes with kubeadm: etcd is a static Pod with kubeadm's PKI) with one
# control-plane node and one worker, and an S3-compatible server in a
# container on the cluster's Docker network.
#
#   1. a namespace with a claim of kind's local-path provisioner is backed
#      up, deleted and restored; the volume content and a Secret are back;
#   2. a Backup of the datastore detects kubeadm, takes the etcd snapshot
#      on the control-plane node, and the snapshot passes "kbo storage
#      verify" and "etcdutl snapshot status" of the cluster's own etcd
#      image;
#   3. the snapshot is restored with the kubeadm procedure of
#      docs/deployment.md "Restoring the datastore", run in the node
#      containers: the ConfigMap made before the backup is back, the one
#      made after it is gone, etcd has its own name and peer URL again,
#      and the Backup, which the snapshot holds unfinished, takes its
#      finished status from the storage. Its agent Job, running in the
#      snapshot, goes, and the stored snapshot stays the same bytes.
#
# Usage: test/e2e/kubeadm.sh [--keep]     (--keep leaves the cluster and the server running)
# Needs: docker, kind (KIND, default "kind" on PATH), kubectl, helm, go,
# curl. Nothing outside the names prefixed "kbo-e2e-kubeadm"
# (KBO_E2E_PREFIX) is created or touched: the cluster, its node
# containers, its Docker network, the S3 container and the image. kind
# and every kubectl and helm call use the test's own kubeconfig, never the
# default one. KBO_E2E_API_PORT pins the host port of the API server.
set -Eeuo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
prefix="${KBO_E2E_PREFIX:-kbo-e2e-kubeadm}"
work="$(mktemp -d)"
keep=0
[[ "${1:-}" == "--keep" ]] && keep=1
kind="${KIND:-kind}"
# The node image of kind v0.33.0 for Kubernetes v1.37.0, by digest as its
# release notes require.
node_image="${KIND_NODE_IMAGE:-kindest/node:v1.37.0@sha256:a1ed56cfb0e7b93589bdf97c8cd566405a265939e3620fc4f5de89adff580ae5}"
image="${KBO_E2E_IMAGE:-$prefix:e2e}"
s3_image="${S3_IMAGE:-versity/versitygw:v1.11.0}"
access_key=kbokubeadmaccesskey1
secret_key=kbokubeadmsecretkey00000000000000000001
node="$prefix-control-plane"
# Every kubectl and helm call of this script uses this file.
export KUBECONFIG="$work/kubeconfig"
# kind puts its nodes on this Docker network instead of its shared "kind".
export KIND_EXPERIMENTAL_DOCKER_NETWORK=$prefix

log() { printf '\n=== %s\n' "$*"; }
fail() { printf 'FAIL: %s\n' "$*" >&2; exit 1; }

cleanup() {
  local status=$?
  if ((status != 0)) && [[ -s "$KUBECONFIG" ]]; then
    log "diagnostics"
    kubectl get kbo,jobs,pods -A -o wide 2>&1 | tail -60 || true
    kubectl -n kbo-system logs deploy/kbo --tail=60 2>&1 || true
    kubectl -n kbo-system logs -l app.kubernetes.io/managed-by=kbo --all-containers --tail=20 --prefix 2>&1 || true
  fi
  if ((keep)); then
    echo "kept: cluster $prefix (KUBECONFIG=$KUBECONFIG), container $prefix-s3, files in $work"
  else
    "$kind" delete cluster --name "$prefix" --kubeconfig "$KUBECONFIG" >/dev/null 2>&1 || true
    docker rm -f "$prefix-s3" >/dev/null 2>&1 || true
    docker network rm "$prefix" >/dev/null 2>&1 || true
    docker rmi "$image" >/dev/null 2>&1 || true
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

# phase_is <kind> <name> <phase>
phase_is() { [[ "$(kubectl get "$1" "$2" -o jsonpath='{.status.phase}')" == "$3" ]]; }

# finished <kind> <name> [seconds]: waits for a final phase and fails unless Completed.
finished() {
  wait_for "${3:-300}" bash -c "kubectl get $1 $2 -o jsonpath='{.status.phase}' | grep -qE 'Completed|Failed'" ||
    fail "$1 $2 did not finish"
  phase_is "$1" "$2" Completed || { kubectl get "$1" "$2" -o yaml; fail "$1 $2 is $(kubectl get "$1" "$2" -o jsonpath='{.status.phase}')"; }
}

# on_node <command>: runs a shell command as root in the control-plane node.
on_node() { docker exec "$node" bash -c "$1"; }

log "cluster, image and S3 server"
"$kind" version
# The image builds while kind creates the cluster.
docker build -q --build-arg VERSION=e2e -t "$image" "$root" >"$work/build.log" 2>&1 &
build=$!
go build -o "$work/kbo" "$root/cmd/kbo"
{
  printf 'kind: Cluster\napiVersion: kind.x-k8s.io/v1alpha4\n'
  if [[ -n "${KBO_E2E_API_PORT:-}" ]]; then
    printf 'networking:\n  apiServerAddress: 127.0.0.1\n  apiServerPort: %s\n' "$KBO_E2E_API_PORT"
  fi
  printf 'nodes:\n  - role: control-plane\n  - role: worker\n'
} >"$work/kind.yaml"
"$kind" create cluster --name "$prefix" --image "$node_image" --config "$work/kind.yaml" \
  --kubeconfig "$KUBECONFIG" --wait 300s
chmod 600 "$KUBECONFIG"
kubectl wait --for=condition=Ready nodes --all --timeout=180s >/dev/null
# The workload pulls its image while kbo is installed.
kubectl apply -f "$root/test/e2e/workload.yaml" >/dev/null

docker run -d --name "$prefix-s3" --network "$prefix" --network-alias s3 \
  -e ROOT_ACCESS_KEY=$access_key -e ROOT_SECRET_KEY=$secret_key --tmpfs /data:rw,size=1g \
  "$s3_image" --port :7070 posix /data >/dev/null
s3_ip="$(docker inspect "$prefix-s3" --format "{{(index .NetworkSettings.Networks \"$prefix\").IPAddress}}")"
wait_for 60 curl -sf -o /dev/null --aws-sigv4 "aws:amz:us-east-1:s3" --user "$access_key:$secret_key" -X PUT "http://$s3_ip:7070/kbo"
export AWS_ACCESS_KEY_ID=$access_key AWS_SECRET_ACCESS_KEY=$secret_key
storage_flags=(--s3-endpoint "http://$s3_ip:7070" --s3-bucket kbo --prefix kubeadm)

wait "$build" || { cat "$work/build.log"; fail "the image did not build"; }
"$kind" load docker-image "$image" --name "$prefix" >/dev/null

log "install kbo"
kubectl create namespace kbo-system >/dev/null
kubectl label namespace kbo-system pod-security.kubernetes.io/enforce=privileged >/dev/null
helm install kbo "$root/charts/kbo" -n kbo-system --kubeconfig "$KUBECONFIG" \
  --set image.repository="${image%:*}" --set image.tag="${image##*:}" --set image.pullPolicy=Never \
  --wait --timeout 300s >/dev/null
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
  prefix: kubeadm
  s3: {endpoint: "http://s3:7070", bucket: kbo, credentialsSecretRef: {name: s3-credentials}}
EOF
wait_for 180 phase_is backupstorage s3 Ready || fail "storage s3 is not ready"

log "a namespace with a claim: back up, delete, restore"
kubectl -n shop rollout status deploy/web --timeout=180s >/dev/null
wait_for 60 kubectl -n shop exec deploy/web -- test -s /data/sub/blob.sha256
want_sum="$(kubectl -n shop exec deploy/web -- cat /data/sub/blob.sha256 | cut -c1-64)"
kubectl apply -f - >/dev/null <<'EOF'
apiVersion: kbo.kubebench.io/v1alpha1
kind: Backup
metadata: {name: shop}
spec:
  storageRef: {name: s3}
  etcd: {enabled: false}
  manifests: {includedNamespaces: [shop]}
  volumes: {includedNamespaces: [shop]}
EOF
finished backup shop
[[ "$(kubectl get backup shop -o jsonpath='{.status.volumes.items[0].phase}')" == Completed ]] || fail "the claim was not copied"
kubectl delete namespace shop --wait --timeout=180s >/dev/null
kubectl apply -f - >/dev/null <<'EOF'
apiVersion: kbo.kubebench.io/v1alpha1
kind: Restore
metadata: {name: shop}
spec:
  backupRef: {name: shop}
  includedNamespaces: [shop]
EOF
finished restore shop
kubectl -n shop rollout status deploy/web --timeout=180s >/dev/null
got_sum="$(kubectl -n shop exec deploy/web -- sha256sum /data/sub/blob.bin | cut -c1-64)"
[[ "$got_sum" == "$want_sum" ]] || fail "restored volume content differs: $got_sum != $want_sum"
[[ "$(kubectl -n shop get secret api-key -o jsonpath='{.data.key}' | base64 -d)" == s3cr3t ]] || fail "the Secret was not restored"

log "datastore: back up"
kubectl create configmap before --from-literal=k=v >/dev/null
kubectl apply -f - >/dev/null <<'EOF'
apiVersion: kbo.kubebench.io/v1alpha1
kind: Backup
metadata: {name: datastore}
spec: {storageRef: {name: s3}, manifests: {enabled: false}, volumes: {enabled: false}}
EOF
finished backup datastore
kubectl create configmap after --from-literal=k=v >/dev/null
etcd_status() { kubectl get backup datastore -o jsonpath="{.status.etcd.$1}"; }
[[ "$(etcd_status phase)" == Completed ]] || fail "the etcd part is $(etcd_status phase): $(etcd_status message)"
[[ "$(etcd_status datastore)" == Etcd ]] || fail "the datastore is $(etcd_status datastore), want Etcd"
[[ "$(etcd_status node)" == "$node" ]] || fail "the snapshot was taken on $(etcd_status node), want $node"
distribution="$(kubectl get backup datastore -o jsonpath='{.status.cluster.distribution}')"
[[ "$distribution" == kubeadm ]] || fail "the cluster's distribution is \"$distribution\", want kubeadm"
# The descriptor of the snapshot records the distribution the agent ran for.
curl -sf --aws-sigv4 "aws:amz:us-east-1:s3" --user "$access_key:$secret_key" \
  "http://$s3_ip:7070/kbo/kubeadm/backups/datastore/etcd/artifact.json" | grep -q '"distribution": *"Kubeadm"' ||
  fail "the snapshot's descriptor does not name the Kubeadm distribution"
"$work/kbo" storage show datastore "${storage_flags[@]}"
"$work/kbo" storage verify datastore "${storage_flags[@]}"
"$work/kbo" storage download datastore etcd -o "$work/snapshot.db" "${storage_flags[@]}"

# etcdutl and etcdctl of the etcd image the cluster runs, copied out of the
# node's image store.
etcd_image="$(kubectl -n kube-system get pods -l component=etcd -o jsonpath='{.items[0].spec.containers[0].image}')"
echo "etcd image: $etcd_image"
on_node "mkdir -p /mnt/etcd-image && ctr -n k8s.io images mount '$etcd_image' /mnt/etcd-image >/dev/null &&
  cp /mnt/etcd-image/usr/local/bin/etcdutl /mnt/etcd-image/usr/local/bin/etcdctl /usr/local/bin/ &&
  ctr -n k8s.io images unmount --rm /mnt/etcd-image >/dev/null"
docker cp "$work/snapshot.db" "$node:/root/snapshot.db" >/dev/null
on_node "etcdutl version | head -1 && etcdutl snapshot status /root/snapshot.db -w table"

log "datastore: restore (the kubeadm procedure of docs/deployment.md)"
# 1. Stop the API server and etcd.
on_node 'mkdir -p /root/manifests-stopped &&
  mv /etc/kubernetes/manifests/kube-apiserver.yaml /etc/kubernetes/manifests/etcd.yaml /root/manifests-stopped/'
# shellcheck disable=SC2016 # expanded in the node
wait_for 120 on_node '[ -z "$(crictl ps -q --name "^(etcd|kube-apiserver)$")" ]' || fail "etcd and the API server did not stop"
# 2. Restore the snapshot as the same member, its revisions moved on.
# shellcheck disable=SC2016 # expanded in the node
on_node 'm=/root/manifests-stopped/etcd.yaml
  name=$(sed -n "s/.*--name=//p" $m)
  peer=$(sed -n "s/.*--initial-advertise-peer-urls=//p" $m)
  etcdutl snapshot restore /root/snapshot.db --data-dir /var/lib/etcd-restored \
    --name "$name" --initial-cluster "$name=$peer" --initial-advertise-peer-urls "$peer" \
    --bump-revision 1000000000 --mark-compacted' >"$work/etcdutl-restore.log" 2>&1 ||
  { cat "$work/etcdutl-restore.log"; fail "etcdutl snapshot restore failed"; }
# 3. Put it in the place of the data directory and start both again.
on_node 'mv /var/lib/etcd /var/lib/etcd-before-restore && mv /var/lib/etcd-restored /var/lib/etcd &&
  mv /root/manifests-stopped/etcd.yaml /root/manifests-stopped/kube-apiserver.yaml /etc/kubernetes/manifests/'
wait_for 300 kubectl get --raw /readyz || fail "the API server did not come back"
# 4. Restart the kubelet on every node.
for n in "$node" "$prefix-worker"; do
  docker exec "$n" systemctl restart kubelet
done

log "datastore: check"
wait_for 60 kubectl get configmap before || fail "the ConfigMap made before the backup is missing"
! kubectl get configmap after >/dev/null 2>&1 || fail "the ConfigMap made after the backup still exists"
# shellcheck disable=SC2016 # expanded in the node
on_node 'etcdctl --endpoints https://127.0.0.1:2379 --cacert /etc/kubernetes/pki/etcd/ca.crt \
  --cert /etc/kubernetes/pki/etcd/healthcheck-client.crt --key /etc/kubernetes/pki/etcd/healthcheck-client.key \
  member list' >"$work/members.txt"
grep -q "started, $node, https://[0-9.]*:2380," "$work/members.txt" ||
  fail "etcd is not the member it was: $(cat "$work/members.txt")"
wait_for 240 phase_is backup datastore Completed ||
  fail "the Backup is $(kubectl get backup datastore -o jsonpath='{.status.phase}') after the restore, want Completed"
# The agent Job, running in the snapshot, goes; nothing replaced the
# stored snapshot.
wait_for 120 bash -c "[ -z \"\$(kubectl get jobs -A -l kbo.kubebench.io/backup=datastore -o jsonpath='{.items[*].status.active}')\" ]" ||
  fail "the agent Job of the restored run still runs"
"$work/kbo" storage download datastore etcd -o "$work/snapshot-after.db" "${storage_flags[@]}"
cmp -s "$work/snapshot.db" "$work/snapshot-after.db" || fail "the stored snapshot changed after the restore"
"$work/kbo" storage verify datastore "${storage_flags[@]}"
kubectl wait --for=condition=Ready nodes --all --timeout=180s >/dev/null
kubectl -n shop rollout status deploy/web --timeout=180s >/dev/null

log "PASS"
