#!/usr/bin/env bash
# End-to-end test of incremental volume copies on a throwaway k3d cluster
# with an S3-compatible server in a container:
#
#   1. a BackupSchedule (fullEvery 3, keepLast 1) copies a volume in full,
#      then twice incrementally, with files added, changed, deleted and
#      given another mode or owner in between; the incremental copies must
#      be much smaller than the full one;
#   2. the newest backup is restored into another namespace and its tree
#      (paths, types, modes, owners, sizes, checksums, link targets) must
#      equal the live volume; "kbo storage verify" checks the chain and
#      "kbo storage download" writes the merged tree;
#   3. a fourth run is a full copy again, a fifth an incremental one on it;
#      the retention then deletes the first chain, data included, keeps the
#      fourth backup for the fifth, and the fifth still restores;
#   4. deleting the fourth backup waits until the fifth is gone.
#
# Usage: test/e2e/incremental.sh [--keep]
# Needs: docker, k3d, kubectl, helm, go, jq, curl. Nothing outside the names
# prefixed "kbo-inc" (KBO_E2E_PREFIX) is created or touched; every kubectl
# and helm call names the kubeconfig of the test cluster. KBO_E2E_API_PORT
# pins the host port of the API server.

set -Eeuo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
prefix="${KBO_E2E_PREFIX:-kbo-inc}"
network=$prefix
work="$(mktemp -d)"
kc="$work/kubeconfig"
keep=0
[[ "${1:-}" == "--keep" ]] && keep=1
image="${KBO_E2E_IMAGE:-$prefix:e2e}"
k3s_image="${K3S_IMAGE:-rancher/k3s:v1.35.5-k3s1}"
s3_image="${S3_IMAGE:-versity/versitygw:v1.11.0}"
access_key=kboincaccesskey00001
secret_key=kboincsecretkey0000000000000000000000001

log() { printf '\n=== %s\n' "$*"; }
fail() { printf 'FAIL: %s\n' "$*" >&2; exit 1; }
k() { kubectl --kubeconfig "$kc" "$@"; }

cleanup() {
  local status=$?
  if ((status != 0)) && [[ -f "$kc" ]]; then
    log "diagnostics"
    k get kbo,jobs,pods -A -o wide 2>&1 | tail -40 || true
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

# finished <kind> <name>: waits for a final phase and fails unless Completed.
finished() {
  local deadline=$((SECONDS + 300))
  until [[ "$(phase "$1" "$2")" =~ ^(Completed|PartiallyFailed|Failed)$ ]]; do
    ((SECONDS < deadline)) || fail "$1 $2 did not finish"
    sleep 3
  done
  [[ "$(phase "$1" "$2")" == Completed ]] || { k get "$1" "$2" -o yaml; fail "$1 $2 is $(phase "$1" "$2")"; }
}

# item <backup> <field>: a field of the backup's copy of inc/data.
item() { k get backup "$1" -o json | jq -r ".status.volumes.items[] | select(.namespace == \"inc\" and .name == \"data\") | .$2"; }

backups_of_schedule() { k get backups -l kbo.kubebench.io/schedule=inc -o jsonpath='{range .items[*]}{.metadata.name}{"\n"}{end}' | sort; }

# run_schedule: lets the schedule start one backup, waits for it and prints
# its name.
run_schedule() {
  local before name deadline
  # By name, not by count: the retention may delete older backups while
  # the new one runs, so the number of backups need not grow.
  before="$(backups_of_schedule)"
  k patch backupschedule inc --type merge -p '{"spec":{"suspend":false}}' >/dev/null
  deadline=$((SECONDS + 150))
  until name="$(comm -13 <(echo "$before") <(backups_of_schedule) | tail -1)" && [[ -n "$name" ]]; do
    ((SECONDS < deadline)) || fail "the schedule started no backup"
    sleep 2
  done
  k patch backupschedule inc --type merge -p '{"spec":{"suspend":true}}' >/dev/null
  finished backup "$name" >&2
  echo "$name"
}

# tree <namespace>: describes every entry of the volume of the pod of the
# Deployment "app": path, type, mode, owner, size of a file, link target,
# checksum of a file.
tree() {
  # shellcheck disable=SC2016 # expanded by the shell in the pod
  k -n "$1" exec deploy/app -- sh -c '
    cd /data && find . | sort | while read -r p; do
      if [ -L "$p" ]; then echo "$p link $(stat -c "%u:%g" "$p") -> $(readlink "$p")"
      elif [ -d "$p" ]; then echo "$p dir $(stat -c "%a %u:%g" "$p")"
      else echo "$p file $(stat -c "%a %u:%g %s" "$p") $(sha256sum "$p" | cut -c1-64)"; fi
    done'
}

# restore_into <backup> <namespace>: restores inc from the backup into the
# namespace and compares the volume's tree with the live one.
restore_into() {
  k apply -f - >/dev/null <<EOF
apiVersion: kbo.kubebench.io/v1alpha1
kind: Restore
metadata: {name: $2}
spec:
  backupRef: {name: $1}
  includedNamespaces: [inc]
  namespaceMapping: {inc: $2}
EOF
  finished restore "$2"
  k -n "$2" rollout status deploy/app --timeout=180s >/dev/null
  tree inc >"$work/live.tree"
  tree "$2" >"$work/$2.tree"
  diff -u "$work/live.tree" "$work/$2.tree" || fail "the tree restored from $1 differs from the live volume"
  echo "restored $1: $(wc -l <"$work/$2.tree") entries equal the live volume"
}

log "image and S3 server"
docker build -q --build-arg VERSION=e2e -t "$image" "$root" >/dev/null
docker network create "$network" >/dev/null
docker run -d --name "$prefix-s3" --network "$network" --network-alias s3 \
  -e ROOT_ACCESS_KEY=$access_key -e ROOT_SECRET_KEY=$secret_key --tmpfs /data:rw,size=2g \
  "$s3_image" --port :7070 posix /data >/dev/null
s3_ip="$(docker inspect "$prefix-s3" --format "{{(index .NetworkSettings.Networks \"$network\").IPAddress}}")"
wait_for 60 curl -sf -o /dev/null --aws-sigv4 "aws:amz:us-east-1:s3" --user "$access_key:$secret_key" -X PUT "http://$s3_ip:7070/kbo"
go build -o "$work/kbo" "$root/cmd/kbo"
export AWS_ACCESS_KEY_ID=$access_key AWS_SECRET_ACCESS_KEY=$secret_key
storage_flags=(--s3-endpoint "http://$s3_ip:7070" --s3-bucket kbo --prefix inc)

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
helm install kbo "$root/charts/kbo" -n kbo-system --kubeconfig "$kc" \
  --set image.repository="${image%:*}" --set image.tag="${image##*:}" --set image.pullPolicy=Never \
  --wait --timeout 420s >/dev/null
k apply -f - >/dev/null <<EOF
apiVersion: v1
kind: Secret
metadata: {name: s3-credentials, namespace: kbo-system}
stringData: {accessKeyId: $access_key, secretAccessKey: $secret_key}
---
apiVersion: kbo.kubebench.io/v1alpha1
kind: BackupStorage
metadata: {name: s3}
spec:
  prefix: inc
  s3: {endpoint: "http://s3:7070", bucket: kbo, credentialsSecretRef: {name: s3-credentials}}
EOF
wait_for 180 bash -c "[[ \$(kubectl --kubeconfig '$kc' get backupstorage s3 -o jsonpath='{.status.phase}') == Ready ]]" || fail "storage s3 is not ready"

log "workload"
k apply -f - >/dev/null <<'EOF'
apiVersion: v1
kind: Namespace
metadata: {name: inc}
---
apiVersion: v1
kind: PersistentVolumeClaim
metadata: {name: data, namespace: inc}
spec:
  accessModes: [ReadWriteOnce]
  resources: {requests: {storage: 1Gi}}
---
apiVersion: apps/v1
kind: Deployment
metadata: {name: app, namespace: inc}
spec:
  replicas: 1
  strategy: {type: Recreate}
  selector: {matchLabels: {app: app}}
  template:
    metadata: {labels: {app: app}}
    spec:
      containers:
        - name: app
          image: busybox:1.37
          command:
            - sh
            - -c
            - |
              if [ ! -e /data/.initialized ]; then
                mkdir -p /data/dir/deep
                dd if=/dev/urandom of=/data/big.bin bs=1M count=24 2>/dev/null
                echo one > /data/a.txt
                echo two > /data/b.txt && chown 2000:3000 /data/b.txt
                echo three > /data/dir/c.txt && chmod 640 /data/dir/c.txt
                echo four > /data/dir/deep/d.txt
                ln -s a.txt /data/link
                ln /data/a.txt /data/hard
                touch /data/.initialized
              fi
              exec sleep infinity
          volumeMounts: [{name: data, mountPath: /data}]
      volumes:
        - name: data
          persistentVolumeClaim: {claimName: data}
EOF
k -n inc rollout status deploy/app --timeout=180s >/dev/null
wait_for 60 k -n inc exec deploy/app -- test -e /data/.initialized || fail "the workload did not write its data"
app() { k -n inc exec deploy/app -- sh -c "$1"; }

k apply -f - >/dev/null <<'EOF'
apiVersion: kbo.kubebench.io/v1alpha1
kind: BackupSchedule
metadata: {name: inc}
spec:
  schedule: "@every 1m"
  suspend: true
  fullEvery: 3
  retention: {keepLast: 1}
  template:
    spec:
      storageRef: {name: s3}
      etcd: {enabled: false}
      manifests: {includedNamespaces: [inc]}
      volumes:
        includedNamespaces: [inc]
        incremental: {mode: Auto}
EOF

log "run 1: full copy"
b1="$(run_schedule)"
[[ "$(item "$b1" type)" == Full ]] || fail "$b1: the first copy is $(item "$b1" type), want Full"
full_stored="$(item "$b1" storedBytes)"

log "run 2: incremental copy after adding, changing, deleting and chmod"
app 'echo added > /data/new.txt; echo "one, changed" > /data/a.txt; rm /data/b.txt; chmod 600 /data/dir/c.txt; mkdir /data/dir/new-dir'
b2="$(run_schedule)"
[[ "$(item "$b2" type)" == Incremental && "$(item "$b2" parent)" == "$b1" && "$(item "$b2" depth)" == 1 ]] ||
  fail "$b2: $(item "$b2" type) on $(item "$b2" parent) at depth $(item "$b2" depth), want Incremental on $b1 at 1"

log "run 3: incremental copy after more changes"
app 'dd if=/dev/urandom of=/data/dir/medium.bin bs=64k count=4 2>/dev/null; echo again >> /data/new.txt; rm -r /data/dir/deep; chmod 640 /data/a.txt; chown 1000:1000 /data/dir/c.txt; ln -sf new.txt /data/link'
b3="$(run_schedule)"
[[ "$(item "$b3" type)" == Incremental && "$(item "$b3" parent)" == "$b2" && "$(item "$b3" depth)" == 2 ]] ||
  fail "$b3: $(item "$b3" type) on $(item "$b3" parent) at depth $(item "$b3" depth), want Incremental on $b2 at 2"
for b in "$b2" "$b3"; do
  stored="$(item "$b" storedBytes)"
  echo "$b stores $stored bytes, the full copy $full_stored; $(item "$b" bytesSaved) bytes not stored again"
  ((stored * 10 < full_stored)) || fail "$b stores $stored bytes, not much less than the $full_stored of the full copy"
done
[[ "$(k get backup "$b3" -o jsonpath='{.status.formatVersion}')" == 2 ]] || fail "$b3 does not record storage format 2"
[[ "$(backups_of_schedule | wc -l)" -eq 3 ]] || fail "retention deleted a backup the newest one depends on: $(backups_of_schedule | tr '\n' ' ')"

log "restore of the newest backup and kbo storage"
restore_into "$b3" inc-r3
"$work/kbo" storage verify "$b3" "${storage_flags[@]}" | tee "$work/verify.txt"
grep -q "incremental on $b2, the chain of 3 copies verified" "$work/verify.txt" || fail "verify did not check the chain"
"$work/kbo" storage download "$b3" volume/inc/data -o "$work/data.tar" "${storage_flags[@]}"
tar -tf "$work/data.tar" | grep -qx 'big.bin' || fail "the downloaded tree lacks big.bin"
tar -tf "$work/data.tar" | grep -q 'b.txt' && fail "the downloaded tree holds the deleted b.txt"
want_big="$(app 'sha256sum /data/big.bin' | cut -c1-64)"
[[ "$(tar -xOf "$work/data.tar" big.bin | sha256sum | cut -c1-64)" == "$want_big" ]] || fail "big.bin of the downloaded tree differs"

log "runs 4 and 5: a new chain; retention deletes the old one"
app 'echo four >> /data/new.txt'
b4="$(run_schedule)"
[[ "$(item "$b4" type)" == Full ]] || fail "$b4: the copy after a chain of 3 is $(item "$b4" type), want Full"
app 'echo five > /data/five.txt; rm /data/dir/medium.bin'
b5="$(run_schedule)"
[[ "$(item "$b5" type)" == Incremental && "$(item "$b5" parent)" == "$b4" ]] || fail "$b5 is not incremental on $b4"
wait_for 120 bash -c "[[ \$(kubectl --kubeconfig '$kc' get backups -l kbo.kubebench.io/schedule=inc --no-headers | wc -l) -eq 2 ]]" ||
  fail "retention keeps $(backups_of_schedule | tr '\n' ' '), want $b4 $b5"
[[ "$(backups_of_schedule | tr '\n' ' ')" == "$b4 $b5 " ]] || fail "retention keeps $(backups_of_schedule | tr '\n' ' ')"
for b in "$b1" "$b2" "$b3"; do
  wait_for 60 bash -c "! '$work/kbo' storage show '$b' ${storage_flags[*]}" || fail "the data of the pruned $b is still in the storage"
done
restore_into "$b5" inc-r5

log "deleting a parent waits for its dependents"
k delete backup "$b4" --wait=false >/dev/null
wait_for 60 bash -c "[[ \$(kubectl --kubeconfig '$kc' get backup '$b4' -o jsonpath='{.status.phase}') == Deleting ]]" || fail "$b4 is not waiting"
k get backup "$b4" -o jsonpath='{.status.message}' | grep -q "$b5" || fail "$b4 does not say that $b5 depends on it"
"$work/kbo" storage show "$b4" "${storage_flags[@]}" >/dev/null || fail "the data of $b4 went while $b5 depends on it"
k delete backup "$b5" --wait --timeout=120s >/dev/null
wait_for 120 bash -c "! kubectl --kubeconfig '$kc' get backup '$b4'" || fail "$b4 is not deleted after $b5"
! "$work/kbo" storage show "$b4" "${storage_flags[@]}" >/dev/null 2>&1 || fail "the data of $b4 is still in the storage"

log "PASS"
