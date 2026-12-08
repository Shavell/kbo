# kbo plugin for KubeBench

An external UI plugin for KubeBench that shows kbo's objects of the active
cluster: storages, backups, schedules and restores, with their phase, size,
parts and messages. Users with write access can back up to a storage now,
restore a backup, delete a backup or a restore, and suspend or resume a
schedule; each action asks for confirmation. Rows open the object's YAML.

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
```

Every release of kbo also attaches the built plugin as
`kbo-kubebench-plugin-<version>.tar.gz`.

## Install

Copy the two files into a folder named `kbo` in KubeBench's plugin
directory (`$KUBEBENCH_PLUGINS_DIR`, by default `$KUBEBENCH_DATA_DIR/plugins`):

```bash
# a VM installation
sudo mkdir -p /var/lib/kubebench/plugins/kbo
sudo tar -xzf kbo-kubebench-plugin-0.3.0.tar.gz -C /var/lib/kubebench/plugins/kbo

# Docker
docker run -d --name kubebench -p 9876:9876 -v kubebench-data:/data \
  -v "$PWD/plugins:/plugins:ro" -e KUBEBENCH_PLUGINS_DIR=/plugins ghcr.io/shavell/kubebench:0.8.4
```

Then an administrator enables "Backups" in KubeBench's Extensions view.
The plugin needs KubeBench 0.8 or later (plugin SDK API version 1).

`sdk/kubebench.d.ts` is the SDK's type declaration file of the KubeBench
release the plugin is built against.
