# Releasing

How a version gets out, and the checklist it must pass first.

## Checklist

Ticked = true for v0.1.0. CI checks the tests, builds, installers, smoke
test, vulnerability scan and workflow audit on every push; go through the
rest again before each release.

### Features
- [x] Routing, load balancing, health checks and safe retries, with end-to-end tests
- [x] Access control, HTTPS with the local CA, metrics, saved settings, live reload
- [x] AI advisor with verification and guardrails; its benchmark is in [ai-advisor.md](ai-advisor.md)
- [x] What this version does *not* do is said in the README

### Bugs
- [x] No known bug left open
- [x] All tests pass on Linux (with the race detector), Windows and macOS
- [x] Bugs found in review got a regression test along with the fix

### Easy to start
- [x] One command to install on Linux, macOS and Windows, tested by CI on all three
- [x] One command to run as a Linux service: tested on port 80, upgrade, broken config, uninstall
- [x] `docker run` works without any setting: the dashboard token makes itself
- [x] A Compose file to copy next to your own apps
- [x] `-demo`, and `-init` that writes what you'd type

### Containers
- [x] amd64, arm64 and armv7 images, without a shell, as a non-root user
- [x] Works read-only with every Linux capability dropped (smoke test)
- [x] Base images pinned by digest; the image scanned with Trivy: nothing found
- [x] Kubernetes manifest valid against the schemas (not yet run on a live cluster)

### Security
- [x] No known vulnerability in the code we call (govulncheck, on every push)
- [x] No secret, private e-mail address or large file anywhere in the git history
- [x] The dashboard is private by default and never exposed without a token
- [x] Service and container run unprivileged; systemd rates the unit 1.9 "OK"
- [x] Workflows audited (zizmor), actions pinned by commit, least privilege
- [x] Releases signed, with provenance and an SBOM; installers verify checksums

### Documentation
- [x] A short README; recipes, reference and a from-zero guide behind it
- [x] Changelog, contributing guide, code of conduct, security policy, issue forms

### Going public (**by hand**, first release only, in this order)
- [x] Choose a license and add it as `LICENSE` (MIT): without one, nobody may legally use the code
- [ ] Rename the repository to `unilb`: every link, the Go module and the signature checks use that name
- [ ] Make the repository public: provenance attestations and CodeQL need it
- [ ] Turn on private vulnerability reporting, secret scanning and push protection (Settings → Advanced Security)
- [ ] Protect `main`: changes through pull requests, CI must pass
- [ ] Date the changelog section, then tag (below)
- [ ] After the workflow: make the `unilb` package public (Packages → unilb → Package settings), as GitHub creates it private
- [ ] Run the README's install commands once on a clean machine

## Every release

1. In [CHANGELOG.md](../CHANGELOG.md), put a heading with the version and date
   under "Unreleased".
2. Check that CI is green on `main`.
3. Tag it:

   ```sh
   git tag -a v0.1.0 -m "v0.1.0" && git push origin v0.1.0
   ```

Pushing the tag starts [`release.yml`](../.github/workflows/release.yml):

1. **Verify.** Vet and race-detector tests run again on the exact tagged
   commit. A tag on a broken commit never becomes a release.
2. **Build once.** [GoReleaser](https://goreleaser.com) compiles static
   binaries for 7 platforms with the version stamped in (`unilb -version`).
   `-trimpath` and a fixed timestamp make the builds reproducible: the same tag
   always gives byte-identical binaries.
3. **Package.** Archives, `checksums.txt`, an SBOM (the list of everything
   inside) for each archive, and a changelog.
4. **Image.** [`build/release.Dockerfile`](../build/release.Dockerfile) copies
   the *same* binaries into a multi-arch image (amd64, arm64, armv7) on
   `ghcr.io/guy-uy/unilb`. Tags: `0.1.0`, `0.1`, `latest`. Pre-releases
   (`v0.2.0-rc.1`) don't move `latest`.
5. **Sign.** Keyless [cosign](https://docs.sigstore.dev): GitHub certifies
   "built by this repository's release workflow", and the signature is
   recorded in a public log. No private key exists, so none can leak. GitHub
   build-provenance attestations are added for the archives and the image.
6. **Smoke test.** The published image is pulled back and its signature is
   checked. Then [`scripts/smoke-test.sh`](../scripts/smoke-test.sh) starts it
   with two backends and checks that it becomes healthy, that traffic is
   spread, that the token is enforced, that a dead backend goes unnoticed, and
   that it stops cleanly.

CI runs the same smoke test on every push, against an image built from
source. A broken Dockerfile is caught long before a release.

Each job gets only the permissions it needs. Only the release job can write
packages and request a signing identity.

## Try a release locally (nothing is published)

```sh
docker run --rm -e GOTOOLCHAIN=auto -v "$PWD:/src" -w /src -v /var/run/docker.sock:/var/run/docker.sock \
  goreleaser/goreleaser:v2.20.6 release --snapshot --clean --skip=sign
```

Then install from it, on a machine you can throw away:

```sh
sudo scripts/install-test.sh dist
```
