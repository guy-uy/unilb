# Deploying UniLB

Four ways to run it, from simplest to most "cloud". All of them run the same
program, configured the same way.

| You have | Use | Section |
|---|---|---|
| Docker on one machine | `docker run` or Docker Compose | [1](#1-docker), [2](#2-docker-compose) |
| A Linux server or VM, no Docker | the binary + systemd | [3](#3-linux-service-systemd) |
| A Kubernetes cluster | the manifest | [4](#4-kubernetes) |

## Settings that matter in every setup

| Setting | Where | Why |
|---|---|---|
| `UNILB_ADMIN_TOKEN` | environment | Protects the admin API and dashboard. **Required** whenever the admin port can be reached from another machine, which is always the case in a container. At least 16 characters: `openssl rand -hex 24`. |
| `UNILB_BACKENDS` | environment | Backends without a config file: `web-1=http://10.0.0.5:80,web-2=http://10.0.0.6:80`. Replaces the file's list. |
| `UNILB_CONFIG` | environment | Path of the config file (same as `-config`). |
| `UNILB_DATA_DIR` | environment | Where UniLB keeps files it makes: the local CA, and `state.json` with your dashboard changes. The image and the systemd unit set `/var/lib/unilb`: keep it on a volume. |
| `TZ` | environment | Time zone for policy hours like "09:00-18:00". Containers default to UTC. Example: `TZ=Europe/London`. |
| `log.format: json` | config | One JSON object per log line, for log collectors. The container image sets it. |
| `log.access: true` | config | One line per request (or the `-access-log` flag). Off by default. |
| `proxy.max_body_size` | config | Largest upload accepted, e.g. `100MB`. Off by default. |
| `admin.allowed_hosts` | config | Extra names the dashboard may be opened by when it has no token. |
| `allow` | config | Who may use the apps: `lan`, `localhost`, `any`, IPs and networks (or the `-allow` flag). Per route too. |
| `users` | config | Name and password hash pairs (`unilb -hash-password`). Visitors must log in. Per route too. |
| `https.listen` | config | Turns HTTPS on, e.g. `:8443` (or the `-https` flag). Certificates from the local CA, or `cert_file`/`key_file`. See [https.md](https.md). |

Password hashes under `users:` may live in the config file: they can't be
turned back into passwords, but keep the file readable by you only anyway.
Inside a container every visitor can appear to come from the container
network's gateway, a private address, so `allow: [lan]` lets everyone in
there: rely on passwords instead.

Secrets go in the **environment**, never in the config file: config files get
committed, copied and shared, and a token in one leaks with it.

Two endpoints on the admin port need no token, because orchestrators call them:

- `GET /healthz`: liveness. "The process is alive." If it fails, restart it.
- `GET /readyz`: readiness. "At least one backend can take traffic." If it
  fails, stop sending users here, but don't restart: it may just be waiting
  for backends to come back.

## 1. Docker

The image is about 19 MB: our binary on top of
[distroless](https://github.com/GoogleContainerTools/distroless), which has no
shell and no package manager. It runs as an unprivileged user (65532).

```sh
docker run -d --name unilb \
  -p 8080:8080 -p 127.0.0.1:9090:9090 \
  -e UNILB_BACKENDS="web-1=http://10.0.0.5:80,web-2=http://10.0.0.6:80" \
  -e UNILB_ADMIN_TOKEN="$(openssl rand -hex 24)" \
  -e TZ=Europe/London \
  -v unilb-data:/var/lib/unilb \
  --read-only --cap-drop ALL --security-opt no-new-privileges:true \
  --restart unless-stopped \
  ghcr.io/guy-uy/unilb:0.1.0
```

- `-p 127.0.0.1:9090:9090` publishes the dashboard on this machine only. The
  traffic port `8080` stays open to the network.
- The volume keeps the AI feedback dataset when the container is replaced.
- `--read-only --cap-drop ALL`: the container can't modify itself and has no
  Linux privileges. It doesn't need any.
- To reach a server on the same machine from inside a container, use
  `http://host.docker.internal:<port>`.

For a full config (AI advisor, policy, health checks), mount your own file:
`-v ./config.yaml:/etc/unilb/config.yaml:ro`. Set `admin.listen: ":9090"`
in it: inside a container, `127.0.0.1` would only be reachable from the
container itself.

**Upgrading** means replacing the container with a newer tag. In-flight
requests finish first: on `docker stop`, the load balancer stops accepting
connections and waits up to 15 s for requests that are still running.
**Rolling back** means running the previous tag again.

## 2. Docker Compose

[`compose.yaml`](../compose.yaml) is a complete demo: the load balancer plus
three fake backends, one of them slow.

```sh
printf 'UNILB_ADMIN_TOKEN=%s\nTZ=Europe/London\n' "$(openssl rand -hex 24)" > .env
docker compose up --build
```

- Traffic: http://localhost:8080
- Dashboard: http://localhost:9090 (paste the token from `.env`)

With the **local AI advisor** (adds Ollama, downloads a ~5 GB model once):

```sh
docker compose -f compose.yaml -f compose.ai.yaml up --build
```

Until the model is ready, or whenever it fails, the rules advisor decides.
That's the `fallback: rules` setting. If Ollama already runs on your computer,
skip `compose.ai.yaml` and point the config at `http://host.docker.internal:11434`.
For a GPU, uncomment the `deploy:` block in `compose.ai.yaml`.

For real servers, replace the backends in
[`deploy/compose-config.yaml`](../deploy/compose-config.yaml).

## 3. Linux service (systemd)

Each [release](https://github.com/guy-uy/unilb/releases) has archives
for Linux (amd64, arm64, armv7 for Raspberry Pi), Windows and macOS. Each
archive contains the `unilb` binary, a sample config and the service file.

```sh
tar xzf unilb_0.1.0_linux_amd64.tar.gz
sudo install -m 0755 unilb /usr/local/bin/unilb
sudo install -d /etc/unilb
sudo install -m 0640 config.yaml /etc/unilb/config.yaml   # then edit it
printf 'UNILB_ADMIN_TOKEN=%s\n' "$(openssl rand -hex 24)" | sudo tee /etc/unilb/env > /dev/null
sudo chmod 0600 /etc/unilb/env
sudo cp deploy/systemd/unilb.service /etc/systemd/system/
sudo systemctl daemon-reload && sudo systemctl enable --now unilb
journalctl -u unilb -f
```

The service file ([`deploy/systemd/unilb.service`](../deploy/systemd/unilb.service))
runs the load balancer as a throwaway user with a read-only system and no
privileges. It restarts the load balancer if it crashes and gives it 20 s to
drain on stop. Set `feedback_file: /var/lib/unilb/feedback.jsonl`: that
folder is the only one it may write to.

## 4. Kubernetes

[`deploy/kubernetes/unilb.yaml`](../deploy/kubernetes/unilb.yaml)
has a ConfigMap, a Deployment with liveness and readiness probes, and two
Services. The traffic Service is a public `LoadBalancer`; the admin Service is
reachable only inside the cluster.

```sh
kubectl create namespace unilb
kubectl -n unilb create secret generic unilb --from-literal=admin-token="$(openssl rand -hex 24)"
kubectl -n unilb apply -f deploy/kubernetes/unilb.yaml
kubectl -n unilb port-forward deploy/unilb 9090    # dashboard
```

To change the config, edit the ConfigMap and `kubectl apply` it: no
rollout needed. Kubernetes updates the mounted file within about a minute,
and UniLB applies it on its own (see "Change the config while it runs" in
the README). Keep it mounted as a folder, as here: a `subPath` mount never
receives updates.

It runs **one replica**. The control plane keeps its pending suggestions and
history in memory, so two replicas would make separate decisions. Sharing that
state between replicas is on the roadmap.

The manifest is validated against the Kubernetes schemas with `kubeconform`,
but it hasn't been deployed to a live cluster yet.

## How releases work (CD)

```
git tag -a v0.1.0 -m "v0.1.0" && git push origin v0.1.0
```

Pushing a version tag starts [`.github/workflows/release.yml`](../.github/workflows/release.yml):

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

### Verifying a release yourself

```sh
cosign verify ghcr.io/guy-uy/unilb:0.1.0 \
  --certificate-identity-regexp '^https://github.com/guy-uy/unilb/\.github/workflows/release\.yml@refs/tags/v' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com
gh attestation verify unilb_0.1.0_linux_amd64.tar.gz --repo guy-uy/unilb
```

### Try a release locally (nothing is published)

```sh
docker run --rm -v "$PWD:/src" -w /src -v /var/run/docker.sock:/var/run/docker.sock \
  goreleaser/goreleaser:v2.20.6 release --snapshot --clean --skip=sign
```

### Rolling back

Releases are immutable: rolling back means deploying the previous version
(`docker run ...:0.1.0`, `kubectl set image`, or the previous archive). If a
new AI behaviour is the problem, you don't even need to redeploy: set the
control mode to `off` from the dashboard, or with
`PUT /control/mode {"mode":"off"}`. Traffic keeps flowing, because the data
plane never depends on the AI.

## Where to deploy next

The pipeline ends at a verified, published release. Deploying it to *your*
servers is one more job. The simplest secure option: on the server, a timer
or a tool like [Watchtower](https://containrrr.dev/watchtower/) pulls the new
signed tag. The server pulls; CI never needs SSH keys to your machines. For
Kubernetes, a GitOps tool (Argo CD, Flux) does the same: it watches the
manifest in git and applies changes.
