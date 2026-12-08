## What and why

<!-- What does this change do and why? Link issues with "Fixes #123". -->

## How it was tested

<!-- Commands you ran, clusters you tried (k3d, k3s, kubeadm), storages you backed up to (S3-compatible, NFS, volume). -->

## Checklist

- [ ] Commits follow [Conventional Commits](https://www.conventionalcommits.org/) (`feat(restore): …`, `fix(gateway): …`) and are signed off (`git commit -s`)
- [ ] `test -z "$(gofmt -l .)" && go vet ./... && go test ./... && make lint chart-lint` passes
- [ ] API type changes come with `make generate` output (deepcopy code, CRDs, the chart's copy) committed
- [ ] Controller, agent or chart changes pass `make e2e`, or were tried on a disposable cluster with an explicit kubeconfig
- [ ] Changes to the storage format keep old backups readable, or bump the format version
- [ ] User-facing changes have an entry under `[Unreleased]` in `CHANGELOG.md` and updated docs
- [ ] Chart changes have `make manifests` output committed
