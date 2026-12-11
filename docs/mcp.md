# MCP server

`kbo mcp` serves kbo's tools over the Model Context Protocol, so that an
AI assistant can answer questions such as "did last night's backup
succeed?" or, when allowed, take a backup or start a restore. The tools
work on kbo's custom resources (BackupStorage, Backup, BackupSchedule,
Restore) through the Kubernetes API, exactly as `kubectl` does: the
operator then does the work.

## Tools

| Tool | Writes | What it does |
|---|---|---|
| `list_storages` | | BackupStorages with type, target, phase and number of backups |
| `list_backups` | | Backups, newest first; filters `storage`, `schedule`, `phase`, `limit` |
| `get_backup` | | One Backup: phase, size, datastore, manifests and every volume |
| `list_backup_contents` | | The parts of a Backup (a volume with its copy type, `Full` or `Incremental`); with `manifests: true` the objects in its manifest archive (filters `namespace`, `kind`); with `volume: <namespace>/<claim>` the files of that volume (path, type, size, mode, owner; filter `pathPrefix`); `limit` (default 200, at most 2000) |
| `list_schedules` | | BackupSchedules with schedule, time zone, retention, last and next run |
| `list_restores` | | Restores, newest first |
| `get_restore` | | One Restore: objects created, updated, skipped and failed, every volume |
| `create_backup` | yes | A Backup to a storage; optional `namespaces` (then without the datastore unless `datastore: true`), `datastore`, `manifests`, `volumes`, `ttl`, `applications` (each `{kind, namespace, name}` of a workload or `{helmRelease: true, namespace, name}`; then without the datastore unless `datastore: true`), and the run's limits `bandwidth` (a quantity of bytes per second such as `50Mi`, at least `64Ki`) and `priorityClassName` ([deployment.md](deployment.md#limiting-a-backups-impact)) |
| `create_restore` | yes | A Restore of a completed Backup; optional `namespaces`, `namespaceMapping`, `existingResourcePolicy` (`Skip` or `Update`), `manifests`, `volumes`, `overwrite`; selective with `objects` (each `{group, kind, namespace, name}`) and `volumeItems` (each `{namespace, claim, paths, targetClaim, targetPath}`), checked before the Restore is created ([configuration.md](configuration.md#selective-restores)); `bandwidth` and `priorityClassName` as for `create_backup` |
| `set_schedule_suspended` | yes | Suspends or resumes a BackupSchedule |
| `delete_backup` | yes | Deletes a Backup (and its data unless its `deletionPolicy` is `Retain`); `confirm` must repeat the name |

The writing tools exist only with `--allow-write`. Every tool carries the
MCP annotations (`readOnlyHint`, `destructiveHint`) so that clients can ask
before calling the destructive ones.

## What a backup holds

`list_backup_contents` always lists the parts of a backup from its status:
the datastore snapshot, the manifests and every volume with phase, sizes
and message, and for a volume whether its copy is `Full` or `Incremental`
(`copy`; with `parent`, `depth` and `bytesSaved` for an incremental one).
Asked for the objects or the files of a volume, it reads the archive
itself, as a stream, through the storage's gateway:

- The server signs a read token (access `r`) for the directory of that
  one part (`backups/<backup>/manifests` or
  `backups/<backup>/volumes/<namespace>/<claim>`), valid for 10 minutes,
  with the storage's **reader key**. The gateway accepts tokens of a
  reader key only for reading, so the server cannot write or delete
  anything in a storage, and it never sees storage credentials.
- The reader keys and gateway certificates are in the Secret
  `kbo-read-access` of the operator namespace (`--namespace`, default
  `$POD_NAMESPACE` or `kbo-system`). The chart's Role lets the server get
  that Secret and no other.
- Objects come from the archive's `index.json`, which is decoded record by
  record; the whole archive is read, so its checksums are verified.
- The files of a volume come from the copy's file index, which lists the
  whole tree also for an incremental copy (whose archive holds only what
  changed), so only that copy's directory is read; a copy made before kbo
  wrote file indexes is listed from its archive. A volume listing stops at
  the limit, so a large volume is not read to its
  end (`truncated: true` then says that more entries may follow).
- Encrypted storages are listed like others: the gateway decrypts.

The listings need `--storage-contents` (chart value
`mcp.storageContents: true`); without it, the default, the tool lists
the parts from the status only. The gateways are only reachable inside
the cluster, so the listings work from the in-cluster server.

The tool returns names, never contents, but a reader key is not limited
to names: whoever takes over the server's pod, or may get the Secret
`kbo-read-access`, can read every byte of every backup, the Secrets of
the manifest archives and the datastore snapshots included. Turn the
listings on only where the MCP server is protected like a component that
may read every Secret of the cluster.

## On your machine (standard input and output)

The assistant starts `kbo mcp` and talks to it over standard input and
output. It uses your kubeconfig, with your permissions:

```bash
kbo mcp --kubeconfig ~/.kube/config --context my-cluster            # read only
kbo mcp --kubeconfig ~/.kube/config --context my-cluster --allow-write
```

A client configuration in the common JSON form:

```json
{
  "mcpServers": {
    "kbo": {
      "command": "kbo",
      "args": ["mcp", "--context", "my-cluster"]
    }
  }
}
```

The `kbo` binary of every release is attached for Linux and macOS.

## In the cluster (streamable HTTP)

The chart runs the server as its own Deployment with `mcp.enabled=true`:

```bash
helm upgrade kbo oci://ghcr.io/shavell/charts/kbo -n kbo-system --reuse-values \
  --set mcp.enabled=true            # add --set mcp.allowWrite=true for the writing tools

kubectl -n kbo-system get secret kbo-mcp -o jsonpath='{.data.token}' | base64 -d; echo
kubectl -n kbo-system port-forward svc/kbo-mcp 8090:8090   # http://localhost:8090/mcp
```

Clients send the token as `Authorization: Bearer <token>`; a request
without it is refused with 401. The chart generates the token once and
keeps it across upgrades, or uses `mcp.existingSecret` (key `token`).
The server's ServiceAccount may only read kbo's kinds, and with
`mcp.allowWrite` also create and delete Backups and Restores and patch
BackupSchedules; with `mcp.storageContents` it may also get the Secret
`kbo-read-access` (see above). It cannot read any other Secret or
resource. Expose the Service outside the cluster only through TLS (an
Ingress or a gateway).

## Security

An assistant with `list_backup_contents` sees the names of every object
and file in a backup, not their contents (the server itself could read
them, see above). An assistant with the writing tools can start a
restore, which writes objects into the cluster (with `overwrite`,
also over files of a claim), and delete backups with their data. Give
`--allow-write` only to assistants whose actions you review, and prefer
the read-only server for monitoring. Everything the tools do is visible as
changes of kbo's objects and in the API server's audit log under the
identity the server runs as.
