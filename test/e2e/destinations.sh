#!/usr/bin/env bash
# End-to-end test of the Azure Blob Storage, Google Cloud Storage and SFTP
# destinations on a throwaway k3d cluster, with an emulator of each in a
# container on the cluster's Docker network:
#
#   1. a blob service emulator (container "kbo", shared key), a GCS
#      emulator (bucket "kbo", a service account key whose token endpoint
#      is a small CGI server) and an SFTP server (a password and a key, a
#      pinned host key);
#   2. one BackupStorage per destination, and an encrypted SFTP storage
#      that logs in with the password; each must become Ready;
#   3. a backup of the namespace "shop" (manifests and a local-path claim
#      with 20 MiB of random data) to each, checked from outside the
#      cluster with "kbo storage verify"; the encrypted one only verifies
#      with its key and is stored encrypted;
#   4. a restore of each backup into a namespace of its own, whose claim
#      must hold the same data;
#   5. deleting the backups deletes their data in every storage.
#
# Usage: test/e2e/destinations.sh [--keep]
# Needs: docker, k3d, kubectl, helm, go, jq, curl, openssl, ssh-keygen.
# Nothing outside the names prefixed "kbo-e2e-dest" (KBO_E2E_PREFIX) is
# created or touched; every kubectl and helm call names the kubeconfig of
# the test cluster. KBO_E2E_API_PORT pins the host port of the API server.
set -Eeuo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
e2e="$root/test/e2e"
prefix="${KBO_E2E_PREFIX:-kbo-e2e-dest}"
network=$prefix
work="$(mktemp -d)"
kc="$work/kubeconfig"
keep=0
[[ "${1:-}" == "--keep" ]] && keep=1
image="${KBO_E2E_IMAGE:-$prefix:e2e}"
k3s_image="${K3S_IMAGE:-rancher/k3s:v1.35.5-k3s1@sha256:2074403abe1bded11ef3dde09d457e13be8e0b64c218b1c4f8269b4565cfbc65}"
azurite_image="${AZURITE_IMAGE:-mcr.microsoft.com/azure-storage/azurite:3.38.0@sha256:c26024d62bf4a5b88a40968afd217234c00e1fc9a4790dc6105d1ca7979f6eec}"
gcs_image="${GCS_IMAGE:-fsouza/fake-gcs-server:1.56.1@sha256:797ce226d62f947c009dc40246b30cfb456b8473d8241407f9d6f2c04e4d69ef}"
sftp_image="${SFTP_IMAGE:-atmoz/sftp:alpine@sha256:20b882ac9063f3e27f7598cabb5e06d1451ca6b9ca89de0a33e845d4686c2023}"
busybox_image="${BUSYBOX_IMAGE:-busybox:1.37@sha256:a7dbc319b1438115a207e11930dc4bb3e643dcb3ec0bdd694bb36cd8fad289ec}"
# The development account of the blob service emulator: its well-known key.
azure_account=devstoreaccount1
azure_key=Eby8vdM02xNOcqFlqUwJPLlmEtlCDXJ1OUzFT50uSRZ6IFsuFq2UVErCz4I6tq/K1SZFPTOtr/KBHBeksoGMGw==
sftp_password=kboe2esftppassword
destinations=(azure gcs sftp sftp-encrypted)

log() { printf '\n=== %s\n' "$*"; }
fail() { printf 'FAIL: %s\n' "$*" >&2; exit 1; }
k() { kubectl --kubeconfig "$kc" "$@"; }
h() { helm --kubeconfig "$kc" "$@"; }

cleanup() {
  local status=$?
  if ((status != 0)) && [[ -f "$kc" ]]; then
    log "diagnostics"
    k get kbo,jobs,pods -A -o wide 2>&1 | tail -40 || true
    k get backupstorages -o yaml 2>&1 | grep -E '^  name:|phase:|message:' | head -40 || true
    k -n kbo-system logs -l kbo.kubebench.io/component=gateway --tail=20 --prefix 2>&1 | tail -80 || true
    k -n kbo-system logs deploy/kbo --tail=60 2>&1 || true
  fi
  if ((keep)); then
    echo "kept: cluster $prefix-a, kubeconfig $kc"
  else
    k3d cluster delete "$prefix-a" >/dev/null 2>&1 || true
    docker rm -f "$prefix-azurite" "$prefix-gcs" "$prefix-gcs-token" "$prefix-sftp" >/dev/null 2>&1 || true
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
  local deadline=$((SECONDS + 420))
  until [[ "$(phase "$1" "$2")" =~ ^(Completed|PartiallyFailed|Failed)$ ]]; do
    ((SECONDS < deadline)) || fail "$1 $2 did not finish"
    sleep 3
  done
  [[ "$(phase "$1" "$2")" == Completed ]] || { k get "$1" "$2" -o yaml; fail "$1 $2 is $(phase "$1" "$2")"; }
}

ip_of() { docker inspect "$1" --format "{{(index .NetworkSettings.Networks \"$network\").IPAddress}}"; }

# azure_create_container <name>: creates a container through the Blob API,
# signed with the account's shared key.
azure_create_container() {
  local date version=2021-08-06 to_sign key signature
  date="$(LC_ALL=C date -u '+%a, %d %b %Y %H:%M:%S GMT')"
  to_sign="PUT"$'\n\n\n\n\n\n\n\n\n\n\n\n'"x-ms-date:$date"$'\n'"x-ms-version:$version"$'\n'"/$azure_account/$azure_account/$1"$'\n'"restype:container"
  key="$(printf '%s' "$azure_key" | base64 -d | od -An -v -tx1 | tr -d ' \n')"
  signature="$(printf '%s' "$to_sign" | openssl dgst -sha256 -mac HMAC -macopt "hexkey:$key" -binary | base64 -w0)"
  curl -sf -o /dev/null -X PUT -H "x-ms-date: $date" -H "x-ms-version: $version" -H "Content-Length: 0" \
    -H "Authorization: SharedKey $azure_account:$signature" "http://$azurite_ip:10000/$azure_account/$1?restype=container"
}

# storage_flags <destination>: the flags of "kbo storage" for a destination.
storage_flags() {
  case $1 in
    azure) echo --azure-account "$azure_account" --azure-container kbo --azure-endpoint "http://$azurite_ip:10000/$azure_account" --prefix e2e ;;
    gcs) echo --gcs-bucket kbo --gcs-endpoint "http://$gcs_ip:4443" --gcs-credentials-file "$work/gcs-key.json" --prefix e2e ;;
    sftp) echo --sftp-host "$sftp_ip" --sftp-path /upload --sftp-user kbo --sftp-private-key "$work/sftp-user" --sftp-known-hosts "$work/known_hosts" --prefix e2e ;;
    sftp-encrypted) echo --sftp-host "$sftp_ip" --sftp-path /upload --sftp-user kbo --sftp-known-hosts "$work/known_hosts" --prefix e2e-enc ;;
  esac
}

# kbo_storage <destination> <command> [args]: runs "kbo storage" on it.
kbo_storage() {
  local destination=$1; shift
  local -a flags
  read -r -a flags <<<"$(storage_flags "$destination")"
  AZURE_STORAGE_KEY=$azure_key KBO_SFTP_PASSWORD=$sftp_password GOOGLE_APPLICATION_CREDENTIALS='' \
    "$work/kbo" storage "$@" "${flags[@]}"
}

log "image and emulators"
docker build -q --build-arg VERSION=e2e -t "$image" "$root" >/dev/null
go build -o "$work/kbo" "$root/cmd/kbo"
docker network create "$network" >/dev/null

docker run -d --name "$prefix-azurite" --network "$network" --network-alias azurite "$azurite_image" \
  azurite-blob --blobHost 0.0.0.0 --blobPort 10000 --inMemoryPersistence --skipApiVersionCheck --loose >/dev/null
azurite_ip="$(ip_of "$prefix-azurite")"
wait_for 90 azure_create_container kbo || fail "the blob service emulator does not create the container"

# The GCS emulator hands out its external URL for resumable uploads: the
# name the gateway reaches it by.
docker run -d --name "$prefix-gcs" --network "$network" --network-alias gcs "$gcs_image" \
  -scheme http -port 4443 -backend memory -external-url http://gcs:4443 >/dev/null
docker create --name "$prefix-gcs-token" --network "$network" "$busybox_image" httpd -f -p 8080 -h /www >/dev/null
docker cp "$e2e/gcs-token/." "$prefix-gcs-token:/www"
docker start "$prefix-gcs-token" >/dev/null
gcs_ip="$(ip_of "$prefix-gcs")"
token_ip="$(ip_of "$prefix-gcs-token")"
wait_for 90 curl -sf -o /dev/null -X POST -H 'Content-Type: application/json' -d '{"name": "kbo"}' \
  "http://$gcs_ip:4443/storage/v1/b?project=kbo-e2e" || fail "the GCS emulator does not create the bucket"
wait_for 60 curl -sf -o /dev/null -X POST -d assertion=x "http://$token_ip:8080/cgi-bin/token" || fail "the token endpoint does not answer"
openssl genpkey -algorithm RSA -pkeyopt rsa_keygen_bits:2048 -out "$work/gcs.pem" 2>/dev/null
# An address, not a name: the gateway and "kbo storage" on this host both
# reach the token endpoint by it.
jq -n --rawfile key "$work/gcs.pem" --arg uri "http://$token_ip:8080/cgi-bin/token" \
  '{type: "service_account", project_id: "kbo-e2e", private_key_id: "e2e", private_key: $key,
    client_email: "kbo-e2e@kbo-e2e.iam.gserviceaccount.com", client_id: "1", token_uri: $uri}' >"$work/gcs-key.json"

ssh-keygen -q -t ed25519 -N '' -C '' -f "$work/sftp-host"
ssh-keygen -q -t ed25519 -N '' -C '' -f "$work/sftp-user"
mkdir -p "$work/sftp-root/etc/ssh" "$work/sftp-root/home/kbo/.ssh/keys"
cp "$work/sftp-host" "$work/sftp-root/etc/ssh/ssh_host_ed25519_key"
cp "$work/sftp-user.pub" "$work/sftp-root/home/kbo/.ssh/keys/kbo.pub"
# Copying the keys below /home gives /home the copier's ownership (not
# root's when the script runs unprivileged, as in CI), and the server
# refuses to chroot below it: give it back to root before the server starts.
# shellcheck disable=SC2016 # expanded by the container's shell
docker create --name "$prefix-sftp" --network "$network" --network-alias sftp --entrypoint sh "$sftp_image" \
  -c 'chown root:root /home && chmod 755 /home && exec /entrypoint "$@"' sh "kbo:$sftp_password:1001:100:upload" >/dev/null
docker cp "$work/sftp-root/." "$prefix-sftp:/"
docker start "$prefix-sftp" >/dev/null
sftp_ip="$(ip_of "$prefix-sftp")"
host_key="$(cut -d' ' -f1-2 "$work/sftp-host.pub")"
echo "$sftp_ip $host_key" >"$work/known_hosts"
wait_for 60 bash -c "exec 3<>/dev/tcp/$sftp_ip/22 && head -c 8 <&3 | grep -q SSH-2.0" || fail "the SFTP server does not answer"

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

log "storages"
"$work/kbo" storage keygen >"$work/age-identity.txt"
k -n kbo-system create secret generic age-keys --from-file=identity="$work/age-identity.txt" >/dev/null
k -n kbo-system create secret generic azure-credentials --from-literal=accountKey="$azure_key" >/dev/null
k -n kbo-system create secret generic gcs-credentials --from-file=serviceAccountKey="$work/gcs-key.json" >/dev/null
k -n kbo-system create secret generic sftp-key --from-file=privateKey="$work/sftp-user" >/dev/null
k -n kbo-system create secret generic sftp-password --from-literal=password="$sftp_password" >/dev/null
k apply -f - >/dev/null <<EOF
apiVersion: kbo.kubebench.io/v1alpha1
kind: BackupStorage
metadata: {name: azure}
spec:
  prefix: e2e
  azure:
    account: $azure_account
    container: kbo
    endpoint: http://azurite:10000/$azure_account
    credentialsSecretRef: {name: azure-credentials}
---
apiVersion: kbo.kubebench.io/v1alpha1
kind: BackupStorage
metadata: {name: gcs}
spec:
  prefix: e2e
  gcs:
    bucket: kbo
    endpoint: http://gcs:4443
    credentialsSecretRef: {name: gcs-credentials}
---
apiVersion: kbo.kubebench.io/v1alpha1
kind: BackupStorage
metadata: {name: sftp}
spec:
  prefix: e2e
  sftp:
    host: sftp
    path: /upload
    username: kbo
    credentialsSecretRef: {name: sftp-key}
    knownHosts: "sftp $host_key"
---
apiVersion: kbo.kubebench.io/v1alpha1
kind: BackupStorage
metadata: {name: sftp-encrypted}
spec:
  prefix: e2e-enc
  sftp:
    host: sftp
    port: 22
    path: /upload
    username: kbo
    credentialsSecretRef: {name: sftp-password}
    knownHosts: "$host_key"
  encryption: {secretRef: {name: age-keys}, readUnencrypted: false}
EOF
declare -A want_type=([azure]=Azure [gcs]=GCS [sftp]=SFTP [sftp-encrypted]=SFTP)
declare -A want_target=([azure]="azure://$azure_account/kbo/e2e" [gcs]="gs://kbo/e2e"
  [sftp]="sftp://kbo@sftp:22/upload/e2e" [sftp-encrypted]="sftp://kbo@sftp:22/upload/e2e-enc")
for d in "${destinations[@]}"; do
  wait_for 240 bash -c "[[ \$(kubectl --kubeconfig '$kc' get backupstorage $d -o jsonpath='{.status.phase}') == Ready ]]" ||
    { k get backupstorage "$d" -o yaml; fail "storage $d is not ready"; }
  got="$(k get backupstorage "$d" -o jsonpath='{.status.type} {.status.target}')"
  [[ "$got" == "${want_type[$d]} ${want_target[$d]}" ]] || fail "storage $d reports $got"
  echo "$d: Ready, $got"
done
# A storage whose host key pin is wrong never becomes ready.
k apply -f - >/dev/null <<EOF
apiVersion: kbo.kubebench.io/v1alpha1
kind: BackupStorage
metadata: {name: sftp-wrong-host-key}
spec:
  sftp:
    host: sftp
    path: /upload
    username: kbo
    credentialsSecretRef: {name: sftp-password}
    knownHosts: "$(cut -d' ' -f1-2 "$work/sftp-user.pub")"
EOF
# The gateway runs but is never ready; its log says why.
wait_for 180 bash -c "kubectl --kubeconfig '$kc' -n kbo-system logs deploy/kbo-gateway-sftp-wrong-host-key | grep 'storage probe failed' | grep -q 'not in knownHosts'" ||
  { k -n kbo-system logs deploy/kbo-gateway-sftp-wrong-host-key --tail=20; fail "a storage with another host key pinned does not say why it fails"; }
[[ "$(phase backupstorage sftp-wrong-host-key)" != Ready ]] || fail "a storage with another host key pinned is Ready"
k delete backupstorage sftp-wrong-host-key --wait --timeout=120s >/dev/null

log "workload"
k apply -f "$e2e/workload.yaml" >/dev/null
k -n shop rollout status deploy/web --timeout=180s >/dev/null
wait_for 60 k -n shop exec deploy/web -- test -s /data/sub/blob.sha256
want_sum="$(k -n shop exec deploy/web -- cat /data/sub/blob.sha256 | cut -c1-64)"

log "backups"
for d in "${destinations[@]}"; do
  k apply -f - >/dev/null <<EOF
apiVersion: kbo.kubebench.io/v1alpha1
kind: Backup
metadata: {name: to-$d}
spec:
  storageRef: {name: $d}
  etcd: {enabled: false}
  manifests: {includedNamespaces: [shop]}
  volumes: {includedNamespaces: [shop]}
EOF
done
for d in "${destinations[@]}"; do
  finished backup "to-$d"
  [[ "$(k get backup "to-$d" -o jsonpath='{.status.volumes.completed}')" == 1 ]] || fail "to-$d did not copy the claim"
done

log "kbo storage verify"
for d in azure gcs sftp; do
  kbo_storage "$d" verify "to-$d"
  kbo_storage "$d" list | grep -q "^to-$d *Completed" || fail "kbo storage list of $d does not show to-$d"
done
kbo_storage sftp-encrypted verify to-sftp-encrypted --age-identity "$work/age-identity.txt" --encrypted-only
! kbo_storage sftp-encrypted verify to-sftp-encrypted >/dev/null 2>&1 || fail "the encrypted backup verifies without its key"
stored="$(docker exec "$prefix-sftp" head -c 21 /home/kbo/upload/e2e-enc/backups/to-sftp-encrypted/kbo-backup.json)"
[[ "$stored" == "age-encryption.org/v1" ]] || fail "the index on the SFTP server is not encrypted: $stored"
# Nothing of an interrupted upload stays behind on the server.
! docker exec "$prefix-sftp" find /home/kbo/upload -name '*~*.tmp' | grep -q . || fail "temporary files are left on the SFTP server"

log "restores"
for d in "${destinations[@]}"; do
  k apply -f - >/dev/null <<EOF
apiVersion: kbo.kubebench.io/v1alpha1
kind: Restore
metadata: {name: from-$d}
spec:
  backupRef: {name: to-$d}
  includedNamespaces: [shop]
  namespaceMapping: {shop: shop-$d}
EOF
done
for d in "${destinations[@]}"; do
  finished restore "from-$d"
  k -n "shop-$d" rollout status deploy/web --timeout=180s >/dev/null
  got_sum="$(k -n "shop-$d" exec deploy/web -- sha256sum /data/sub/blob.bin | cut -c1-64)"
  [[ "$got_sum" == "$want_sum" ]] || fail "the claim restored from $d differs: $got_sum != $want_sum"
  [[ "$(k -n "shop-$d" get secret api-key -o jsonpath='{.data.key}' | base64 -d)" == s3cr3t ]] || fail "the Secret restored from $d differs"
  echo "$d: the restored claim holds the backed-up data"
done

log "deleting a backup deletes its data"
for d in "${destinations[@]}"; do
  k delete backup "to-$d" --wait --timeout=180s >/dev/null
done
for d in azure gcs sftp; do
  ! kbo_storage "$d" show "to-$d" >/dev/null 2>&1 || fail "the data of to-$d is still in $d"
done
! kbo_storage sftp-encrypted show to-sftp-encrypted --age-identity "$work/age-identity.txt" >/dev/null 2>&1 ||
  fail "the data of to-sftp-encrypted is still in the storage"
! docker exec "$prefix-sftp" test -e /home/kbo/upload/e2e/backups/to-sftp || fail "the directory of to-sftp is left on the server"

log "PASS"
