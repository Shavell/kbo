# NFS test server of the end-to-end tests: the kernel NFS server in a container.
# It needs --privileged and loads the nfsd module of the host kernel.
FROM alpine:3.25@sha256:deacde40308b959536d03736c06b3d40e090189155a25fe244ec5c606cf9dc2e
RUN apk add --no-cache nfs-utils rpcbind tini
COPY entrypoint.sh /entrypoint.sh
RUN chmod 0755 /entrypoint.sh
EXPOSE 111/tcp 111/udp 2049/tcp 20048/tcp 32765/tcp 32767/tcp
ENTRYPOINT ["/sbin/tini", "--", "/entrypoint.sh"]
