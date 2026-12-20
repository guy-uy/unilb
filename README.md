# UniLB

**A tiny reverse proxy and load balancer with an AI co-pilot that you supervise.**

Put your machines behind it: a home server, a Raspberry Pi, a cloud VM, a
friend's laptop. It spreads the traffic, routes around failures, and an
optional *local* AI suggests how to rebalance, explained in plain English.
Nothing changes unless you approve it, or until you let it act on its own.

New to reverse proxies? [**UniLB, explained from zero**](docs/guide.md)
walks through every feature in plain words.

[![CI](https://github.com/guy-uy/unilb/actions/workflows/ci.yml/badge.svg)](https://github.com/guy-uy/unilb/actions/workflows/ci.yml)
![Go](https://img.shields.io/badge/go-1.27-00ADD8?logo=go&logoColor=white)
![Image](https://img.shields.io/badge/image-%3C20%20MB-2496ED?logo=docker&logoColor=white)
![Platforms](https://img.shields.io/badge/runs%20on-Linux%20%7C%20macOS%20%7C%20Windows%20%7C%20Raspberry%20Pi-555)

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/dashboard-dark.png">
  <img alt="Dashboard: live traffic flow from clients through UniLB to three backends, with an AI suggestion waiting for approval" src="docs/dashboard-light.png">
</picture>

## Why UniLB

- **Lightweight.** One 9 MB binary with a single dependency. A container image
  under 20 MB. Runs on anything, a Raspberry Pi included.
- **Starts in one command.** `unilb localhost:3000 localhost:3001` and you're
  balancing. `-route photos.home.lan=...` gives each app its own address. A
  config file is optional, and `unilb -init` writes one for you.
- **You stay in control.** The AI can only *turn down* a backend from the
  weight you set, never above it. Every suggestion is fact-checked against the
  measured numbers, and you can lock a backend or switch the AI off in one click.
- **It speaks your language.** Tell it *"backup-1 is overflow only: keep it low
  between 09:00 and 18:00"* and it applies the policy at the right hours.
- **Private and free.** The AI runs on your machine through
  [Ollama](https://ollama.com): no API keys, no data leaves your network. No
  GPU? The built-in rules advisor needs nothing.
- **Safe by default.** Health checks, safe retries, timeouts against frozen
  backends and stalling clients, a token-protected admin API, signed releases.

## Install

Pick one. Every option gives you the same single `unilb` program.

| How | Command |
|---|---|
| **Download** (Linux, macOS, Windows; x86, ARM, Raspberry Pi) | Get the archive for your system from [Releases](https://github.com/guy-uy/unilb/releases), unpack it, run `unilb` |
| **Docker** | `docker pull ghcr.io/guy-uy/unilb` |
| **Go 1.27+** | `go install github.com/guy-uy/unilb/cmd/unilb@latest` |
| **From source** | `git clone https://github.com/guy-uy/unilb && cd unilb && go build ./cmd/unilb` |

Check it works: `unilb -version`.

## Quick start

**1. See it in 10 seconds.** The demo starts UniLB, three built-in backends
(one of them slow on purpose) and some traffic:

```sh
unilb -demo
```

Open **http://127.0.0.1:9090**. Within about 10 seconds the advisor suggests
turning down the slow backend. Hover the suggestion to preview the new split,
then approve it.

**2. Put it in front of your own apps.** List them; that's the whole setup:

```sh
unilb localhost:3000 localhost:3001                # names come from host:port
unilb web=192.168.1.20:80 api=https://10.0.0.6:8443  # or name them
```

Visitors now connect to **http://localhost:8080** and UniLB shares them out.
The dashboard is on **http://127.0.0.1:9090**, visible from this computer only.

**3. Keep your settings in a file.** When you want more control:

```sh
unilb -init localhost:3000 localhost:3001   # writes a short, commented config.yaml
unilb                                       # starts from config.yaml in this folder
```

Edit `config.yaml` and save: UniLB applies it within seconds, no restart.
The full reference of every option, each explained, is
[`config.yaml`](config.yaml) in this repository.

## Using UniLB

### Run copies of one app behind one address

```sh
unilb -listen :80 app-1=192.168.1.20:3000 app-2=192.168.1.21:3000
```

If a copy stops answering, UniLB stops sending it visitors within seconds and
takes it back when it recovers. Safe requests (GET, HEAD) that fail are
retried on another copy; a POST is never sent twice.

Your app has a health page? `-health /healthz` makes UniLB check that page
instead of `/`. Any 2xx or 3xx answer counts as up.

### One address per app (home lab)

Run Immich, a NAS and a wiki on different machines, and reach each by name:

```sh
unilb -listen :80 \
  -route photos.home.lan=192.168.1.20:2283 \
  -route nas.home.lan=192.168.1.21:5000 \
  -route wiki.home.lan=192.168.1.22:3000
```

Then make those names point to the machine running UniLB. Pick one:

- **Your router or Pi-hole/AdGuard:** add a local DNS record for each name,
  or one wildcard `*.home.lan`. Every device on your network then knows them.
- **The hosts file** of one computer (`/etc/hosts`, or
  `C:\Windows\System32\drivers\etc\hosts` on Windows): a line like
  `192.168.1.10  photos.home.lan nas.home.lan wiki.home.lan`.
- **To try it on one computer, nothing to set up:** names ending in
  `.localhost` already point to your own machine. Run
  `unilb -route photos.localhost=192.168.1.20:2283` and open
  http://photos.localhost:8080.

A route can also match a path (`-route /api=10.0.0.5:8080`), a name and a
path (`-route example.lan/api=...`), every name under a domain
(`*.home.lan` in the config), and have several backends to balance
(`-route photos.home.lan=192.168.1.20:2283,192.168.1.21:2283`). Requests
that match no route go to the backends listed without `-route`, or get a 404
if there are none. In `config.yaml`, routes can also strip their path prefix
and use their own health page and algorithm: see the `routes:` section of
[`config.yaml`](config.yaml).

On the dashboard each backend shows the address it serves, and the AI only
compares backends of the same app with each other.

### Keep an app private

**Only devices on your network:** `-allow lan` (or `allow: [lan]` in the
config). Phones and laptops at home get in; a request from the internet, say
through a forwarded router port, gets "403 forbidden". `lan` means the
private address ranges (192.168.x.x, 10.x.x.x, 172.16-31.x.x, their IPv6
equivalents) and this machine. You can also list addresses and networks:
`allow: [lan, 100.64.0.0/10]` adds devices on your Tailscale network.

**A password:** make a hash of it (typing is hidden):

```sh
unilb -hash-password
```

and put it in `config.yaml`, at the top (every app) or in one route:

```yaml
routes:
  - host: nas.home.lan
    allow: [lan]                 # optional: also only from home
    users:
      guy: pbkdf2-sha256$600000$...   # paste the hash here
    backends:
      - url: http://192.168.1.21:5000
```

The browser then shows a login box. The password stays with UniLB: the app
behind it never sees it. After 10 wrong guesses in a minute, that address
waits a minute. Rules at the top apply to every route without its own;
`allow: [any]` and `users: {}` make one route public again.

Browsers send the password with every request, so on plain HTTP anyone on
your network could read it: use it with HTTPS (next section).
If UniLB runs in Docker Desktop, every visitor looks like the same internal
address, so `lan` can't tell them apart: use a password there.

### HTTPS at home

```sh
unilb -https -route photos.home.lan=192.168.1.20:2283
```

UniLB becomes a small certificate authority for your home: it signs a
certificate for each app name, and sends `http://` visitors to `https://`
(port 8443; `-https=:443` for addresses without a port). Then, once per
device, open `http://<UniLB machine>:8080/unilb-ca` and follow the steps
for that device to trust it. The banner prints the address and a
fingerprint to compare. After that: padlock, HTTP/2, no warnings.

Have a real certificate, e.g. from Let's Encrypt? Use `cert_file:` and
`key_file:` instead; renewed files are picked up without a restart. All
details, including where the CA is kept: [docs/https.md](docs/https.md).

### Give machines different shares

In `config.yaml`, `weight` is each backend's share. With weights 3 and 1, the
first gets 3 visitors out of 4. Weight 0 *drains* a backend: no new visitors,
so you can update it safely.

```yaml
algorithm: weighted_round_robin   # or least_connections: whoever is least busy
backends:
  - { name: big-server, url: http://192.168.1.20:3000, weight: 3 }
  - { name: old-laptop, url: http://192.168.1.30:3000, weight: 1 }
```

Weights can also be changed live on the dashboard, without a restart.

### Open the dashboard from another device

The dashboard listens on this computer only. To open it from your phone or
another PC, protect it with a token first, then listen on every interface:

```sh
export UNILB_ADMIN_TOKEN="$(openssl rand -hex 24)"   # PowerShell: $env:UNILB_ADMIN_TOKEN = "..."
unilb -config config.yaml                            # with admin: { listen: ":9090" }
```

UniLB refuses to start with an exposed dashboard and no token.

### See every request

```sh
unilb -access-log localhost:3000
```

One line per request: client, method, host, path, status, size, time and the
backend that answered. Query strings are never logged, as they often carry
tokens or emails.

### Let the AI help

The **rules** advisor is built in: it spots slow or failing backends and
suggests turning them down. For plain-English policies, install
[Ollama](https://ollama.com), then:

```sh
ollama pull gemma4:e4b-it-qat
```

```yaml
control:
  mode: suggest        # off | suggest (you approve) | auto
  advisor: ollama
  policy: "old-laptop is overflow only: keep it low between 09:00 and 18:00."
```

How the AI was chosen and measured: [docs/ai-advisor.md](docs/ai-advisor.md).

### Graphs with Prometheus and Grafana

The admin port serves `GET /metrics` in the Prometheus format: requests,
failures, in-flight requests and a latency histogram per backend, answers
by route and status class, health, weights, the AI's scale and mode. In
`prometheus.yml`:

```yaml
scrape_configs:
  - job_name: unilb
    static_configs:
      - targets: ["192.168.1.10:9090"]
    authorization:
      credentials_file: /etc/prometheus/unilb-token   # the admin token, if set
```

Prometheus on another machine needs the admin port reachable there:
`admin.listen: ":9090"` plus a token, as for the dashboard.

### Change the config while it runs

Edit `config.yaml` and save: within a few seconds UniLB applies it. Add an
app, change a weight, turn on HTTPS: the ports stay open, requests in
flight finish on the old settings, and backends you didn't touch keep
their health and stats. A config with a mistake is refused, with the
reason in the log, and the running one keeps working. You can also reload
by hand: `kill -HUP <pid>`, `systemctl reload unilb`, or `POST /reload` on
the admin API. Moving UniLB to another port is the one thing that still
needs a restart if the new port is taken.

### Keep it running

| Setup | Guide |
|---|---|
| Docker | `docker run -d --restart unless-stopped -p 8080:8080 -p 127.0.0.1:9090:9090 -e UNILB_ADMIN_TOKEN=... ghcr.io/guy-uy/unilb 192.168.1.20:3000` |
| Docker Compose (with the local AI) | [docs/deployment.md#2-docker-compose](docs/deployment.md#2-docker-compose) |
| Linux service (systemd) | [docs/deployment.md#3-linux-service-systemd](docs/deployment.md#3-linux-service-systemd) |
| Kubernetes | [docs/deployment.md#4-kubernetes](docs/deployment.md#4-kubernetes) |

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
| `unilb -hash-password` | make a password hash for `users:` in the config |
| `unilb -https` | serve HTTPS too, on `:8443` (`-https=:443` to pick), with certificates from UniLB's local CA |
| `unilb -access-log` | log every request |
| `unilb -version` | print the version |

| Environment variable | Purpose |
|---|---|
| `UNILB_ADMIN_TOKEN` | protects the dashboard and admin API (required when they're reachable from other machines) |
| `UNILB_BACKENDS` | backends without a config file: `web-1=http://10.0.0.5,web-2=http://10.0.0.6` |
| `UNILB_CONFIG` | path of the config file |
| `UNILB_DATA_DIR` | where UniLB keeps its CA and your saved dashboard changes (default: `unilb` in your user config folder) |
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

## Security

- **The dashboard** listens on this machine only, refuses to start exposed
  without a token, and rejects cross-site requests and DNS rebinding.
- **Your apps** can be limited to your home network, put behind a password
  (stored only as a slow hash, wrong guesses slowed down), and served over
  HTTPS with TLS 1.2 or newer, with certificates from your own local CA.
- **The proxy** cuts off frozen backends and stalling clients, can cap upload
  sizes, never blames a backend for a client's broken request, and replaces
  spoofed client-IP headers.
- **Releases** are signed, with build provenance and an SBOM. The image has no
  shell and runs unprivileged.

Found a vulnerability? Please report it privately: see [SECURITY.md](SECURITY.md).

## Development

```sh
go test ./...                 # unit and end-to-end tests
golangci-lint run             # lint and formatting
go run ./cmd/unilb -demo      # try your changes
go run ./cmd/advisor-eval     # benchmark the advisors
```

The end-to-end tests run the real load balancer against real backends:
backends dying and coming back, a POST that must not be retried, big uploads
and streams, graceful shutdown under load, the AI going offline, hundreds of
concurrent requests while settings change, and replays of attacks (broken
uploads, stalling clients, DNS rebinding). CI runs them on Linux, Windows and
macOS with the race detector, plus a vulnerability scan, a workflow security
audit and a container smoke test.

```
cmd/unilb           the program
cmd/testbackend     a fake backend (-delay simulates a slow machine)
cmd/advisor-eval    the advisor benchmark
internal/proxy      routing, forwarding, retries, timeouts and limits
internal/balancer   backends, stats, algorithms
internal/health     active and passive health checks
internal/access     allowlists, password hashes, the login limiter
internal/certs      the local CA, certificates, the /unilb-ca page
internal/control    advisors (rules, Ollama), verification, guardrails, modes
internal/admin      admin API, auth and the dashboard (internal/admin/ui)
internal/metrics    the Prometheus /metrics page
internal/state      saving and restoring dashboard changes
internal/config     config file, defaults, validation, -init
internal/demo       the built-in demo backends and traffic
internal/app        wiring, live reload; end-to-end tests
```

See [CONTRIBUTING.md](CONTRIBUTING.md) to propose a change, and
[CHANGELOG.md](CHANGELOG.md) for what changed.

## Roadmap

- [x] Load balancing, health checks, safe retries, live stats
- [x] Control plane with rules, local AI, verification and guardrails
- [x] Dashboard, plain-English policies, advisor benchmark
- [x] Container image, Compose, systemd, Kubernetes, signed releases
- [x] Hardening: timeouts, upload limits, DNS-rebinding protection, access log
- [x] Routing by domain and path: one address per app
- [x] Access control: LAN-only apps, password protection
- [x] HTTPS with a local certificate authority
- [x] Saved settings, live config reload, Prometheus metrics
- [ ] Docker auto-discovery
