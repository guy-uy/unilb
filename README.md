# Universal Load Balancer

[![CI](https://github.com/guy-uy/Universal-LB/actions/workflows/ci.yml/badge.svg)](https://github.com/guy-uy/Universal-LB/actions/workflows/ci.yml)

A lightweight HTTP load balancer written in Go, growing into an **AI-assisted** load balancer: a fast, simple data plane routes every request, and a separate control plane (rules, or a local AI model chosen per load balancer) tunes it. The user can always see and override what it does.

> Status: round robin, weighted round robin and least-connections; active and passive health checks; safe retries; live per-backend stats; a control plane with off / suggest / auto modes, a fact-checking verifier and guardrails, driven by rules or a local AI model (Ollama) that also follows plain-English policies; an admin API and a web dashboard; CI on every push.

![Dashboard: network map, backends, and an AI suggestion driven by a plain-English policy](docs/dashboard.jpg)

## Architecture

```
            ┌──────────── CONTROL PLANE (every few seconds) ─────────────┐
            │  stats + policy ──▶ Advisor (rules or local AI) ──▶ actions │
            │                                  │                         │
            │     Verify (veto what contradicts the numbers)             │
            │           guardrails + mode (off / suggest / auto)         │
            │                                  │        ▲ approve / lock │
            └──────────────────────────────────┼────────┼────────────────┘
                                               ▼        │ dashboard / admin API (you)
                                     backend "scale" (1-100% of your weight)
            ┌──────────── DATA PLANE (every request) ──────────────────┐
Client ──▶  │ proxy ──▶ Balancer (weight × scale) ──▶ backend servers   │
            │   └── failures ──▶ health checker ◀── probes ──┘          │
            └───────────────────────────────────────────────────────────┘
```

- `cmd/lb`: the load balancer program
- `cmd/testbackend`: a fake server for local testing (`-delay` simulates a slow machine)
- `internal/config`: loads and validates `config.yaml`
- `internal/balancer`: `Backend`, live `Stats`, the `Balancer` interface and the algorithms
- `internal/health`: active and passive health checks with up/down thresholds
- `internal/proxy`: forwards requests with `httputil.ReverseProxy`, retries safe requests
- `internal/control`: the control plane: `Advisor` interface, rule-based and Ollama advisors, fallback, controller with modes and guardrails
- `internal/admin`: control panel API and the embedded web dashboard (`internal/admin/ui`)
- `cmd/advisor-eval`: benchmarks advisors (rules and AI models) on labeled scenarios

## Run it locally

Start three fake backends (each in its own terminal). Make one slow:

```
go run ./cmd/testbackend -port 9001 -name server-1 -delay 50ms
go run ./cmd/testbackend -port 9002 -name server-2 -delay 1s
go run ./cmd/testbackend -port 9003 -name server-3 -delay 50ms
```

Start the load balancer:

```
go run ./cmd/lb -config config.yaml
```

Open the dashboard at **http://127.0.0.1:9090/**.

Send requests and watch the `X-Served-By` header:

```
curl.exe -i http://localhost:8080/
```

## Admin API

Listens on `127.0.0.1:9090` by default (this machine only).

| Request | What it does |
|---|---|
| `GET /backends` | every backend: health, weight, scale, traffic share, stats |
| `PUT /backends/{name}/weight` `{"weight": 0}` | change a weight live (0 = drain) |
| `PUT /backends/{name}/lock` `{"locked": true}` | control plane hands off; scale back to 100% |
| `GET /control` | mode, pending suggestions, history of changes |
| `PUT /control/mode` `{"mode": "auto"}` | switch between off / suggest / auto |
| `PUT /control/policy` `{"policy": "..."}` | plain-English guidance for the AI advisor |
| `POST /control/suggestions/{id}/approve` | apply a pending suggestion |
| `POST /control/suggestions/{id}/reject` | discard a pending suggestion (recorded as feedback) |
| `GET /` | the web dashboard |

Changes from other websites are refused (Go's `CrossOriginProtection`, against CSRF), and the dashboard is served with a strict Content-Security-Policy.

```
curl.exe http://127.0.0.1:9090/control
curl.exe -X POST http://127.0.0.1:9090/control/suggestions/3/approve
```

## Control plane

Every `interval`, the controller gives the advisor an observation (per backend: health, weight, scale, traffic share, requests, error rate, latency compared with the others and its trend, platform and notes, plus the local time and your policy) and gets back suggestions like "server-2 → 50%, because it's 19x slower than the others".

Every suggestion is then **verified against the facts**: `Verify` vetoes raising a failing or slow backend, lowering a healthy one without a policy reason, and judging a backend with too little data. Vetoes are shown in the dashboard and in `GET /control`.

What happens next depends on the **mode**: `off` (the advisor isn't even asked), `suggest` (shown in `GET /control`, waiting for your approval) or `auto` (applied).

Every suggestion passes **guardrails** first, whoever made it:
- it can only lower a backend from the weight you set (scale ≤ 100%), and never below `min_scale`
- at most halve or double per step
- a backend changed recently is left alone during the `cooldown`
- locked or unhealthy backends are never touched
- changes smaller than 10 points are ignored (dead zone), except to reach a limit
- if the advisor fails or times out, nothing changes

## AI advisor (local, via Ollama)

The advisor can be a local model running in [Ollama](https://ollama.com): free, and nothing leaves the machine.

```
ollama pull gemma4:e4b-it-qat
```

```yaml
control:
  advisor: ollama
  policy: "Home machines are overflow only: between 23:00 and 07:00 keep them at low traffic."
  ollama:
    model: gemma4:e4b-it-qat  # best in our benchmark; lighter: qwen3:4b-instruct-2507-q4_K_M
    effort: low               # low: answer directly | medium: think first | high: think + recent history
    timeout: 7s               # must be shorter than control.interval
    fallback: rules           # used when the model fails, is too slow, or answers nonsense
```

The model picks **decrease / increase / hold** for each backend and explains why; the code turns that into a scale step, `Verify` vetoes anything that contradicts the numbers, and the guardrails and mode apply as for the rules. What the model adds over the rules is the **policy**: plain-English instructions about platforms, named machines and time windows.

The model was chosen by measurement, not guesswork: `cmd/advisor-eval` scores advisors on 31 labeled scenarios (numeric and policy), raw and after verification. Full method and results: [docs/ai-advisor.md](docs/ai-advisor.md).

| advisor | accuracy | policies | harmful, after verification | time per decision |
|---|---|---|---|---|
| rules | 94.7% (100% on numbers) | 83.3% | 2.1% | instant |
| **gemma4:e4b-it-qat** (default) | **96.8%** | **93.3%** | **0.0%** | ~1.9 s |
| qwen3:4b-instruct (lighter) | 93.3% | 90.0% | 2.5% | ~1.5 s |
| llama3.2 3B (not recommended) | 73.4% | 80.0% | 3.2% | ~1.2 s |

Each load balancer has its own config, so each can use a different model and effort. `medium` and `high` need a model that supports thinking; they are much slower and are only worth it with a long `interval`. Keep `mode: suggest` until you trust the model: every approval or rejection you make is saved to `control.feedback_file`, a dataset of your own judgement for evaluating (or later fine-tuning) the model.

## Test

```
go test ./...
go run ./cmd/advisor-eval -advisors rules
```

CI (GitHub Actions) runs on every push and pull request: `golangci-lint` (including gofmt), tests on Linux (with the race detector), Windows and macOS, `govulncheck`, and cross-compiled builds for Linux, Windows and macOS. The release and deployment plan is in [docs/cd-plan.md](docs/cd-plan.md).

## Roadmap

1. ✅ MVP: round robin, health checks, config file
2. ✅ Passive health checks, safe retries, weighted round robin
3. ✅ Live stats, least-connections, admin API
4. ✅ Control plane with rule-based tuning, off / suggest / auto modes, guardrails
5. ✅ Local AI advisor (Ollama) with per-LB model and effort, rules fallback
6. ✅ Web dashboard, verified AI actions, plain-English policies, evaluation harness, CI
7. Security levels (none → API key → TLS → mTLS)
8. CD: signed releases, Docker image, deployment ([plan](docs/cd-plan.md)); multiple LBs
