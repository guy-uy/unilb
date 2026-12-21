# Reference

Commands, settings, how decisions are made, and the admin API. Every option
of the config file is explained in [`config.yaml`](../config.yaml).

## Configuration

Settings come from three places. The first one wins:

1. **Command line:** backends, `-route`, `-allow`, `-https`, `-listen`, `-health`, `-access-log`.
2. **Environment:** `UNILB_BACKENDS`, `UNILB_ADMIN_TOKEN`, `UNILB_CONFIG`, `UNILB_DATA_DIR`, `TZ`.
3. **The config file:** `config.yaml`, or the path in `-config`.

**Changes you make on the dashboard are kept** (weights, locks, the AI's
mode and policy) in `state.json` in the data folder, and come back after a
restart. If you later change the same setting in the config file, the file
wins: UniLB notes what the file said when you made each change.

| Command | What it does |
|---|---|
| `unilb BACKEND...` | balance these backends (`host:port`, a URL, or `name=URL`) |
| `unilb -route HOST=BACKEND` | one address per app; repeat for each app (`HOST/PATH=` and `/PATH=` work too) |
| `unilb -demo` | try it with built-in backends and traffic |
| `unilb -init [BACKEND...]` | write a starter `config.yaml` |
| `unilb -config FILE` | use another config file |
| `unilb -listen :80` | the address visitors connect to (default `:8080`) |
| `unilb -health /healthz` | the page health checks ask for |
| `unilb -allow lan` | only devices on your network may connect (or addresses/networks, comma-separated) |
| `unilb -show-token` | print the dashboard token |
| `unilb -hash-password` | make a password hash for `users:` in the config |
| `unilb -https` | serve HTTPS too, on `:8443` (`-https=:443` to pick), with certificates from UniLB's local CA |
| `unilb -access-log` | log every request |
| `unilb -version` | print the version |

| Environment variable | Purpose |
|---|---|
| `UNILB_ADMIN_TOKEN` | your own dashboard token, 16 characters or more. Without it, UniLB makes one when the dashboard is reachable from other machines |
| `UNILB_BACKENDS` | backends without a config file: `web-1=http://10.0.0.5,web-2=http://10.0.0.6` |
| `UNILB_CONFIG` | path of the config file |
| `UNILB_DATA_DIR` | where UniLB keeps its CA, the dashboard token and your saved dashboard changes (default: `unilb` in your user config folder) |
| `TZ` | time zone for policy hours, e.g. `Europe/London` |

Defaults that protect you, all changeable in `config.yaml`:

| Setting | Default | Why |
|---|---|---|
| `proxy.response_timeout` | 2m | a frozen backend can't hold visitors forever |
| `proxy.client_timeout` | 60s | a stalling client can't hold a connection forever |
| `proxy.max_body_size` | off | set e.g. `100MB` to cap uploads |
| `proxy.max_attempts` | 3 | backends a safe request may try |
| `health_check.interval` | 5s | how often each backend is checked |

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
retries safe ones on another backend, and takes failing backends out of
rotation.

The **control plane** looks at the numbers every few seconds and proposes
changes. Each proposal passes three checks before anything moves:

1. **Verify.** It must agree with the measurements. Raising a slow or failing
   backend is vetoed, and so is lowering a healthy one without a policy reason.
2. **Guardrails.** At most halve or double per step, a cooldown between
   changes, a minimum share. Locked or unhealthy backends are never touched.
3. **Mode.** `off`, `suggest` (waits for your Approve) or `auto`.

The model picks *decrease*, *increase* or *hold* for each backend and says
why; the code does the arithmetic. Small models are good with language and
unreliable with math, so each side does what it does best. Measured on 34
labeled situations:

| advisor | correct | harmful | time per decision |
|---|---|---|---|
| rules (built in, no AI) | 94.2% (100% on numbers, can't read policies) | 1.9% | instant |
| **gemma4:e4b** (default model) | **97.1%** | **1.0%** | ~2 s on a laptop GPU |

## Admin API

The dashboard is built on this API, on `127.0.0.1:9090` by default. With a
token, send `Authorization: Bearer <token>`.

| Request | What it does |
|---|---|
| `GET /backends` | health, weight, scale, share of its route's traffic, and stats of every backend |
| `GET /routes` | which names and paths go to which backends |
| `GET /metrics` | numbers for Prometheus (see above) |
| `POST /reload` | read the config file again (saving it does this too) |
| `PUT /backends/{name}/weight` `{"weight": 0}` | change a weight live (0 = drain) |
| `PUT /backends/{name}/lock` `{"locked": true}` | keep the control plane away from a backend |
| `GET /control` | mode, pending suggestions, history, vetoes |
| `PUT /control/mode` `{"mode": "auto"}` | off / suggest / auto |
| `PUT /control/policy` `{"policy": "..."}` | plain-English guidance for the AI |
| `POST /control/suggestions/{id}/approve` | apply a suggestion |
| `POST /control/suggestions/{id}/reject` | discard it (snoozed for 10 minutes) |
| `GET /healthz`, `GET /readyz` | liveness and readiness, for Docker and Kubernetes |
