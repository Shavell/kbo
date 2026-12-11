# kbo plugin for KubeBench

An external UI plugin for KubeBench that shows kbo's objects of the active
cluster: storages (with whether the gateway encrypts them), backups,
schedules and restores, with their phase, size, parts and messages. A
click on a backup opens its details: a summary, its parts, every volume
with phase, method, copy (full, or incremental on which backup), size
and message, and its conditions, with the raw YAML one
button away; other rows open the object's YAML.

Users with write access can take a backup and start a restore with a
form, delete a backup or a restore, and suspend or resume a schedule.
"New backup" (Backups list, or "Back up" on a storage) asks for the
storage, the namespaces (names or `*` patterns, empty for all), which
parts to include (datastore snapshot, manifests, volume data), how
long to keep the backup and, optionally, its bandwidth (`50Mi`, at least
`64Ki`). "New restore" (Backups and Restores lists, or
"Restore" on a completed backup and in its details) asks for the backup,
the namespaces, namespace mapping rows, whether existing objects are
skipped or updated, whether volume data is restored and, optionally,
its bandwidth; it then asks for confirmation with a summary. Deletions and schedule changes ask for
confirmation too.

"Restore objects or files…" in a backup's details restores less than
the whole backup: single objects, typed one per line as
`Kind[.group] [namespace/]name` (for example `Deployment.apps shop/web`),
with the policy for existing objects and optionally the volume data of
named claims; or some paths of one of the backup's completed volumes,
typed one per line relative to the volume's root, into the claim itself
or into another claim of its namespace, optionally below a sub-directory,
replacing files that exist or leaving them; either way optionally with a
bandwidth, as "New restore". Objects and paths are typed
because the plugin cannot list what a backup holds: the manifests and the
file indexes are in the storage, which only kbo's gateway reads, with
tokens for one directory, and KubeBench's read-only API neither reads
Secrets nor proxies to services. The form checks what is typed as the
Restore's schema does; the MCP tool `list_backup_contents` or
`kbo storage download` lists a backup's objects and files.

The plugin reads through KubeBench's read-only Kubernetes API and changes
objects through KubeBench's apply and delete routes, so every change is
checked against the user's role on the cluster and recorded in KubeBench's
audit log. Lists refresh when the objects change. On a cluster without kbo
the plugin says that kbo is not installed. English, Turkish and German.

## Build

Requirements: Node.js 24 and npm.

```bash
cd kubebench-plugin
npm ci
npm run build          # dist/index.js and dist/plugin.json
npm test               # the unit tests of the forms, the status texts and the formats
```

Every release of kbo also attaches the built plugin as
`kbo-kubebench-plugin-<version>.tar.gz`.

## Install

Copy the two files into a folder named `kbo` in KubeBench's plugin
directory (`$KUBEBENCH_PLUGINS_DIR`, by default `$KUBEBENCH_DATA_DIR/plugins`):

```bash
# a VM installation
sudo mkdir -p /var/lib/kubebench/plugins/kbo
sudo tar -xzf kbo-kubebench-plugin-0.6.1.tar.gz -C /var/lib/kubebench/plugins/kbo

# Docker
docker run -d --name kubebench -p 9876:9876 -v kubebench-data:/data \
  -v "$PWD/plugins:/plugins:ro" -e KUBEBENCH_PLUGINS_DIR=/plugins ghcr.io/shavell/kubebench:0.8.4
```

Then an administrator enables "Backups" in KubeBench's Extensions view.
The plugin needs KubeBench 0.8 or later (plugin SDK API version 1).

`sdk/kubebench.d.ts` is the SDK's type declaration file of the KubeBench
release the plugin is built against.
