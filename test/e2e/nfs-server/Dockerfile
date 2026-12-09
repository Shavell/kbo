# NFS test server of the end-to-end tests: the kernel NFS server in a container.
# It needs --privileged and loads the nfsd module of the host kernel.
FROM alpine:3.25@sha256:69447917796609cfd4bc55d0e4989e311549510ca3c5ee4eb768e25dce5f78bc
RUN apk add --no-cache nfs-utils rpcbind tini
COPY entrypoint.sh /entrypoint.sh
RUN chmod 0755 /entrypoint.sh
EXPOSE 111/tcp 111/udp 2049/tcp 20048/tcp 32765/tcp 32767/tcp
ENTRYPOINT ["/sbin/tini", "--", "/entrypoint.sh"]
