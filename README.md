# UniLB

**A tiny reverse proxy and load balancer with an AI co-pilot that you supervise.**

Put your machines behind it: cloud VMs, a box on your LAN, a friend's laptop.
It spreads the traffic, routes around failures, and an optional *local* AI
suggests how to rebalance, explained in plain English. Nothing changes unless
you approve it, or until you let it act on its own.

[![CI](https://github.com/guy-uy/unilb/actions/workflows/ci.yml/badge.svg)](https://github.com/guy-uy/unilb/actions/workflows/ci.yml)
![Go](https://img.shields.io/badge/go-1.27-00ADD8?logo=go&logoColor=white)
![Image](https://img.shields.io/badge/image-%3C20%20MB-2496ED?logo=docker&logoColor=white)

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/dashboard-dark.png">
  <img alt="Dashboard: live network map, backends, and an AI suggestion waiting for approval" src="docs/dashboard-light.png">
</picture>

## Why

- **Lightweight.** One 8 MB static binary, a container image under 20 MB, a
  single dependency. It runs anywhere, Raspberry Pi included.
- **You stay in control.** The AI can only *turn down* a backend from the
  weight you set, never up past it. Every suggestion is fact-checked against
  the measured numbers, and you can lock any backend or switch the AI off with
  one click.
- **It speaks your language.** Tell it *"backup-1 is overflow only: keep it
  low between 09:00 and 18:00"*, and it applies the policy at the right hours.
- **Private and free.** The AI runs locally through [Ollama](https://ollama.com).
  No API keys, and no data leaves your network. No GPU? The built-in rules
  advisor needs nothing.
- **Production basics built in.** Health checks, safe retries, graceful
  shutdown, a token-protected admin API, signed multi-platform releases.

## Quick start

**See it in 10 seconds**: one command starts UniLB, three built-in demo
backends (one of them slow) and some traffic.

```sh
go run github.com/guy-uy/unilb/cmd/unilb@latest -demo
```

Open http://127.0.0.1:9090 and watch the traffic flow. Within about 10
seconds the advisor suggests turning down the slow backend. Hover the
suggestion to preview the new split, then approve it.

**Put it in front of your own servers**: list them, that's the whole setup.

```sh
unilb localhost:3000 localhost:3001                  # names come from host:port
unilb web=10.0.0.5:80 api=https://10.0.0.6:8443      # or name them
unilb -listen :80 -health /healthz app1:8080 app2:8080
```

No config file needed: the proxy listens on `:8080`, the dashboard on
`127.0.0.1:9090`, and health checks ask for `/` (any 2xx or 3xx counts as
up). Add a `config.yaml` when you want more.

**With Docker:**

```sh
docker run -d -p 8080:8080 -p 127.0.0.1:9090:9090 \
  -e UNILB_ADMIN_TOKEN="$(openssl rand -hex 24)" \
  ghcr.io/guy-uy/unilb 10.0.0.5:80 10.0.0.6:80
```

Or the full demo with Compose, local AI included:
`docker compose -f compose.yaml -f compose.ai.yaml up` (see the guide below).

More setups (Compose with the local AI, systemd, Kubernetes) are in
**[docs/deployment.md](docs/deployment.md)**.

## How it works

```
             ┌──────── CONTROL PLANE (every few seconds) ─────────┐
             │ stats + your policy ──▶ advisor (rules or local AI) │
             │   ──▶ verify against the numbers ──▶ guardrails     │
             │   ──▶ mode: off / suggest (you approve) / auto      │
             └───────────────────────┬─────────────────────────────┘
                                     ▼ scale: 1-100% of your weight
             ┌──────── DATA PLANE (every request) ─────────────────┐
  client ──▶ │ proxy ──▶ balancer (weight × scale) ──▶ backends    │
             │   └── failures ──▶ health checks ◀── probes         │
             └─────────────────────────────────────────────────────┘
```

The **data plane** never waits for the AI. It forwards every request,
retries safe ones (GET, HEAD) on another backend, and takes failing backends
out of rotation.

The **control plane** looks at the numbers every few seconds and proposes
changes. Each proposal passes three checks before anything moves:

1. **Verify.** It must agree with the measurements. Raising a slow or
   failing backend is vetoed, and so is lowering a healthy one without a
   policy reason.
2. **Guardrails.** At most halve or double per step, a cooldown between
   changes, a minimum share, and locked or unhealthy backends are never
   touched.
3. **Mode.** `off`, `suggest` (waits for your Approve) or `auto`.

Load balancing algorithms: `round_robin`, `weighted_round_robin`,
`least_connections`.

## The AI advisor

The model picks *decrease*, *increase* or *hold* for each backend and says
why. The code does the arithmetic: latency ratios, error rates, whether "now"
is inside a policy's time window. Small models are good with language and
unreliable with math, so each side does what it does best.

The model was chosen by measurement: `cmd/advisor-eval` scores advisors on
34 labeled situations. "Harmful" counts decisions that would make things
worse, after verification.

| advisor | correct | harmful | time per decision |
|---|---|---|---|
| rules (built in, no AI) | 94.2% (100% on numbers, can't read policies) | 1.9% | instant |
| **gemma4:e4b** (default model) | **97.1%** | **1.0%** | ~2 s on a laptop GPU |

```yaml
control:
  mode: suggest          # off | suggest | auto
  advisor: ollama        # or: rules
  policy: "backup-1 is overflow only: keep it low between 09:00 and 18:00."
  ollama:
    model: gemma4:e4b-it-qat
    fallback: rules      # if the model is slow, down or confused
```

Each load balancer can use its own model and effort. Every approval and
rejection is saved as a dataset of *your* judgement, for evaluating models or
fine-tuning one later. Method and full results:
[docs/ai-advisor.md](docs/ai-advisor.md).

## Configuration

Everything is in one YAML file, and [`config.yaml`](config.yaml) explains
every option. The common settings can also come from the environment:

| Variable | Purpose |
|---|---|
| `UNILB_BACKENDS` | backends without a config file: `name=url,name=url` |
| `UNILB_ADMIN_TOKEN` | protects the admin API and dashboard (required when exposed) |
| `UNILB_CONFIG` | path of the config file |
| `TZ` | time zone for policy hours |

## Admin API

On `127.0.0.1:9090` by default. When a token is set, send
`Authorization: Bearer <token>`.

| Request | What it does |
|---|---|
| `GET /` | the dashboard |
| `GET /backends` | health, weight, scale, traffic share and stats of every backend |
| `PUT /backends/{name}/weight` `{"weight": 0}` | change a weight live (0 = drain) |
| `PUT /backends/{name}/lock` `{"locked": true}` | keep the control plane away from a backend |
| `GET /control` | mode, pending suggestions, history, vetoes |
| `PUT /control/mode` `{"mode": "auto"}` | off / suggest / auto |
| `PUT /control/policy` `{"policy": "..."}` | plain-English guidance for the AI |
| `POST /control/suggestions/{id}/approve` | apply a suggestion |
| `POST /control/suggestions/{id}/reject` | discard it (snoozed for 10 minutes) |
| `GET /healthz`, `GET /readyz` | liveness and readiness, for Docker and Kubernetes |

## Security

Secure by default: the admin API listens on this machine only, refuses to
start exposed without a token, and rejects cross-site requests and DNS
rebinding. The proxy cuts off frozen backends and stalling clients, can cap
upload sizes, never blames a backend for a client's broken request, and
replaces spoofed client-IP headers. The image
has no shell and runs unprivileged. Releases are signed and come with build
provenance. Found a vulnerability? Please report it privately: see
[SECURITY.md](SECURITY.md).

## Development

```sh
go test ./...                 # unit + end-to-end tests
golangci-lint run
go run ./cmd/advisor-eval     # benchmark the advisors
```

The end-to-end tests run the real load balancer against real backends:
- backends dying and coming back;
- a POST that must not be retried;
- 32 MB uploads and streaming;
- graceful shutdown under load;
- the AI going offline;
- hundreds of concurrent requests while settings change.

CI runs everything on Linux, Windows and macOS. It also runs the race
detector, a vulnerability scan, a workflow security audit and a container
smoke test. See [CONTRIBUTING.md](CONTRIBUTING.md).

```
cmd/unilb              the load balancer
cmd/testbackend     a fake backend (-delay simulates a slow machine)
cmd/advisor-eval    the advisor benchmark
internal/proxy      request forwarding and safe retries
internal/balancer   backends, stats, algorithms
internal/health     active and passive health checks
internal/control    advisors (rules, Ollama), Verify, guardrails, modes
internal/admin      admin API, auth, dashboard (internal/admin/ui)
internal/app        wiring; end-to-end tests
```

## Roadmap

- [x] Load balancing, health checks, safe retries, live stats
- [x] Control plane with rules, local AI, verification and guardrails
- [x] Dashboard, plain-English policies, advisor benchmark
- [x] Container image, Compose, systemd, Kubernetes, signed releases
- [ ] TLS termination and mTLS to backends
- [ ] Shared state for running several replicas
- [ ] Prometheus metrics
- [ ] Access log in the dashboard
