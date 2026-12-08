# Security policy

## Supported versions

kbo is before 1.0. Security fixes are made for the latest minor release
line only.

| Version | Supported |
|---|---|
| 0.1.x | yes |

## Reporting a vulnerability

Please **do not open a public issue** for a security problem.

Report it privately through GitHub's private vulnerability reporting:
[github.com/Shavell/kbo/security/advisories/new](https://github.com/Shavell/kbo/security/advisories/new)
(repository **Security** tab → **Report a vulnerability**).

Include what you can of:

- the kbo version (`kbo version`, the image tag of the `kbo` Deployment
  or `status.version` of a Backup) and how it is installed (Helm chart,
  manifests);
- the affected component (manager, storage gateway, an agent, the
  `kbo storage` tool, the chart, a custom resource);
- steps to reproduce, or a proof of concept against a test cluster;
- the impact you see (for example: a token reaches a directory it was
  not issued for, a restore writes outside its volume, a storage
  credential appears in a log or a status).

We acknowledge reports within a few working days, keep you informed while
we investigate, and credit you in the release notes unless you prefer
otherwise. Please give us reasonable time to release a fix before you
disclose the issue.

## Security model in short

- **Backups are cluster-admin power.** Whoever may create a Backup can
  copy every Secret and volume of the cluster to a storage; whoever may
  create a BackupStorage chooses where. Grant the kbo kinds like
  `cluster-admin`.
- **Credentials in one pod.** The storage credentials and the NFS or
  volume mount exist only in the storage gateway pod, which has no
  Kubernetes API access.
- **Narrow tokens.** Agents reach the gateway over TLS 1.3 with tokens
  signed by the operator, limited to one directory, one access level and
  the run's time.
- **Checked data.** Every upload is committed only when its SHA-256
  matches; every read checks the SHA-256 of each chunk and of the whole
  part.
- **Backups contain Secrets.** The manifests and the datastore snapshot
  hold every Secret of the cluster, unencrypted by kbo. Protect the
  storage accordingly.
- **Least privilege per pod.** Only the datastore agent needs the
  `privileged` Pod Security level (a read-only `hostPath` on a
  control-plane node and, for etcd, host network); every other pod in the
  operator namespace meets `restricted`.
- **No tracking.** No telemetry and no connection that an administrator
  did not configure.

The full threat model and a hardening checklist for administrators are in
[docs/security.md](docs/security.md).

## How the code and the releases are checked

- **Scanning on every push to `main` and every pull request**: CodeQL
  (`security-extended`, Go and TypeScript), govulncheck (also weekly),
  golangci-lint with `gosec`, and dependency review of pull requests.
  Findings appear in the repository's **Security > Code scanning**.
- **Fuzzing**: everything that parses data from a storage or the network
  has a Go fuzz test; every fuzz target runs on pushes to `main` and
  weekly.
- **OpenSSF Scorecard** rates the repository's supply-chain practices
  weekly: [scorecard.dev](https://scorecard.dev/viewer/?uri=github.com/Shavell/kbo).
- **Dependency updates**: Dependabot proposes weekly updates of the Go
  modules, the plugin's npm packages, the Docker base images (pinned by
  digest) and the GitHub Actions (pinned by commit SHA).
- **Signed releases**: the image and the chart are signed keylessly with
  cosign by the release workflow, the image carries build provenance and
  an SBOM, and `SHA256SUMS` of the release files is signed. Verify a
  download before you install it:

  ```bash
  cosign verify-blob --bundle SHA256SUMS.sigstore.json \
    --certificate-identity-regexp '^https://github\.com/Shavell/kbo/\.github/workflows/release\.yml@refs/tags/' \
    --certificate-oidc-issuer https://token.actions.githubusercontent.com \
    SHA256SUMS
  sha256sum --check --ignore-missing SHA256SUMS

  cosign verify ghcr.io/shavell/kbo:<version> \
    --certificate-identity-regexp '^https://github\.com/Shavell/kbo/\.github/workflows/release\.yml@refs/tags/' \
    --certificate-oidc-issuer https://token.actions.githubusercontent.com
  cosign verify ghcr.io/shavell/charts/kbo:<version> \
    --certificate-identity-regexp '^https://github\.com/Shavell/kbo/\.github/workflows/release\.yml@refs/tags/' \
    --certificate-oidc-issuer https://token.actions.githubusercontent.com

  gh attestation verify oci://ghcr.io/shavell/kbo:<version> --repo Shavell/kbo
  ```

  [docs/releasing.md](docs/releasing.md#verifying-a-release) has the details.
