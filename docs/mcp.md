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
| `list_schedules` | | BackupSchedules with schedule, time zone, retention, last and next run |
| `list_restores` | | Restores, newest first |
| `get_restore` | | One Restore: objects created, updated, skipped and failed, every volume |
| `create_backup` | yes | A Backup to a storage; optional `namespaces` (then without the datastore unless `datastore: true`), `datastore`, `manifests`, `volumes`, `ttl` |
| `create_restore` | yes | A Restore of a completed Backup; optional `namespaces`, `namespaceMapping`, `existingResourcePolicy` (`Skip` or `Update`), `volumes` |
| `set_schedule_suspended` | yes | Suspends or resumes a BackupSchedule |
| `delete_backup` | yes | Deletes a Backup (and its data unless its `deletionPolicy` is `Retain`); `confirm` must repeat the name |

The writing tools exist only with `--allow-write`. Every tool carries the
MCP annotations (`readOnlyHint`, `destructiveHint`) so that clients can ask
before calling the destructive ones.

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
BackupSchedules; it cannot read Secrets or any other resource. Expose the
Service outside the cluster only through TLS (an Ingress or a gateway).

## Security

An assistant with the writing tools can start a restore, which writes
objects into the cluster, and delete backups with their data. Give
`--allow-write` only to assistants whose actions you review, and prefer
the read-only server for monitoring. Everything the tools do is visible as
changes of kbo's objects and in the API server's audit log under the
identity the server runs as.
