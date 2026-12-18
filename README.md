# Universal Load Balancer

A lightweight HTTP load balancer written in Go, growing into an **AI-assisted** load balancer: a fast, simple data plane routes every request, and a separate control plane (rules today, an AI model chosen per load balancer next) tunes it. The user can always see and override what it does.

> Status: round robin, weighted round robin and least-connections; active and passive health checks; safe retries; live per-backend stats; a rule-based control plane with off / suggest / auto modes and guardrails; an admin API.

## Architecture

```
            ┌──────────── CONTROL PLANE (every few seconds) ─────────────┐
            │  stats ──▶ Advisor (rules, later AI) ──▶ suggestions        │
            │                                  │                         │
            │           guardrails + mode (off / suggest / auto)         │
            │                                  │        ▲ approve / lock │
            └──────────────────────────────────┼────────┼────────────────┘
                                               ▼        │ admin API (you)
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
- `internal/control`: the control plane: `Advisor` interface, rule-based advisor, controller with modes and guardrails
- `internal/admin`: control panel API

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
| `POST /control/suggestions/{id}/approve` | apply a pending suggestion |

```
curl.exe http://127.0.0.1:9090/control
curl.exe -X POST http://127.0.0.1:9090/control/suggestions/3/approve
```

## Control plane

Every `interval`, the controller gives the advisor an observation (per backend: health, weight, scale, traffic share, requests, failures and latency during the window) and gets back suggestions like "server-2 → 50%, because it's 19x slower than the others".

What happens next depends on the **mode**: `off` (the advisor isn't even asked), `suggest` (shown in `GET /control`, waiting for your approval) or `auto` (applied).

Every suggestion passes **guardrails** first, whoever made it:
- it can only lower a backend from the weight you set (scale ≤ 100%), and never below `min_scale`
- at most halve or double per step
- a backend changed recently is left alone during the `cooldown`
- locked or unhealthy backends are never touched
- if the advisor fails or times out, nothing changes

## Test

```
go test ./...
```

## Roadmap

1. ✅ MVP: round robin, health checks, config file
2. ✅ Passive health checks, safe retries, weighted round robin
3. ✅ Live stats, least-connections, admin API
4. ✅ Control plane with rule-based tuning, off / suggest / auto modes, guardrails
5. AI advisor with per-LB model and effort
6. Security levels (none → API key → TLS → mTLS) and a dashboard
7. Docker image, single-binary releases, multiple LBs
