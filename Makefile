# kbo build entry points. `make` (or `make help`) lists the targets.
#
# Build metadata comes from git: VERSION from scripts/version.sh, COMMIT and
# DATE from the checked-out commit. Override any of them on the command line,
# e.g. `make build VERSION=0.1.0`.

SHELL := bash
.SHELLFLAGS := -Eeuo pipefail -c
.DEFAULT_GOAL := help
.DELETE_ON_ERROR:
MAKEFLAGS += --no-builtin-rules

VERSION ?= $(shell scripts/version.sh)
COMMIT  ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo none)
# Commit time rather than wall-clock time keeps builds reproducible.
DATE    ?= $(shell TZ=UTC git log -1 --format=%cd --date=format-local:%Y-%m-%dT%H:%M:%SZ 2>/dev/null || date -u +%Y-%m-%dT%H:%M:%SZ)
override VERSION := $(patsubst v%,%,$(VERSION))
COMMIT := $(COMMIT)
DATE   := $(DATE)

IMAGE ?= ghcr.io/shavell/kbo
BIN   := bin/kbo
PKG   := github.com/Shavell/kbo/internal/version
LDFLAGS := -s -w -X $(PKG).Version=$(VERSION) -X $(PKG).Commit=$(COMMIT) -X $(PKG).Date=$(DATE)

# Tools, pinned; run with `go run` so nothing is installed globally.
CONTROLLER_GEN := go run sigs.k8s.io/controller-tools/cmd/controller-gen@v0.23.0
GOLANGCI_LINT  := go run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.15.0
GOVULNCHECK    := go run golang.org/x/vuln/cmd/govulncheck@v1.10.0
PROMTOOL       := go run github.com/prometheus/prometheus/cmd/promtool@v0.316.0

SHELL_SCRIPTS := $(wildcard scripts/*.sh test/e2e/*.sh test/e2e/nfs-server/*.sh) test/e2e/gcs-token/cgi-bin/token

.PHONY: help version generate build test test-race fuzz lint vuln chart-lint alert-test manifests image e2e e2e-datastore e2e-kubeadm e2e-snapshots e2e-incremental e2e-drill e2e-upgrade e2e-chaos e2e-app e2e-destinations e2e-limits e2e-selective-restore clean

##@ General

help: ## Show this help
	@awk 'BEGIN { FS = ":.*## " } \
	  /^##@/ { printf "\n%s\n", substr($$0, 5) } \
	  /^[a-z0-9-]+:.*## / { printf "  %-14s %s\n", $$1, $$2 }' $(MAKEFILE_LIST)
	@echo

version: ## Print the build version
	@echo '$(VERSION)'

##@ Build

generate: ## Regenerate deepcopy code, CRDs and the chart's copy of them
	$(CONTROLLER_GEN) object paths=./api/...
	$(CONTROLLER_GEN) crd paths=./api/... output:crd:dir=config/crd
	find charts/kbo/files/crds -name '*.yaml' -delete
	cp config/crd/*.yaml charts/kbo/files/crds/

build: ## Build bin/kbo
	CGO_ENABLED=0 go build -trimpath -ldflags '$(LDFLAGS)' -o $(BIN) ./cmd/kbo

image: ## Build the container image for the local platform
	docker build --build-arg VERSION=$(VERSION) --build-arg COMMIT=$(COMMIT) --build-arg DATE=$(DATE) \
	  -t $(IMAGE):$(VERSION) .

manifests: ## Render deploy/kubernetes/kbo.yaml from the chart
	scripts/render-manifests.sh

##@ Quality

test: ## Run the Go tests
	go test ./...

test-race: ## Run the Go tests with the race detector
	go test -race ./...

fuzz: ## Run every fuzz target for 30 s (FUZZTIME=…)
	@for pkg in $$(go list ./...); do \
	  for f in $$(go test -list '^Fuzz' $$pkg | grep '^Fuzz' || true); do \
	    echo "== $$pkg $$f"; go test -run='^$$' -fuzz="^$$f$$" -fuzztime=$${FUZZTIME:-30s} $$pkg; \
	  done; \
	done

lint: ## gofmt, go vet, golangci-lint, shellcheck
	test -z "$$(gofmt -l .)" || { gofmt -l .; exit 1; }
	go vet ./...
	$(GOLANGCI_LINT) run
	shellcheck $(SHELL_SCRIPTS)

vuln: ## Check the dependencies for known vulnerabilities
	$(GOVULNCHECK) ./...

chart-lint: ## Lint and render the chart with every values file in charts/kbo/ci
	helm lint charts/kbo
	@for f in charts/kbo/ci/*.yaml; do \
	  echo "== $$f"; helm lint charts/kbo -f $$f >/dev/null; \
	  helm template kbo charts/kbo -n kbo-system --kube-version 1.35.0 -f $$f >/dev/null; \
	done
	@# "helm upgrade --reuse-values" from an older chart renders without the
	@# values that chart did not have; their defaults must still hold.
	helm template kbo charts/kbo -n kbo-system --kube-version 1.35.0 --set rbac.hooks=null | grep -q 'resources: \[pods/exec\]' || \
	  { echo "rbac.hooks unset does not default to true"; exit 1; }
	helm template kbo charts/kbo -n kbo-system --kube-version 1.35.0 --set prometheusRule.enabled=true \
	  --set prometheusRule.backupAgeFactor=null --set prometheusRule.backupAgeGraceSeconds=null | \
	  grep -q 'kbo_schedule_interval_seconds) \* 1 + 7200$$' || \
	  { echo "prometheusRule.backupAgeFactor and backupAgeGraceSeconds unset do not default to 1 and 7200"; exit 1; }
	scripts/render-manifests.sh --check

alert-test: ## Check the chart's alert rules and run their unit tests (test/alerts)
	helm template kbo charts/kbo -n kbo-system --kube-version 1.35.0 --set prometheusRule.enabled=true \
	  --show-only templates/prometheusrule.yaml | \
	  python3 -c 'import sys, yaml; d = yaml.safe_load(sys.stdin); yaml.safe_dump({"groups": d["spec"]["groups"]}, sys.stdout)' \
	  >test/alerts/rules.yaml
	cd test/alerts && $(PROMTOOL) check rules rules.yaml && $(PROMTOOL) test rules alerts_test.yaml

e2e: ## Run the end-to-end test on k3d (needs docker, k3d, kubectl, helm)
	test/e2e/run.sh

e2e-datastore: ## Run the datastore restore procedures (SQLite, embedded etcd) on k3d
	test/e2e/datastore-restore.sh

e2e-kubeadm: ## Run the kubeadm test (datastore backup and restore, a claim restored) on kind (needs kind)
	test/e2e/kubeadm.sh

e2e-snapshots: ## Run the volume snapshot test with the CSI hostpath driver on k3d
	test/e2e/snapshots.sh

e2e-incremental: ## Run the incremental volume copy test (schedule, chain, retention) on k3d
	test/e2e/incremental.sh

e2e-drill: ## Run the disaster-recovery drill (PostgreSQL, schedule, lost cluster, restore) on k3d, about 15 min
	test/e2e/drill.sh

e2e-app: ## Run the application backup test (a Helm release and a StatefulSet, restored after their namespaces are gone) on k3d
	test/e2e/app.sh

e2e-destinations: ## Run the Azure Blob Storage, GCS and SFTP destination test against emulators on k3d
	test/e2e/destinations.sh

e2e-limits: ## Run the run limits test (bandwidth, resources and priority class of agents) on k3d
	test/e2e/limits.sh

e2e-selective-restore: ## Run the selective restore test (single files of a volume and single objects, from a chain) on k3d
	test/e2e/selective-restore.sh

e2e-upgrade: ## Run the upgrade test from KBO_UPGRADE_FROM (default v0.4.0) to this code on k3d
	test/e2e/upgrade.sh

e2e-chaos: ## Run the fault injection test (killed pods, storage outages, full export) on k3d
	test/e2e/chaos.sh

clean: ## Remove build outputs
	go clean -cache -testcache >/dev/null 2>&1 || true
	find bin dist build -mindepth 1 -delete 2>/dev/null || true
