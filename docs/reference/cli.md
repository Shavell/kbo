# kbo command reference

`kbo` is one binary with six commands. Administrators use `kbo storage`,
`kbo mcp` and `kbo version`; the other three run inside the pods the
operator creates and are documented here for completeness.

| Command | Who runs it | Purpose |
|---|---|---|
| [`kbo storage`](#kbo-storage) | administrators, on any machine | List, show, verify and download backups straight from a storage, without a cluster; make an encryption key |
| [`kbo mcp`](#kbo-mcp) | administrators, or the chart | Serve kbo's tools to AI assistants over the Model Context Protocol |
| [`kbo version`](#kbo-version) | anyone | Print the version |
| [`kbo manager`](#kbo-manager-internal) | the chart's Deployment (internal) | The controllers |
| [`kbo gateway`](#kbo-gateway-internal) | the operator, one Deployment per BackupStorage (internal) | The storage gateway |
| [`kbo agent <name>`](#kbo-agent-internal) | the operator, as Jobs (internal) | One agent of a backup or restore |

```text
$ kbo help
Usage: kbo <command> [arguments]

Commands:
  manager    run the controllers
  gateway    run a storage gateway (configured through its environment)
  agent      run one agent: etcd, manifests, volume-backup, volume-restore
             or manifests-restore (configured through its environment)
  storage    list, show, verify or download backups straight from a storage
  mcp        serve kbo's tools to AI assistants over the Model Context Protocol
  version    print the version

Run "kbo <command> -h" for the flags of a command.
```

## Getting the binary

Every release attaches `kbo_<version>_<os>_<arch>.tar.gz` for
`linux/amd64`, `linux/arm64`, `darwin/amd64` and `darwin/arm64`, with a
signed `SHA256SUMS`. The image `ghcr.io/shavell/kbo` holds the same
binary as its entrypoint. From a checkout, `make build` writes
`bin/kbo` (or `go build ./cmd/kbo`). `kbo agent` works on Linux only;
on macOS the binary is the storage tool and the MCP server.

## Conventions

- Flags follow Go's `flag` package: `-name` and `--name` are the same,
  a value goes after `=` or a space, and a boolean is turned off with
  `--name=false`. `kbo storage` also accepts flags after its arguments.
- `-h` or `--help` prints the usage of a command and exits with 0.
  `kbo agent` prints its usage with exit status 2, and `kbo gateway`
  takes no arguments and ignores them.
- `kbo manager`, `kbo gateway` and `kbo mcp` stop cleanly on `SIGTERM`
  or `SIGINT`.
- Errors go to standard error as `kbo <command>: <error>`; a usage
  error of `kbo storage` names its subcommand and is followed by the
  usage text. The agents log JSON lines and report in their termination
  message instead.

## Exit codes

| Code | Meaning |
|---|---|
| `0` | Success, or a help text was asked for. An agent that skipped its part (nothing it can do on this cluster or volume) also exits with 0 |
| `1` | The command failed: a storage that cannot be read, a backup that does not verify, a flag the command does not know, a missing required flag or environment variable, a failed agent |
| `2` | Usage error: no command or an unknown one, `kbo storage` without a subcommand, an unknown subcommand, the wrong number of arguments, `--encrypted-only` without `--age-identity`, `download` without `-o` (checked after the storage was opened), `kbo agent` without a known agent name or on a system other than Linux, `kbo mcp` with arguments |

## kbo storage

```text
kbo storage <command> [flags] [arguments]
```

Reads a storage directly: the bucket, the container, the SFTP
directory, the NFS export or the volume a BackupStorage points at. It needs no cluster and no running operator,
only read access to the storage, so it is how a datastore snapshot
reaches a control-plane node when the cluster is gone. It never writes
to the storage. Settings are also listed in
[configuration.md](../configuration.md#kbo-storage).

| Command | Arguments | What it does |
|---|---|---|
| `list` | none | The backups below `backups/`: name, phase, start time, size, Kubernetes version. A directory without an index shows `no index: unfinished or in progress` |
| `show` | `<backup>` | The backup's phase, times, size, warnings, cluster and message, then one line per part: `etcd`, `manifests`, `volume/<namespace>/<claim>` with phase, stored size and details (an incremental copy shows its parent, its depth and the bytes it did not store again) |
| `verify` | `<backup>` | Reads every chunk of every completed part and checks every checksum, including the file indexes and deletion lists of volumes; for an incremental volume copy it also finds the chain in the storage and reads the whole tree from it. Fails (exit 1) when any part fails |
| `download` | `<backup> <part>` with `-o <file>` | Writes the verified, decompressed data of one part (below) |
| `keygen` | none | Prints a new post-quantum age identity for an encrypted storage |

`download` parts:

| Part | Output |
|---|---|
| `etcd` | The datastore snapshot: the etcd snapshot file, or the SQLite database of a k3s server |
| `manifests` | A tar archive of YAML files and `index.json` ([backup-contents.md](../backup-contents.md#manifests)) |
| `volume/<namespace>/<claim>` | A tar archive of the claim's whole tree; an incremental copy is merged with its chain into the archive a full copy would be |

`-o -` writes to standard output. Otherwise the data goes to
`<file>.partial` first and is renamed to `<file>` only after every
checksum held, so a file with the requested name is always complete.
A part that did not complete has no data: `download` then fails with
`backup <backup> has no part "<part>" with data`. When a copy of an
incremental chain is missing, `download` and `verify` fail and name the
chain and the missing backup.

### Flags

| Flag | Type | Default | Meaning |
|---|---|---|---|
| `--dir <path>` | string | | The storage is a directory: a mounted NFS export or the contents of a volume |
| `--s3-endpoint <url>` | string | | The storage is a bucket at this S3 API URL (`https://host[:port]`) |
| `--s3-bucket <name>` | string | | The bucket; required with `--s3-endpoint` |
| `--s3-region <name>` | string | `us-east-1` | The bucket's region |
| `--s3-addressing-style <s>` | string | `Auto` | `Auto`, `Path` or `VirtualHosted` |
| `--s3-ca-file <file>` | string | | PEM certificates to trust for the endpoint, in addition to the system ones |
| `--azure-account <name>` | string | | The storage is a container of this Azure storage account |
| `--azure-container <name>` | string | | The container; required with `--azure-account` |
| `--azure-endpoint <url>` | string | `https://<account>.blob.core.windows.net` | The account's Blob service, as in `spec.azure.endpoint` |
| `--gcs-bucket <name>` | string | | The storage is this Google Cloud Storage bucket |
| `--gcs-endpoint <url>` | string | Google's | The JSON API, as in `spec.gcs.endpoint` |
| `--gcs-credentials-file <file>` | string | `$GOOGLE_APPLICATION_CREDENTIALS` | The JSON key of a service account. Without one, requests are not authenticated: for an emulator only |
| `--sftp-host <name>` | string | | The storage is a directory of this SFTP server |
| `--sftp-port <port>` | int | `22` | The port of its SSH service |
| `--sftp-path <dir>` | string | | The directory of `spec.sftp.path` |
| `--sftp-user <name>` | string | | The user to log in as |
| `--sftp-private-key <file>` | string | | A private key without a passphrase; tried before the password |
| `--sftp-known-hosts <file>` | string | | Required with `--sftp-host`: the server's host keys, in the format of `spec.sftp.knownHosts`. The host key is always checked |
| `--prefix <path>` | string | `""` | The `spec.prefix` of the BackupStorage |
| `--age-identity <file>` | string | | Age identities of an encrypted storage, one per line: the `identity` key of its encryption Secret |
| `--encrypted-only` | bool | `false` | With `--age-identity`: refuse objects that are not encrypted, like `spec.encryption.readUnencrypted: false` |
| `-o <file>` | string | | `download` only, required: the output file, `-` for standard output |

Give exactly one of `--dir`, `--s3-endpoint`, `--azure-account`,
`--gcs-bucket` and `--sftp-host`. There is no flag to skip TLS
verification or the check of an SFTP server's host key; use
`--s3-ca-file` for a private certificate authority.

Environment:

| Variable | Meaning |
|---|---|
| `AWS_ACCESS_KEY_ID` | S3: access key; required |
| `AWS_SECRET_ACCESS_KEY` | S3: secret key; required |
| `AWS_SESSION_TOKEN` | S3: session token of temporary credentials; optional |
| `AZURE_STORAGE_KEY` | Azure: a shared key of the account; give it or `AZURE_STORAGE_SAS_TOKEN` |
| `AZURE_STORAGE_SAS_TOKEN` | Azure: a shared access signature with read and list on the container |
| `GOOGLE_APPLICATION_CREDENTIALS` | GCS: the default of `--gcs-credentials-file` |
| `KBO_SFTP_PASSWORD` | SFTP: the password; optional with `--sftp-private-key` |

### Examples

An S3 bucket:

```bash
export AWS_ACCESS_KEY_ID='your-access-key-id' AWS_SECRET_ACCESS_KEY='your-secret-access-key'
S3="--s3-endpoint https://s3.example.com --s3-bucket backups --prefix clusters/production"
kbo storage list $S3
kbo storage show nightly-20261208020000 $S3
kbo storage verify nightly-20261208020000 $S3
kbo storage download nightly-20261208020000 etcd -o snapshot.db $S3
kbo storage download nightly-20261208020000 manifests -o - $S3 | tar -tf - | head
```

A container of Azure Blob Storage, with a SAS token that may read and
list:

```bash
export AZURE_STORAGE_SAS_TOKEN='sv=…&sp=rl&sig=…'
kbo storage list --azure-account kbobackups --azure-container backups --prefix clusters/production
```

A bucket of Google Cloud Storage, with a service account key:

```bash
kbo storage verify nightly-20261208020000 --gcs-bucket kbo-backups \
  --gcs-credentials-file kbo-backups-key.json --prefix clusters/production
```

A directory of an SFTP server; `known_hosts` holds the line of
`spec.sftp.knownHosts`:

```bash
kbo storage download nightly-20261208020000 etcd -o snapshot.db \
  --sftp-host files.example.com --sftp-path /backups --sftp-user kbo \
  --sftp-private-key ~/.ssh/kbo-backup --sftp-known-hosts known_hosts --prefix clusters/production
```

An NFS export, mounted read-only on the machine first:

```bash
sudo mount -t nfs -o ro,nfsvers=4.1 nfs.example.com:/exports/kbo /mnt/kbo
kbo storage list --dir /mnt/kbo --prefix clusters/production
kbo storage download nightly-20261208020000 volume/shop/data -o data.tar \
  --dir /mnt/kbo --prefix clusters/production
```

A directory: the contents of the volume a `pvc` storage uses, or a copy
of a storage made with any file tool. `--dir` is the directory that
holds the prefix (the root of the volume or export), not the backup's
directory:

```bash
kbo storage list --dir /srv/kbo-copy --prefix clusters/production
```

An encrypted storage: pass the identity file. Get it from your offline
copy, or from the Secret while the cluster still exists:

```bash
kubectl -n kbo-system get secret kbo-age -o jsonpath='{.data.identity}' | base64 -d >kbo-age.txt
kbo storage verify nightly-20261208020000 $S3 --age-identity kbo-age.txt --encrypted-only
```

Without `--age-identity` the commands read the ciphertext and say so:
`list` notes `encrypted: pass --age-identity with the key that encrypted it`
for every encrypted backup, and `show`, `verify` and `download` fail
with `backup <backup> is encrypted: pass --age-identity <file> with the key that encrypted it`.

What `verify` and `download` print (the format is fixed; sizes and
names vary):

```text
ok      manifests: 1 chunks, 1.4 MiB stored, 3.0 MiB of data
ok      volume/shop/data: 1 chunks, 256.6 KiB stored, 270.5 KiB of data; incremental on nightly-20261207020000, the chain of 3 copies verified
Backup nightly-20261208020000: all 2 parts verified
volume/shop/data of backup nightly-20261208020000 is incremental: merging the chain nightly-20261206020000 -> nightly-20261207020000 -> nightly-20261208020000
wrote data.tar (24.3 MiB, verified)
```

A part that fails is a line `FAILED  <part>: <error>`, and the command
ends with `<n> of <m> parts of backup <backup> failed verification`.

### kbo storage keygen

```bash
kbo storage keygen >kbo-age.txt
kubectl -n kbo-system create secret generic kbo-age --from-file=identity=kbo-age.txt
```

Writes a hybrid post-quantum age identity (`AGE-SECRET-KEY-PQ-1…`) in
the format of an age identity file, with the creation time and the
public key (`age1pq1…`) as comments. It takes no flags and needs no
storage. Keep a copy of the file outside the cluster; see
[deployment.md](../deployment.md#encryption).

## kbo mcp

```text
kbo mcp [flags]
```

Serves kbo's tools to AI assistants over the Model Context Protocol: on
standard input and output by default, for a client that starts the
command, or over streamable HTTP at `/mcp` with `--listen`. The tools
act with the identity of the kubeconfig, or of the pod's ServiceAccount.
Setup and the tool list: [mcp.md](../mcp.md).

| Flag | Type | Default | Meaning |
|---|---|---|---|
| `--kubeconfig <file>` | string | `$KUBECONFIG`, `~/.kube/config`, or the pod's ServiceAccount | Kubeconfig file |
| `--context <name>` | string | the current context | Kubeconfig context |
| `--allow-write` | bool | `false` | Add the tools that take a backup, start a restore, suspend or resume a schedule and delete a backup |
| `--listen <addr>` | string | | Serve streamable HTTP on this address (`:8090`) instead of standard input and output; plain HTTP, `GET /healthz` answers `ok` |
| `--token-file <file>` | string | `$KBO_MCP_TOKEN` | File with the bearer token HTTP clients must send as `Authorization: Bearer <token>`; at least 16 characters |
| `--namespace <name>` | string | `$POD_NAMESPACE`, else `kbo-system` | The operator namespace, with the gateways and the Secret `kbo-read-access` |
| `--storage-contents` | bool | `false` | Let `list_backup_contents` list the objects and files inside a backup, read through the gateways with read tokens valid for 10 minutes |

Environment:

| Variable | Meaning |
|---|---|
| `KUBECONFIG` | Kubeconfig files, when `--kubeconfig` is not given |
| `KBO_MCP_TOKEN` | The bearer token, when `--token-file` is not given |
| `POD_NAMESPACE` | Default of `--namespace` |

```bash
kbo mcp --context my-cluster                     # read-only, standard input and output
kbo mcp --context my-cluster --allow-write
KBO_MCP_TOKEN="$(head -c 24 /dev/urandom | base64)" kbo mcp --listen 127.0.0.1:8090
```

`--storage-contents` needs `get` on the Secret `kbo-read-access` and a
network path to the gateways, which are reachable only inside the
cluster; the reader keys in that Secret read every backup in full
([security.md](../security.md)).

## kbo version

```text
$ kbo version
kbo 0.7.0 (commit <short-commit>, built <date>)
```

`kbo --version` is the same. A binary built without release flags prints
`kbo dev (commit none, built unknown)`.

## kbo manager (internal)

```text
kbo manager [flags]
```

Runs the four controllers (BackupStorage, Backup, BackupSchedule,
Restore), the metrics endpoint and the health probes. The chart runs it
as the Deployment `<release>` (`kbo` for the release name `kbo`), container
`manager`, and passes its flags from the values; edit the Deployment's
`args` only with plain manifests. The table matches
[configuration.md](../configuration.md#manager-flags).

| Flag | Type | Default | Meaning |
|---|---|---|---|
| `--namespace` | string | `$POD_NAMESPACE` | Operator namespace; required |
| `--image` | string | `$KBO_IMAGE` | Image of the gateway and agent pods; required (the chart passes its own image) |
| `--image-pull-policy` | string | `IfNotPresent` | Pull policy of those pods |
| `--image-pull-secrets` | string | `""` | Comma-separated names of pull secrets of those pods |
| `--manifests-service-account` | string | `kbo-agent-manifests` | ServiceAccount of the manifests agent; it may read every resource |
| `--restore-service-account` | string | `kbo-agent-restore` | ServiceAccount of the manifests-restore agent; it may write every resource |
| `--agent-resources` | JSON | requests `50m`/`64Mi`, limit `1Gi` | Resources of agent containers |
| `--agent-priority-class-name` | string | `""` | PriorityClass of agent pods whose Backup or Restore names none |
| `--gateway-resources` | JSON | requests `20m`/`64Mi`, limit `1Gi` | Resources of gateway containers |
| `--chunk-size` | int (bytes) | `0`, meaning 1 GiB | Size of the chunks backups are stored in |
| `--metrics-bind-address` | string | `:8080` | Metrics endpoint; `0` turns it off |
| `--health-probe-bind-address` | string | `:8081` | `/healthz` and `/readyz` |
| `--leader-elect` | bool | `true` | Elect a leader with the lease `kbo-manager`, so that only one replica acts |
| `--kubeconfig` | string | in-cluster | Kubeconfig file, for running outside the cluster |
| `--zap-log-level` | level | `info` | `debug`, `info`, `error`, `panic` or a number |
| `--zap-encoder` | `json` or `console` | `json` | Log format (the chart passes `config.logFormat`) |
| `--zap-devel` | bool | `false` | Development defaults: console encoder, debug level |
| `--zap-stacktrace-level` | level | `error` | Level from which stack traces are logged |
| `--zap-time-encoding` | string | `rfc3339` | `epoch`, `millis`, `nano`, `iso8601`, `rfc3339` or `rfc3339nano` |

The resource flags take a Kubernetes `ResourceRequirements` object as
JSON; it replaces the default as a whole:

```text
--agent-resources={"requests":{"cpu":"50m","memory":"64Mi"},"limits":{"memory":"1Gi"}}
```

Environment:

| Variable | Meaning |
|---|---|
| `POD_NAMESPACE` | Default of `--namespace`; the chart sets it from the downward API |
| `KBO_IMAGE` | Default of `--image` |
| `KUBECONFIG` | Kubeconfig, when the manager runs outside a pod and `--kubeconfig` is not given |
| `HTTPS_PROXY`, `HTTP_PROXY`, `NO_PROXY` | Proxy of the manager's own connections (chart value `extraEnv`) |

At start the manager asks the API server for its version and fails with
`ask the API server for its version: …` when it cannot reach it.

## kbo gateway (internal)

```text
kbo gateway
```

Serves the storage of one BackupStorage to the agents over HTTPS
(TLS 1.3, port 8443) and is the only pod with the storage's credentials
or mount. The operator creates it as the Deployment
`kbo-gateway-<storage>` in the operator namespace and configures it
entirely through its environment; it takes no flags.

| Variable | Meaning |
|---|---|
| `KBO_STORE` | `s3`, `azure`, `gcs`, `sftp` or `fs`; required |
| `KBO_STORE_PREFIX` | The storage's `spec.prefix` |
| `KBO_READ_ONLY` | `true` for a read-only storage: nothing is written or swept |
| `KBO_FS_ROOT` | `fs`: the mounted export or volume (`/storage`); required |
| `KBO_S3_ENDPOINT`, `KBO_S3_BUCKET`, `KBO_S3_REGION`, `KBO_S3_ADDRESSING_STYLE` | `s3`: the bucket |
| `KBO_S3_CA_FILE` | `s3`: extra PEM certificates to trust |
| `KBO_S3_INSECURE_SKIP_TLS_VERIFY` | `s3`: `true` skips certificate verification |
| `AWS_ACCESS_KEY_ID`, `AWS_SECRET_ACCESS_KEY`, `AWS_SESSION_TOKEN` | `s3`: credentials, from the storage's Secret |
| `KBO_AZURE_ACCOUNT`, `KBO_AZURE_CONTAINER`, `KBO_AZURE_ENDPOINT` | `azure`: the container |
| `AZURE_STORAGE_KEY`, `AZURE_STORAGE_SAS_TOKEN` | `azure`: one of them, from the storage's Secret |
| `KBO_GCS_BUCKET`, `KBO_GCS_ENDPOINT` | `gcs`: the bucket |
| `KBO_GCS_CREDENTIALS` | `gcs`: the service account's JSON key itself, from the storage's Secret; required |
| `KBO_SFTP_HOST`, `KBO_SFTP_PORT`, `KBO_SFTP_PATH`, `KBO_SFTP_USER` | `sftp`: the server, the directory and the login |
| `KBO_SFTP_KNOWN_HOSTS` | `sftp`: the server's host keys (`spec.sftp.knownHosts`); required |
| `KBO_SFTP_PASSWORD`, `KBO_SFTP_PRIVATE_KEY` | `sftp`: the password and the private key itself, from the storage's Secret; at least one |
| `KBO_TOKEN_KEY` | File with the key that signs the agents' tokens; required |
| `KBO_READER_TOKEN_KEY` | File with the reader key (read tokens of the MCP server); optional |
| `KBO_TLS_CERT`, `KBO_TLS_KEY` | Files of the gateway's certificate and key; required |
| `KBO_LISTEN` | Listen address; `:8443` by default |
| `KBO_AGE_IDENTITY_FILE`, `KBO_AGE_RECIPIENTS_FILE` | Age keys of an encrypted storage |
| `KBO_AGE_READ_UNENCRYPTED` | `false` refuses objects that are not encrypted |
| `KBO_BANDWIDTH` | Bytes per second of object data the gateway receives and sends, all requests together (`spec.gateway.bandwidth`); optional |

A writable gateway removes, at start, temporary files (`fs`, `sftp`) and
pending multipart uploads (`s3`) older than 24 hours that interrupted
uploads left. It
logs JSON lines to standard error and never logs credentials or tokens.

## kbo agent (internal)

```text
kbo agent etcd|manifests|volume-backup|volume-restore|manifests-restore
```

Runs one agent as the container of a Job the operator creates; Linux
only. Before its first request an agent waits up to 3 minutes for its
gateway to be ready. It reports its result as JSON in the container's
termination message (`ok`, `skipped`, `message`, counters) and exits with
0 for done or skipped and 1 for failed. Logs are JSON lines on standard
error.

| Agent | Runs in | Does |
|---|---|---|
| `etcd` | operator namespace, on a control-plane node (any node for an `External` etcd) | Datastore snapshot: etcd, or the SQLite database of a k3s server |
| `manifests` | operator namespace | Exports and cleans every object (or the selected ones) |
| `volume-backup` | the claim's namespace | Archives one claim, read live or from a snapshot |
| `volume-restore` | the claim's namespace | Fills one claim |
| `manifests-restore` | operator namespace | Applies manifests and writes the restore report |

Environment of every agent:

| Variable | Meaning |
|---|---|
| `KBO_GATEWAY_URL` | `https://kbo-gateway-<storage>.<namespace>.svc:8443` |
| `KBO_GATEWAY_CA` | The gateway's certificate (PEM) |
| `KBO_GATEWAY_TOKEN` | Token for `KBO_PREFIX` |
| `KBO_PREFIX` | The artifact directory the agent writes or reads |
| `KBO_CHUNK_SIZE` | Chunk size in bytes; optional |
| `KBO_BANDWIDTH` | Bytes per second the agent's uploads and downloads may take together: its share of the run's `spec.bandwidth`; optional |
| `KBO_COMPRESSION` | zstd level of what the agent stores: `Fastest`, `Default`, `Better` or `Best`; optional, `Default` |
| `KBO_NODE_NAME` | The node the pod runs on |
| `KBO_TERMINATION_LOG` | Where the result is written; `/dev/termination-log` by default |

Per agent:

| Agent | Variables |
|---|---|
| `etcd` | `KBO_DATASTORE` (`etcd` or `sqlite`), `KBO_DISTRIBUTION`; for etcd `KBO_ETCD_ENDPOINTS` (comma-separated), `KBO_ETCD_CACERT`, `KBO_ETCD_CERT`, `KBO_ETCD_KEY`; for SQLite `KBO_SQLITE_PATH`, `KBO_WORK_DIR` (scratch directory, the system's temporary directory by default) |
| `manifests` | `KBO_SPEC` (the Backup's `spec.manifests` as JSON), `KBO_APPLICATIONS` (`spec.applications` as JSON) |
| `volume-backup` | `KBO_NAMESPACE`, `KBO_CLAIM`, `KBO_RUN_AS`, `KBO_VOLUME_METHOD`, `KBO_SNAPSHOT_TIME` (a claim read from a snapshot); for an incremental copy `KBO_PARENT_BACKUP`, `KBO_PARENT_PREFIX`, `KBO_PARENT_TOKEN`, `KBO_CHANGE_DETECTION` |
| `volume-restore` | `KBO_NAMESPACE`, `KBO_CLAIM`, `KBO_BACKUP`, `KBO_OVERWRITE`, `KBO_CHAIN` (the parents of an incremental copy with their read tokens, as JSON) |
| `manifests-restore` | `KBO_NAME` (the Restore), `KBO_BACKUP`, `KBO_SPEC` (the Restore's spec as JSON), `KBO_STAGE`, `KBO_NAMESPACE` (operator namespace), `KBO_REPORT_TOKEN`, `KBO_REPORT_PREFIX` |

The volume agents read or write the claim at `/data`; the `manifests`
and `manifests-restore` agents talk to the API server with their
ServiceAccount. The contract is in [design.md](../design.md#5-agents).
