# Continuous Delivery plan

Status: **plan** (CI is live in `.github/workflows/ci.yml`; this document describes the release and deployment pipeline to build next).

## Goals

The load balancer must be easy to install for very different users:

| User | Wants | Deliverable |
|---|---|---|
| Hobbyist / friends' LAN | download, run | a single binary for their OS |
| Small server / VM | runs as a service, auto-restart | binary + systemd unit / Windows service |
| Docker users | `docker run` or compose | multi-arch container image |
| Cloud / Kubernetes | declarative deploy, rollbacks | Helm chart (later) |

Every release must be **reproducible, verifiable and reversible**.

## 1. Versioning and triggers

- **Semantic versioning**: `vMAJOR.MINOR.PATCH`. Breaking config changes bump MAJOR.
- A release starts only when a **tag** `v*` is pushed on a commit that already passed CI on `main`. No manual uploads.
- `main` is protected: changes arrive through pull requests with green CI (lint, tests on 3 OSes with `-race`, govulncheck, cross-builds).

## 2. Release workflow (`.github/workflows/release.yml`)

Tool: **GoReleaser** (`goreleaser/goreleaser-action@v7`, GoReleaser v2), the standard for Go projects.

On tag push:

1. **Build** static binaries (`CGO_ENABLED=0`, `-trimpath`, version stamped with `-ldflags -X main.version`) for linux/amd64, linux/arm64, linux/armv7 (Raspberry Pi), windows/amd64, darwin/amd64, darwin/arm64.
2. **Package** archives + `checksums.txt` + a changelog generated from commit messages.
3. **SBOM** (software bill of materials) for every archive, generated with Syft (SPDX format): the list of everything inside the binary.
4. **Container image**: multi-arch (amd64 + arm64) image on `ghcr.io/guy-uy/universal-lb`, built `FROM gcr.io/distroless/static:nonroot` (no shell, no package manager, runs as non-root: a tiny attack surface). Tags: `vX.Y.Z`, `vX.Y`, `latest`.
5. **Signing**: keyless **cosign** signatures for images and checksums using GitHub's OIDC identity (no secret keys to leak), plus GitHub **build provenance attestations** (`actions/attest-build-provenance`).
6. Publish the **GitHub Release** with all of the above.

Permissions for this workflow only: `contents: write` (release), `packages: write` (GHCR), `id-token: write` (keyless signing), `attestations: write`.

Users verify with:

```
cosign verify ghcr.io/guy-uy/universal-lb:vX.Y.Z \
  --certificate-identity-regexp 'https://github.com/guy-uy/Universal-LB/.github/workflows/release.yml@refs/tags/v.*' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com
gh attestation verify universal-lb_linux_amd64.tar.gz --repo guy-uy/Universal-LB
```

## 3. Deployment targets

### a. Single binary (LAN, friends, small VMs)
- Install script (`install.sh` / `install.ps1`) that downloads the right archive, **verifies the checksum**, and installs a **systemd unit** (Linux) or a Windows service.
- Config at `/etc/universal-lb/config.yaml` (or `%ProgramData%`), overridable with environment variables for secrets.

### b. Docker Compose (recommended for most self-hosters)
- `deploy/compose.yaml` with two services: `universal-lb` and `ollama` (the AI advisor), with a volume for models and the feedback dataset.
- Healthchecks use the admin endpoints `/healthz` (process alive) and `/readyz` (config loaded, at least one healthy backend).

### c. Kubernetes (high-traffic / cloud)
- Helm chart in `deploy/helm/universal-lb`: Deployment, Service, ConfigMap, liveness/readiness probes, PodDisruptionBudget, resource limits.
- Ollama as a separate Deployment (GPU node pool) or the advisor set to `rules` where no GPU exists.

## 4. Environments and promotion

GitHub **Environments** with protection rules:

1. `staging`: deployed automatically after every release (or every merge to `main` as a `:edge` image). Smoke test: start the LB with three test backends, run the CI load scenario, assert zero 5xx and that the advisor responds.
2. `production`: same artifact (never rebuilt), promoted only after **manual approval** in the GitHub UI.

## 5. Rollback

- Images and binaries are immutable and versioned: rollback = redeploy the previous tag (`helm rollback`, or change the compose image tag).
- Config changes are versioned with the deployment so a rollback restores both.
- The data plane never depends on the AI: a broken advisor release can be neutralized instantly with `PUT /control/mode {"mode":"off"}` without redeploying.

## 6. Prerequisites to add in code before CD

- [ ] `version` variable in `cmd/lb` set by `-ldflags`, shown in logs and `GET /version`.
- [ ] `/healthz` and `/readyz` admin endpoints.
- [ ] Environment-variable overrides for listen addresses and the admin API key (once security levels exist).
- [ ] `Dockerfile` (multi-stage, distroless) and `.goreleaser.yaml`.
- [ ] Optional: pin third-party actions to commit SHAs (Dependabot keeps them updated).

## References

- GoReleaser supply-chain example: https://github.com/goreleaser/goreleaser-example-supply-chain
- GoReleaser secure example (cosign + attestations): https://github.com/goreleaser/example-secure
- GoReleaser supply chain security: https://goreleaser.com/blog/supply-chain-security/
- GitHub: building and testing Go: https://docs.github.com/en/actions/tutorials/build-and-test-code/go
