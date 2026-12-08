# Contributing to kbo

Thank you for helping. This guide covers the development set-up, the rules
the code base relies on, how to extend kbo, the checks to run and how pull
requests are handled. Before you start on something large, open an issue
so we can agree on the approach. [ROADMAP.md](ROADMAP.md) lists the
candidates for later versions; propose additions or changes to it in an
issue.

## Development set-up

Requirements: Go (the version in `go.mod`), make and `shellcheck`; Docker,
Helm, kubectl and k3d for the end-to-end test; Node.js 24 and npm for the
KubeBench plugin.

```bash
git clone https://github.com/Shavell/kbo.git && cd kbo
make build                        # bin/kbo
make test                         # unit tests
make e2e                          # end-to-end test on throwaway k3d clusters
```

- Test anything that changes cluster state only on a **disposable** local
  cluster (k3d or kind), and always pass that cluster's kubeconfig
  explicitly (`--kubeconfig` or `KUBECONFIG`) so that a shared or
  production context is never used. Clean up what the test created (or
  delete the cluster) afterwards. `make e2e` follows this rule: it creates
  clusters, containers and a network prefixed `kbo-e2e`, never uses the
  default kubeconfig and removes everything at the end (`test/e2e/run.sh
  --keep` leaves them for inspection).
- `make e2e` runs a kernel NFS server in a privileged container, which
  loads the host's `nfsd` module.
- Generated files are committed: the deepcopy code
  (`api/v1alpha1/zz_generated.deepcopy.go`), the CRDs in `config/crd/`
  and their copy in `charts/kbo/files/crds/` (`make generate`), and
  `deploy/kubernetes/kbo.yaml` (`make manifests`). CI fails when any of
  them is stale.

## Architecture in brief

- `api/v1alpha1`: the four kinds, their defaults and validation markers.
- `cmd/kbo`: one binary with the commands `manager`, `gateway`, `agent`,
  `storage` and `version`.
- `internal/controller`: the reconcilers and the pods they create;
  `internal/gateway`: the storage gateway and its tokens;
  `internal/agent/...`: the datastore, manifests, volume and restore
  agents; `internal/store`, `internal/artifact` and `internal/layout`: the
  storage back ends and the storage format; `internal/clean`: the
  cleaning of manifests.
- `charts/kbo`, `deploy/kubernetes`, `kubebench-plugin`, `test/e2e`.

Read [docs/architecture.md](docs/architecture.md), and for behaviour the
contract [docs/design.md](docs/design.md). When code and contract disagree,
fix one of them in the same change.

## Rules

**Language and wording**

- Repository documentation, code comments, commit messages and pull
  requests are in English only.
- Docs, CHANGELOG entries, commit messages and pull requests describe kbo
  on its own and do not name other products. Name a third-party program
  only when the reader needs it to act (`etcdutl`, `zstd`, Helm) or to
  know whether their environment is covered (k3s, kubeadm).
- People who run kbo are "administrators"; "the operator" is the
  software.

**API types**

- The Go types in `api/v1alpha1` are the reference. Defaults and limits
  are kubebuilder markers, cross-field rules are CEL rules; there are no
  admission webhooks.
- After a change run `make generate` and commit the deepcopy code and the
  CRDs. A field is added, never renamed or retyped, within `v1alpha1`
  unless the CHANGELOG says how to migrate.

**Controllers and agents**

- One reconciler per kind. Every object kbo creates carries
  `app.kubernetes.io/managed-by: kbo`; Jobs are owned by their Backup or
  Restore.
- Agents get their work from the environment and report through the
  termination message (`agent.Result`); they never log credentials,
  tokens or stored data.
- Only the storage gateway holds storage credentials or mounts. Anything
  else reaches a storage through the gateway with a token for one
  directory.

**Storage format**

- The layout is a format other tools read: every reader and writer goes
  through `internal/layout` and `internal/artifact`. A change that old
  readers cannot read needs a new format version and a CHANGELOG entry.
- Everything that parses data from a storage or the network has a fuzz
  test next to it (`FuzzXxx`).

**Style**

- Go: `gofmt`, `go vet`, idiomatic errors, table tests with fake clients.
- A package's doc comment says what it is for. No license headers in
  files.
- Small focused files, accurate comments, meaningful tests, no dead code.

## Extending kbo

[docs/architecture.md](docs/architecture.md) shows where each piece lives.

- **A storage back end**: implement `store.Store` in `internal/store/<name>`
  and pass `internal/store/storetest`; add the spec to
  `BackupStorageSpec`, the gateway's environment in
  `internal/controller/storage_resources.go` and the opening in
  `cmd/kbo/gateway.go` and `cmd/kbo/storage.go`.
- **A cleaning rule**: `internal/clean/kinds.go` for a kind,
  `internal/clean/clean.go` for metadata; add a test case and list the
  rule in [docs/backup-contents.md](docs/backup-contents.md).
- **A datastore source**: a distribution in `api/v1alpha1`, its plan in
  `internal/controller/datastore_plan.go`, and the agent in
  `internal/agent/etcd`.

## Checks

Run before you push:

```bash
test -z "$(gofmt -l .)" && go vet ./... && go test ./... && make lint chart-lint
```

`make lint` runs gofmt, go vet, golangci-lint and shellcheck;
`make chart-lint` lints and renders the chart with every values file in
`charts/kbo/ci/` and checks that `deploy/kubernetes/kbo.yaml` is current.
Changes to the controllers, the agents or the chart should also pass
`make e2e`. `make test-race`, `make fuzz` and `make vuln` run the tests
with the race detector, every fuzz target and govulncheck.

CI runs all of this on every pull request, plus the plugin build and the
end-to-end test; see [docs/releasing.md](docs/releasing.md#continuous-integration).

## Commits

Use [Conventional Commits](https://www.conventionalcommits.org/):

```
feat(restore): map namespaces of RoleBinding subjects
fix(gateway): refuse a token for another prefix
docs: describe the NFS mount options
```

Common types: `feat`, `fix`, `perf`, `refactor`, `test`, `docs`, `build`,
`ci`, `chore`. The scope is the area (`api`, `controller`, `agent`,
`gateway`, `store`, `s3`, `chart`, `e2e`, `kubebench-plugin`, …). The body
explains why. Keep each commit focused and building.

## Pull requests

1. Fork, create a branch from `main`, and keep it up to date by rebasing.
2. Fill in the pull request template: what and why, how you tested it.
3. Add a line under `## [Unreleased]` in [CHANGELOG.md](CHANGELOG.md) for
   every user-visible change, and update the docs it affects.
4. A maintainer reviews; please answer review comments with follow-up
   commits, which are squashed or rebased when merging.

Report security issues privately, not in a pull request: see
[SECURITY.md](SECURITY.md).

## License

kbo is licensed under the [GNU General Public License v3.0](LICENSE)
(`GPL-3.0-only`). By contributing you agree that your contribution is
licensed under the same terms (inbound = outbound).

## Developer Certificate of Origin

Every commit must carry a `Signed-off-by:` line (`git commit -s`), which
certifies the [Developer Certificate of Origin 1.1](https://developercertificate.org/):
you wrote the change or otherwise have the right to submit it under the
project's license.
