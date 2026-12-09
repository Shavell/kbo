#!/usr/bin/env bash
# End-to-end test of kbo on throwaway k3d clusters, with an S3-compatible
# server and an NFS server in containers on the same Docker network.
#
#   1. cluster "a" (SQLite datastore): install the chart, back up a workload
#      with a local-path volume to S3 and to NFS, delete its namespace and
#      restore it; check the volume content and the restored objects;
#   2. a schedule with retention prunes its old backups, data included;
#   3. cluster "b" (embedded etcd): the same storage imports the backups of
#      "a"; restore into a mapped namespace; back up the etcd datastore and
#      check the snapshot with "kbo storage verify".
#
# Usage: test/e2e/run.sh [--keep]     (--keep leaves clusters and servers running)
# Needs: docker, k3d, kubectl, helm, go. The NFS server loads the host's
# nfsd kernel module (it runs privileged). Nothing outside the names
# prefixed "kbo-e2e" is created or touched; the default kubeconfig is never used.
set -Eeuo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
prefix=kbo-e2e
network=$prefix
work="$(mktemp -d)"
keep=0
[[ "${1:-}" == "--keep" ]] && keep=1
image="${KBO_E2E_IMAGE:-ghcr.io/shavell/kbo:e2e}"
k3s_image="${K3S_IMAGE:-rancher/k3s:v1.35.5-k3s1}"
s3_image="${S3_IMAGE:-versity/versitygw:v1.11.0}"
access_key=kboe2eaccesskey00001
secret_key=kboe2esecretkey0000000000000000000000001

log() { printf '\n=== %s\n' "$*"; }
fail() { printf 'FAIL: %s\n' "$*" >&2; exit 1; }

cleanup() {
  local status=$?
  if ((status != 0)); then
    log "diagnostics"
    for c in a b; do
      [[ -f "$work/$c.kubeconfig" ]] || continue
      KUBECONFIG="$work/$c.kubeconfig" kubectl get kbo,jobs,pods -A -o wide 2>&1 | tail -40 || true
      KUBECONFIG="$work/$c.kubeconfig" kubectl -n kbo-system logs deploy/kbo --tail=60 2>&1 || true
    done
  fi
  if ((keep)); then
    echo "kept: clusters $prefix-a $prefix-b, kubeconfigs in $work"
  else
    k3d cluster delete "$prefix-a" "$prefix-b" >/dev/null 2>&1 || true
    docker rm -f "$prefix-s3" "$prefix-nfs" >/dev/null 2>&1 || true
    docker volume rm "$prefix-nfs" >/dev/null 2>&1 || true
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

# phase_is <kind> <name> <phase>
phase_is() { [[ "$(kubectl get "$1" "$2" -o jsonpath='{.status.phase}')" == "$3" ]]; }

# finished <kind> <name>: waits for a final phase and fails unless Completed.
finished() {
  wait_for "${3:-300}" bash -c "kubectl get $1 $2 -o jsonpath='{.status.phase}' | grep -qE 'Completed|Failed'" ||
    fail "$1 $2 did not finish"
  phase_is "$1" "$2" Completed || { kubectl get "$1" "$2" -o yaml; fail "$1 $2 is $(kubectl get "$1" "$2" -o jsonpath='{.status.phase}')"; }
}

log "image and servers"
docker build -q --build-arg VERSION=e2e -t "$image" "$root" >/dev/null
docker build -q -t "$prefix-nfs:latest" "$root/test/e2e/nfs-server" >/dev/null
docker network create "$network" >/dev/null
docker run -d --name "$prefix-s3" --network "$network" --network-alias s3 \
  -e ROOT_ACCESS_KEY=$access_key -e ROOT_SECRET_KEY=$secret_key --tmpfs /data:rw,size=2g \
  "$s3_image" --port :7070 posix /data >/dev/null
docker volume create "$prefix-nfs" >/dev/null
docker run -d --name "$prefix-nfs" --network "$network" --network-alias nfs --privileged \
  -v "$prefix-nfs:/nfsroot" "$prefix-nfs:latest" >/dev/null
wait_for 60 docker exec "$prefix-nfs" test -d /nfsroot/export/as
docker exec "$prefix-nfs" chown 65532:65532 /nfsroot/export/as
s3_ip="$(docker inspect "$prefix-s3" --format "{{(index .NetworkSettings.Networks \"$network\").IPAddress}}")"
# The bucket, through the S3 API itself.
wait_for 60 curl -sf -o /dev/null --aws-sigv4 "aws:amz:us-east-1:s3" --user "$access_key:$secret_key" -X PUT "http://$s3_ip:7070/kbo"

go build -o "$work/kbo" "$root/cmd/kbo"
export AWS_ACCESS_KEY_ID=$access_key AWS_SECRET_ACCESS_KEY=$secret_key

# cluster <name> [k3s args...]: creates a cluster and installs the chart.
cluster() {
  local name=$1; shift
  k3d cluster create "$prefix-$name" --image "$k3s_image" --servers 1 --agents 1 --no-lb --network "$network" \
    --kubeconfig-update-default=false --kubeconfig-switch-context=false --wait --timeout 300s "$@" >/dev/null
  k3d kubeconfig get "$prefix-$name" >"$work/$name.kubeconfig"
  k3d image import "$image" -c "$prefix-$name" >/dev/null
  export KUBECONFIG="$work/$name.kubeconfig"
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
  prefix: e2e
  s3: {endpoint: "http://s3:7070", bucket: kbo, credentialsSecretRef: {name: s3-credentials}}
EOF
  wait_for 180 phase_is backupstorage s3 Ready || fail "storage s3 is not ready"
}

log "cluster a: SQLite datastore"
cluster a
kubectl apply -f "$root/test/e2e/workload.yaml" >/dev/null
kubectl -n shop rollout status deploy/web --timeout=180s >/dev/null
wait_for 60 kubectl -n shop exec deploy/web -- test -s /data/sub/blob.sha256
want_sum="$(kubectl -n shop exec deploy/web -- cat /data/sub/blob.sha256 | cut -c1-64)"

kubectl apply -f - >/dev/null <<'EOF'
apiVersion: kbo.kubebench.io/v1alpha1
kind: BackupStorage
metadata: {name: nfs}
spec:
  nfs: {server: nfs, path: /export/as, mountOptions: ["nfsvers=4.1"]}
---
apiVersion: kbo.kubebench.io/v1alpha1
kind: Backup
metadata: {name: full}
spec:
  storageRef: {name: s3}
EOF
wait_for 180 phase_is backupstorage nfs Ready || fail "storage nfs is not ready"
kubectl apply -f - >/dev/null <<'EOF'
apiVersion: kbo.kubebench.io/v1alpha1
kind: Backup
metadata: {name: to-nfs}
spec:
  storageRef: {name: nfs}
  etcd: {enabled: false}
  manifests: {includedNamespaces: [shop]}
  volumes: {includedNamespaces: [shop]}
EOF
finished backup full
finished backup to-nfs
[[ "$(kubectl get backup full -o jsonpath='{.status.etcd.datastore}')" == SQLite ]] || fail "the datastore of cluster a is not SQLite"
"$work/kbo" storage verify full --s3-endpoint "http://$s3_ip:7070" --s3-bucket kbo --prefix e2e
"$work/kbo" storage download full manifests -o "$work/manifests.tar" --s3-endpoint "http://$s3_ip:7070" --s3-bucket kbo --prefix e2e
tar -xOf "$work/manifests.tar" namespaces/shop/apps/deployments/web.yaml >"$work/web.yaml"
for field in resourceVersion uid creationTimestamp managedFields "status:"; do
  ! grep -q "$field" "$work/web.yaml" || fail "the stored Deployment still has $field"
done
docker exec "$prefix-nfs" test -s /nfsroot/export/as/backups/to-nfs/kbo-backup.json || fail "no index on the NFS export"
metrics="$(kubectl get --raw /api/v1/namespaces/kbo-system/services/kbo-metrics:metrics/proxy/metrics)"
grep -q '^kbo_storage_ready{storage="nfs",type="NFS"} 1' <<<"$metrics" || fail "kbo_storage_ready of nfs is not 1"
grep -q '^kbo_backup_last_success_timestamp_seconds{schedule="",storage="s3"}' <<<"$metrics" || fail "no last-success metric for s3"

log "encrypted storage"
"$work/kbo" storage keygen >"$work/age-identity.txt"
kubectl -n kbo-system create secret generic age-keys --from-file=identity="$work/age-identity.txt" >/dev/null
kubectl apply -f - >/dev/null <<'EOF'
apiVersion: kbo.kubebench.io/v1alpha1
kind: BackupStorage
metadata: {name: s3-encrypted}
spec:
  prefix: encrypted
  s3: {endpoint: "http://s3:7070", bucket: kbo, credentialsSecretRef: {name: s3-credentials}}
  encryption: {secretRef: {name: age-keys}}
EOF
wait_for 180 phase_is backupstorage s3-encrypted Ready || fail "storage s3-encrypted is not ready"
[[ "$(kubectl get backupstorage s3-encrypted -o jsonpath='{.status.encrypted}')" == true ]] || fail "the storage does not report encryption"
kubectl apply -f - >/dev/null <<'EOF'
apiVersion: kbo.kubebench.io/v1alpha1
kind: Backup
metadata: {name: encrypted}
spec:
  storageRef: {name: s3-encrypted}
  etcd: {enabled: false}
  manifests: {includedNamespaces: [shop]}
  volumes: {includedNamespaces: [shop]}
EOF
finished backup encrypted
enc_flags=(--s3-endpoint "http://$s3_ip:7070" --s3-bucket kbo --prefix encrypted)
"$work/kbo" storage verify encrypted "${enc_flags[@]}" --age-identity "$work/age-identity.txt"
! "$work/kbo" storage verify encrypted "${enc_flags[@]}" >/dev/null 2>&1 || fail "an encrypted backup was readable without the key"
curl -sf -o "$work/stored-index" --aws-sigv4 "aws:amz:us-east-1:s3" --user "$access_key:$secret_key" \
  "http://$s3_ip:7070/kbo/encrypted/backups/encrypted/kbo-backup.json" || fail "the stored index cannot be fetched"
[[ "$(head -c 21 "$work/stored-index")" == "age-encryption.org/v1" ]] || fail "the stored index is not encrypted"
! grep -q '"formatVersion"' "$work/stored-index" || fail "the stored index holds plaintext"

log "restore after losing the namespace"
kubectl delete namespace shop --wait --timeout=180s >/dev/null
kubectl apply -f - >/dev/null <<'EOF'
apiVersion: kbo.kubebench.io/v1alpha1
kind: Restore
metadata: {name: shop}
spec:
  backupRef: {name: encrypted}
  includedNamespaces: [shop]
EOF
finished restore shop
kubectl -n shop rollout status deploy/web --timeout=180s >/dev/null
got_sum="$(kubectl -n shop exec deploy/web -- sha256sum /data/sub/blob.bin | cut -c1-64)"
[[ "$got_sum" == "$want_sum" ]] || fail "restored volume content differs: $got_sum != $want_sum"
[[ "$(kubectl -n shop get secret api-key -o jsonpath='{.data.key}' | base64 -d)" == s3cr3t ]] || fail "the Secret was not restored"
# The kubelet may add group access for the pod's fsGroup; owner and "no
# access for others" must survive.
owner_mode="$(kubectl -n shop exec deploy/web -- stat -c '%u %a' /data/orders.txt)"
[[ "$owner_mode" =~ ^1000\ 6[0-7]0$ ]] || fail "owner or mode of a restored file differs: $owner_mode"

log "schedule and retention"
kubectl apply -f - >/dev/null <<'EOF'
apiVersion: kbo.kubebench.io/v1alpha1
kind: BackupSchedule
metadata: {name: often}
spec:
  schedule: "@every 1m"
  retention: {keepLast: 1}
  template:
    spec:
      storageRef: {name: nfs}
      etcd: {enabled: false}
      volumes: {enabled: false}
      manifests: {includedNamespaces: [shop]}
EOF
count_scheduled() { docker exec "$prefix-nfs" sh -c 'ls /nfsroot/export/as/backups | grep -c ^often-'; }
wait_for 240 bash -c "kubectl get backupschedule often -o jsonpath='{.status.lastBackupPhase}' | grep -q Completed && [ \$(kubectl get backups -l kbo.kubebench.io/schedule=often --no-headers | wc -l) -ge 1 ]"
sleep 75
[[ "$(kubectl get backups -l kbo.kubebench.io/schedule=often --no-headers | wc -l)" -le 2 ]] || fail "retention keeps too many backups"
wait_for 120 bash -c "[ \$(docker exec $prefix-nfs sh -c 'ls /nfsroot/export/as/backups | grep -c ^often-') -le 2 ]" || fail "pruned backups left data behind"
kubectl patch backupschedule often --type merge -p '{"spec":{"suspend":true}}' >/dev/null

log "cluster b: embedded etcd, import and restore"
cluster b --k3s-arg "--cluster-init@server:0"
wait_for 180 kubectl get backup full || fail "the backups of cluster a were not imported"
kubectl apply -f - >/dev/null <<'EOF'
apiVersion: kbo.kubebench.io/v1alpha1
kind: Restore
metadata: {name: copy}
spec:
  backupRef: {name: full}
  includedNamespaces: [shop]
  namespaceMapping: {shop: shop-copy}
---
apiVersion: kbo.kubebench.io/v1alpha1
kind: Backup
metadata: {name: etcd-b}
spec:
  storageRef: {name: s3}
  volumes: {enabled: false}
EOF
finished restore copy
finished backup etcd-b
[[ "$(kubectl get backup etcd-b -o jsonpath='{.status.etcd.datastore}')" == Etcd ]] || fail "the datastore of cluster b is not etcd"
kubectl -n shop-copy rollout status deploy/web --timeout=180s >/dev/null
"$work/kbo" storage verify etcd-b --s3-endpoint "http://$s3_ip:7070" --s3-bucket kbo --prefix e2e

log "delete a backup with its data"
kubectl delete backup etcd-b --wait --timeout=120s >/dev/null
! "$work/kbo" storage show etcd-b --s3-endpoint "http://$s3_ip:7070" --s3-bucket kbo --prefix e2e >/dev/null 2>&1 ||
  fail "the data of a deleted backup is still in the storage"

log "PASS"
