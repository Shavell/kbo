#!/bin/sh
# Kernel NFS server in a container. All nfsd state lives in this container's network namespace.
# The data volume must be mounted at $NFS_ROOTDIR (default /nfsroot); it becomes the NFSv4 pseudo-root
# ([exports] rootdir= in nfs.conf), so the SAME path (/export/...) works for NFSv3 and NFSv4 clients.
# (The container's own "/" is overlayfs and cannot be the NFSv4 pseudo-root.)
set -eu
log() { echo "[$(date -u +%Y-%m-%dT%H:%M:%SZ)] $*"; }

: "${NFS_ROOTDIR:=/nfsroot}"
: "${NFS_GRACE_TIME:=10}"      # seconds (kernel minimum 10); default kernel value is 90
: "${NFS_LEASE_TIME:=10}"
: "${NFS_THREADS:=8}"
: "${NFS_EXPORTS_FILE:=/etc/exports}"

# 1. nfsd control filesystem. Mounting it autoloads the nfsd module on the host kernel (alias fs-nfsd).
grep -q ' /proc/fs/nfsd nfsd ' /proc/mounts || mount -t nfsd nfsd /proc/fs/nfsd
mkdir -p /var/lib/nfs/rpc_pipefs /var/lib/nfs/v4recovery /var/lib/nfs/sm /var/lib/nfs/sm.bak /run/rpcbind
grep -q ' /var/lib/nfs/rpc_pipefs rpc_pipefs ' /proc/mounts || mount -t rpc_pipefs sunrpc /var/lib/nfs/rpc_pipefs || log "WARN: rpc_pipefs mount failed"

# 2. nfs.conf: alternative root for all exports
cat > /etc/nfs.conf <<EOC
[exports]
rootdir=$NFS_ROOTDIR
EOC

# 3. exports (paths are relative to rootdir): default set used by the tests unless a file was provided
if ! grep -qE '^[[:space:]]*[^#[:space:]]' "$NFS_EXPORTS_FILE" 2>/dev/null; then
  mkdir -p "$NFS_ROOTDIR/export/nrs" "$NFS_ROOTDIR/export/rs" "$NFS_ROOTDIR/export/as"
  cat > "$NFS_EXPORTS_FILE" <<EOX
/export/nrs *(rw,sync,no_subtree_check,no_root_squash,insecure,fsid=101)
/export/rs  *(rw,sync,no_subtree_check,root_squash,insecure,fsid=102)
/export/as  *(rw,sync,no_subtree_check,all_squash,anonuid=65532,anongid=65532,insecure,fsid=103)
EOX
fi
log "exports (relative to $NFS_ROOTDIR):"; cat "$NFS_EXPORTS_FILE"

# 4. rpcbind (portmapper; needed for NFSv3 MOUNT/NLM/NSM lookups, not for NFSv4) and statd (NSM)
rpcbind -w
rpc.statd --no-notify --port 32765 --outgoing-port 32766 || log "WARN: rpc.statd failed"
# 5. shorten the NFSv4 grace/lease so a fresh server accepts OPENs quickly
echo "$NFS_LEASE_TIME" > /proc/fs/nfsd/nfsv4leasetime || true
echo "$NFS_GRACE_TIME" > /proc/fs/nfsd/nfsv4gracetime || true
# 6. export and start
exportfs -ra
rpc.nfsd --nfs-version 3 --nfs-version 4 --nfs-version 4.1 --nfs-version 4.2 "$NFS_THREADS"
log "nfsd versions: $(cat /proc/fs/nfsd/versions)  threads: $(cat /proc/fs/nfsd/threads)"
exportfs -v
log "ready"
# 7. mountd in the foreground keeps the container alive
exec rpc.mountd --foreground --port 20048 --nfs-version 3 --nfs-version 4
