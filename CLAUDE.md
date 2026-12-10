# kbo — notes for AI assistants

kbo, the Kubernetes Backup Operator, is a Kubernetes backup suite: etcd
or k3s SQLite snapshots, cleaned manifests and file-level volume data to
S3-compatible storage, NFS or a volume. **Go** (the version in `go.mod`),
controller-runtime, client-go, etcd client, a pure-Go SQLite driver (no
cgo). One binary `cmd/kbo` with
the commands `manager`, `gateway`, `agent <name>`, `storage` and
`version`, in one distroless image; API in `api/v1alpha1` (group
`kbo.kubebench.io`, all kinds cluster-scoped, category `kbo`, short names
`kbst`, `kbb`, `kbs`, `kbr`); code in `internal/` (`controller`,
`gateway`, `agent/{etcd,manifests,volume,restore}`, `store/{fs,s3,crypt}`,
`artifact`, `layout`, `clean`, `filter`, `retention`); chart in
`charts/kbo`; manifests in `deploy/kubernetes`; an external KubeBench UI
plugin in `kubebench-plugin/` (TypeScript, Vite). Contract:
`docs/design.md` (when code and contract disagree, fix one in the same
change). Docs: `docs/architecture.md`, `docs/configuration.md`,
`docs/deployment.md`, `docs/backup-contents.md`, `docs/security.md`,
`docs/releasing.md`.

Rules that matter here:

- **API types**: the Go types and their kubebuilder markers are the
  reference; validation is the CRD schema plus CEL rules, no webhooks.
  After a change run `make generate` (deepcopy, `config/crd`, the copy in
  `charts/kbo/files/crds`) and commit the output. Every switch defaults to
  on (`isTrue`).
- **Controllers** (`internal/controller`): one reconciler per kind; Jobs
  carry `app.kubernetes.io/managed-by: kbo` and are owned by their Backup
  or Restore; agent results come from the termination message. Status
  phases and the `Ready`, `Complete` and `Failed` conditions follow
  design §2.
- **Gateway**: the only pod with storage credentials or mounts. Everything
  else uses a token from `storageAccess.token` limited to one prefix, one
  access level (`r`, `w`, `a`) and the run's time. Never widen a token or
  hand credentials to an agent.
- **Agents** never log credentials, tokens or stored data. Anything that
  parses data from a storage or the network gets a fuzz test (`FuzzXxx`).
- **Storage format** (`internal/layout`, `internal/artifact`) is read by
  other tools: the index is written last; a change old readers cannot
  read needs a new format version.
- **Chart and manifests**: `deploy/kubernetes/kbo.yaml` is rendered from
  the chart (`make manifests`); commit it. The release workflow checks
  that the tag matches `charts/kbo/Chart.yaml` (`version`, `appVersion`)
  and `kubebench-plugin/plugin.json`.
- Verify with `test -z "$(gofmt -l .)" && go vet ./... && go test ./... &&
  make lint chart-lint`; controller, agent or chart changes also with
  `make e2e` (throwaway k3d clusters prefixed `kbo-e2e`, needs Docker,
  k3d, kubectl, Helm and the host's `nfsd` module). Plugin changes:
  `cd kubebench-plugin && npm ci && npm run build && npm test`.
- User-visible changes get a line under `## [Unreleased]` in
  `CHANGELOG.md` (Keep a Changelog).
- Commits: Conventional Commits with a `Signed-off-by` line
  (`git commit -s`) and the attribution trailer the session prescribes;
  never push or touch remotes unless asked. Docs, comments, commits and
  pull requests are English only and never name other products
  (CONTRIBUTING.md "Language and wording"). People are "administrators";
  "the operator" is the software.
- Test anything that changes cluster state only on disposable local
  clusters (k3d/kind) with an explicit `--kubeconfig`/`KUBECONFIG`, never
  a shared context; clean up afterwards.
