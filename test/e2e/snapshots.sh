#!/usr/bin/env bash
# End-to-end test of volume backups through CSI VolumeSnapshots on a
# throwaway k3d cluster, with an S3-compatible server in a container:
#
#   1. install the snapshot CRDs, the snapshot controller and the CSI
#      hostpath driver, a StorageClass and a default VolumeSnapshotClass;
#   2. back up a workload with a hostpath claim and a local-path claim:
#      the first is read from a snapshot, the second falls back to a live
#      copy; check the data with "kbo storage download" and "verify", and
#      that no VolumeSnapshot or temporary claim is left;
#   3. snapshot Always fails the local-path claim and copies the other;
#   4. hooks with a snapshot: the pre-backup hook writes a marker into the
#      CSI claim before its snapshot is taken, the post-backup hook removes
#      it again once the snapshot is ready; the backup holds the marker,
#      the live claim no longer does;
#   5. with the snapshot controller stopped, a run that times out and a
#      Backup deleted while its snapshot waits both leave nothing behind.
#
# Usage: test/e2e/snapshots.sh [--keep]
# Needs: docker, k3d, kubectl, helm, go, curl. Creates only objects whose
# names start with the prefix (KBO_E2E_PREFIX, default kbo-e2e-snap); the
# default kubeconfig is never used. KBO_E2E_API_PORT pins the host port of
# the API server.
set -Eeuo pipefail
# Every kubectl and helm call uses the kubeconfig of the throwaway cluster,
# never one inherited from the caller.
unset KUBECONFIG

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
prefix="${KBO_E2E_PREFIX:-kbo-e2e-snap}"
network=$prefix
cluster=$prefix
work="$(mktemp -d)"
keep=0
[[ "${1:-}" == "--keep" ]] && keep=1
image="${KBO_E2E_IMAGE:-ghcr.io/shavell/kbo:e2e}"
k3s_image="${K3S_IMAGE:-rancher/k3s:v1.35.5-k3s1}"
s3_image="${S3_IMAGE:-versity/versitygw:v1.11.0}"
# Pinned versions of the snapshot API and of the CSI hostpath driver. The
# snapshot API's manifests are read at the commit of the tag, the driver's
# source (whose deploy script runs here) is checked against its SHA-256:
# a moved tag cannot change what runs. Set both variables of a component
# to use another version.
snapshotter_version="${SNAPSHOTTER_VERSION:-v8.7.1}"
snapshotter_commit="${SNAPSHOTTER_COMMIT:-9aea5b81a82aa262567bb4345c1caf2510d026dc}"
hostpath_version="${HOSTPATH_VERSION:-v1.19.0}"
hostpath_sha256="${HOSTPATH_SHA256:-9adca1f9271018798bd925b8cb96d5c2da7f5f5e3699a08f944765c40b956370}"
hostpath_deploy="${HOSTPATH_DEPLOY:-kubernetes-1.35}"
access_key=kbosnapaccesskey0001
secret_key=kbosnapsecretkey00000000000000000000001

log() { printf '\n=== %s\n' "$*"; }
fail() { printf 'FAIL: %s\n' "$*" >&2; exit 1; }

cleanup() {
  local status=$?
  if ((status != 0)) && [[ -n "${KUBECONFIG:-}" ]]; then
    log "diagnostics"
    kubectl get kbo,jobs,pods,pvc -A -o wide 2>&1 | tail -40 || true
    kubectl get volumesnapshots,volumesnapshotcontents -A 2>&1 | tail -20 || true
    kubectl -n kbo-system logs deploy/kbo --tail=60 2>&1 || true
  fi
  if ((keep)); then
    echo "kept: cluster $cluster, kubeconfig $work/kubeconfig"
  else
    k3d cluster delete "$cluster" >/dev/null 2>&1 || true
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

# phase <name>: the phase of a Backup.
phase() { kubectl get backup "$1" -o jsonpath='{.status.phase}'; }

# finished <name>: waits until a Backup reached a final phase and prints it.
finished() {
  wait_for 420 bash -c "kubectl get backup $1 -o jsonpath='{.status.phase}' | grep -qE 'Completed|PartiallyFailed|Failed'" ||
    fail "backup $1 did not finish"
  phase "$1"
}

# item <backup> <claim> <field>: a field of a volume item of a Backup.
item() { kubectl get backup "$1" -o jsonpath="{.status.volumes.items[?(@.name==\"$2\")].$3}"; }

# leftovers: the VolumeSnapshots, their contents and the temporary claims
# kbo made that still exist.
leftovers() {
  kubectl get volumesnapshots,pvc -A -l app.kubernetes.io/component=volume-snapshot -o name
  kubectl get volumesnapshotcontents -o name
}
no_leftovers() { [[ -z "$(leftovers)" ]]; }

log "image, S3 server and cluster"
docker build -q --build-arg VERSION=e2e -t "$image" "$root" >/dev/null
go build -o "$work/kbo" "$root/cmd/kbo"
docker network create "$network" >/dev/null
docker run -d --name "$prefix-s3" --network "$network" --network-alias s3 \
  -e ROOT_ACCESS_KEY=$access_key -e ROOT_SECRET_KEY=$secret_key --tmpfs /data:rw,size=1g \
  "$s3_image" --port :7070 posix /data >/dev/null
s3_ip="$(docker inspect "$prefix-s3" --format "{{(index .NetworkSettings.Networks \"$network\").IPAddress}}")"
wait_for 60 curl -sf -o /dev/null --aws-sigv4 "aws:amz:us-east-1:s3" --user "$access_key:$secret_key" -X PUT "http://$s3_ip:7070/kbo"
export AWS_ACCESS_KEY_ID=$access_key AWS_SECRET_ACCESS_KEY=$secret_key
storage_flags=(--s3-endpoint "http://$s3_ip:7070" --s3-bucket kbo --prefix snap)

port_args=()
[[ -n "${KBO_E2E_API_PORT:-}" ]] && port_args=(--api-port "127.0.0.1:$KBO_E2E_API_PORT")
k3d cluster create "$cluster" --image "$k3s_image" --servers 1 --agents 0 --no-lb --network "$network" "${port_args[@]}" \
  --kubeconfig-update-default=false --kubeconfig-switch-context=false --wait --timeout 300s >/dev/null
k3d kubeconfig get "$cluster" >"$work/kubeconfig"
chmod 600 "$work/kubeconfig"
export KUBECONFIG="$work/kubeconfig"
k3d image import "$image" -c "$cluster" >/dev/null

log "snapshot API $snapshotter_version and CSI hostpath driver $hostpath_version"
raw="https://raw.githubusercontent.com/kubernetes-csi/external-snapshotter/$snapshotter_commit"
mkdir -p "$work/snapshotter"
for f in client/config/crd/snapshot.storage.k8s.io_volumesnapshotclasses.yaml \
  client/config/crd/snapshot.storage.k8s.io_volumesnapshotcontents.yaml \
  client/config/crd/snapshot.storage.k8s.io_volumesnapshots.yaml \
  deploy/kubernetes/snapshot-controller/rbac-snapshot-controller.yaml \
  deploy/kubernetes/snapshot-controller/setup-snapshot-controller.yaml; do
  curl -fsSL -o "$work/snapshotter/$(basename "$f")" "$raw/$f"
done
kubectl apply -f "$work/snapshotter" >/dev/null
kubectl wait --for=condition=Established --timeout=60s \
  crd/volumesnapshots.snapshot.storage.k8s.io crd/volumesnapshotclasses.snapshot.storage.k8s.io \
  crd/volumesnapshotcontents.snapshot.storage.k8s.io >/dev/null
kubectl -n kube-system rollout status deploy/snapshot-controller --timeout=300s >/dev/null

mkdir -p "$work/hostpath"
curl -fsSL -o "$work/hostpath.tar.gz" "https://github.com/kubernetes-csi/csi-driver-host-path/archive/refs/tags/$hostpath_version.tar.gz"
echo "$hostpath_sha256  $work/hostpath.tar.gz" | sha256sum -c --quiet - ||
  fail "the CSI hostpath driver $hostpath_version does not have the SHA-256 $hostpath_sha256"
tar -xz -C "$work/hostpath" --strip-components=1 -f "$work/hostpath.tar.gz"
"$work/hostpath/deploy/$hostpath_deploy/deploy.sh" >"$work/hostpath-deploy.log" 2>&1 ||
  { cat "$work/hostpath-deploy.log"; fail "the CSI hostpath driver did not start"; }
kubectl apply -f - >/dev/null <<'EOF'
apiVersion: storage.k8s.io/v1
kind: StorageClass
metadata: {name: csi-hostpath-sc}
provisioner: hostpath.csi.k8s.io
reclaimPolicy: Delete
volumeBindingMode: Immediate
---
# A second class of the driver, first by name: the annotated default wins.
apiVersion: snapshot.storage.k8s.io/v1
kind: VolumeSnapshotClass
metadata: {name: a-hostpath-other}
driver: hostpath.csi.k8s.io
deletionPolicy: Delete
EOF
kubectl annotate volumesnapshotclass csi-hostpath-snapclass snapshot.storage.kubernetes.io/is-default-class=true >/dev/null

log "kbo and the workload"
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
  prefix: snap
  s3: {endpoint: "http://s3:7070", bucket: kbo, credentialsSecretRef: {name: s3-credentials}}
EOF
wait_for 180 bash -c "[ \"\$(kubectl get backupstorage s3 -o jsonpath='{.status.phase}')\" = Ready ]" ||
  fail "storage s3 is not ready"
kubectl apply -f "$root/test/e2e/snapshot-workload.yaml" >/dev/null
kubectl -n snap rollout status deploy/app --timeout=240s >/dev/null
wait_for 60 kubectl -n snap exec deploy/app -- test -s /local/sub/blob.sha256
want_csi="$(kubectl -n snap exec deploy/app -- cat /csi/sub/blob.sha256 | cut -c1-64)"
want_local="$(kubectl -n snap exec deploy/app -- cat /local/sub/blob.sha256 | cut -c1-64)"

# backup <name> <snapshot mode> [<timeout>]: a volumes-only Backup of the
# namespace snap.
backup() {
  kubectl apply -f - >/dev/null <<EOF
apiVersion: kbo.kubebench.io/v1alpha1
kind: Backup
metadata: {name: $1}
spec:
  storageRef: {name: s3}
  timeout: ${3:-30m}
  etcd: {enabled: false}
  manifests: {enabled: false}
  volumes: {includedNamespaces: [snap], snapshot: $2}
EOF
}

# check_volume <backup> <claim> <sha256>: the stored archive holds the data.
check_volume() {
  rm -rf "$work/out" && mkdir -p "$work/out"
  "$work/kbo" storage download "$1" "volume/snap/$2" -o "$work/out.tar" "${storage_flags[@]}" >/dev/null
  tar -xf "$work/out.tar" -C "$work/out"
  [[ "$(sha256sum "$work/out/sub/blob.bin" | cut -c1-64)" == "$3" ]] || fail "$1: the data of $2 differs"
  grep -q hello "$work/out/hello.txt" || fail "$1: hello.txt of $2 is missing"
}

log "IfAvailable: snapshot for the CSI claim, live copy for the local-path claim"
backup default IfAvailable
got="$(finished default)"
[[ "$got" == Completed ]] || { kubectl get backup default -o yaml; fail "backup default is $got"; }
[[ "$(item default csi-data method)" == Snapshot ]] || fail "csi-data was read by $(item default csi-data method), want Snapshot"
[[ "$(item default local-data method)" == Live ]] || fail "local-data was read by $(item default local-data method), want Live"
"$work/kbo" storage verify default "${storage_flags[@]}"
check_volume default csi-data "$want_csi"
check_volume default local-data "$want_local"
"$work/kbo" storage show default "${storage_flags[@]}" | grep -E 'volume/snap/csi-data +Completed .*Snapshot' >/dev/null ||
  fail "kbo storage show does not report the snapshot"
wait_for 120 no_leftovers || fail "left behind: $(leftovers | tr '\n' ' ')"

log "Always: the local-path claim fails, the CSI claim is copied"
backup always Always
got="$(finished always)"
[[ "$got" == PartiallyFailed ]] || { kubectl get backup always -o yaml; fail "backup always is $got, want PartiallyFailed"; }
[[ "$(item always csi-data phase)" == Completed ]] || fail "always: csi-data is $(item always csi-data phase)"
[[ "$(item always local-data message)" == *"cannot snapshot"* ]] ||
  fail "always: local-data says '$(item always local-data message)'"
check_volume always csi-data "$want_csi"
wait_for 120 no_leftovers || fail "left behind: $(leftovers | tr '\n' ' ')"

log "hooks with a snapshot: the pre-backup marker is in the backup, the post-backup hook ran"
app_pod="$(kubectl -n snap get pods -l app=app -o jsonpath='{.items[0].metadata.name}')"
kubectl -n snap annotate pod "$app_pod" \
  'kbo.kubebench.io/pre-backup=echo frozen > /csi/pre-marker && sync' \
  'kbo.kubebench.io/post-backup=rm -f /csi/pre-marker && date > /tmp/post-ran' >/dev/null
backup hooks IfAvailable
got="$(finished hooks)"
[[ "$got" == Completed ]] || { kubectl get backup hooks -o yaml; fail "backup hooks is $got"; }
[[ "$(item hooks csi-data method)" == Snapshot ]] || fail "hooks: csi-data was read by $(item hooks csi-data method), want Snapshot"
# hook <field>: a field of the hooks of the workload pod.
hook() { kubectl get backup hooks -o jsonpath="{.status.volumes.hooks[?(@.pod==\"$app_pod\")].$1}"; }
[[ "$(hook preBackup.phase)" == Succeeded ]] || fail "hooks: the pre-backup hook is '$(hook preBackup.phase)': $(hook preBackup.message)"
[[ "$(hook postBackup.phase)" == Succeeded ]] || fail "hooks: the post-backup hook is '$(hook postBackup.phase)': $(hook postBackup.message)"
[[ "$(hook postBackup.startTime)" < "$(hook preBackup.completionTime)" ]] &&
  fail "hooks: the post-backup hook started before the pre-backup hook ended"
check_volume hooks csi-data "$want_csi"
[[ "$(cat "$work/out/pre-marker" 2>/dev/null)" == frozen ]] ||
  fail "hooks: the snapshot was taken without the pre-backup hook's marker"
kubectl -n snap exec "$app_pod" -- test -s /tmp/post-ran || fail "hooks: the post-backup hook did not run"
kubectl -n snap exec "$app_pod" -- test ! -e /csi/pre-marker || fail "hooks: the post-backup hook did not remove the marker"
kubectl -n snap annotate pod "$app_pod" kbo.kubebench.io/pre-backup- kbo.kubebench.io/post-backup- >/dev/null
wait_for 120 no_leftovers || fail "left behind: $(leftovers | tr '\n' ' ')"

log "no snapshot controller: a timeout and a deletion leave nothing behind"
kubectl -n kube-system scale deploy/snapshot-controller --replicas=0 >/dev/null
wait_for 120 bash -c "[ -z \"\$(kubectl -n kube-system get pods -l app.kubernetes.io/name=snapshot-controller -o name)\" ]" ||
  fail "the snapshot controller did not stop"
backup timeout Always 45s
got="$(finished timeout)"
[[ "$got" == Failed ]] || { kubectl get backup timeout -o yaml; fail "backup timeout is $got, want Failed"; }
[[ "$(item timeout csi-data message)" == *timeout* ]] || fail "timeout: csi-data says '$(item timeout csi-data message)'"
wait_for 60 no_leftovers || fail "left behind after the timeout: $(leftovers | tr '\n' ' ')"

backup deleted Always
wait_for 120 bash -c "kubectl get volumesnapshots -n snap -l kbo.kubebench.io/backup=deleted -o name | grep -q ." ||
  fail "backup deleted did not request a snapshot"
kubectl delete backup deleted --wait=true --timeout=120s >/dev/null
wait_for 60 no_leftovers || fail "left behind after the deletion: $(leftovers | tr '\n' ' ')"

log "PASS"
