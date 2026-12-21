# Changelog

All notable changes to UniLB are listed here. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and versions follow
[Semantic Versioning](https://semver.org/).

## [Unreleased]

## [0.1.0] - 2026-12-21

The first release. Everything below is new.

### Load balancing
- Reverse proxy with round robin, smooth weighted round robin and least
  connections.
- Active health checks (2xx and 3xx count as up) and passive ones from live
  traffic, with thresholds against flapping.
- Safe retries: GET, HEAD and OPTIONS without a body move to another backend
  when one can't be reached; a POST is never sent twice.
- Live weights and locks through the admin API, without a restart.

### Routing
- One address per app: routes match a host name (exact or `*.wildcard`)
  and/or a path prefix, each with its own backends, balancer, health page
  and optional prefix stripping. The most specific match wins.
- `-route HOST=BACKEND` on the command line; `unilb -init` writes routes.
- Shares and the AI's comparisons are made within a route; the dashboard
  shows each backend's address and sizes ribbons by real traffic.
- `GET /routes` in the admin API. Paths with `.` or `..` segments are
  redirected or refused, so they can't slip past a route. Path prefixes
  ignore case and also end at `;`, so a route's rules hold on servers
  that read `/ADMIN` or `/admin;x` as `/admin`.

### Access control
- `allow:` keeps an app to your network (`lan`), this machine, or listed
  addresses and networks; `-allow lan` on the command line.
- `users:` puts an app behind a login. Passwords are stored as PBKDF2-SHA256
  hashes (`unilb -hash-password`, input hidden), checked in constant time,
  and never forwarded to the app. Ten wrong guesses in a minute lock that
  address (for IPv6, its /64 network) out for the rest of the minute, and
  password checks share half the CPUs at most.
- Rules at the top apply to every route without its own.

### HTTPS
- `-https` (or `https.listen`) serves every app over HTTPS with HTTP/2 and
  TLS 1.2 or newer. Plain HTTP visitors get a 307 to HTTPS.
- Local CA: UniLB makes its own certificate authority (ECDSA P-256, kept
  in `data_dir` with the key readable by its owner only) and signs a
  month-long certificate per app name on first use, renewing it itself.
  It signs only the routes' names, `https.hosts`, localhost, IP addresses,
  and home names when there is a catch-all.
- `http://<host>:8080/unilb-ca` shows the certificate, its fingerprint and
  install steps for each kind of device.
- Your own certificate: `cert_file`/`key_file`, reloaded when they change.
- `data_dir` / `UNILB_DATA_DIR`; the image and systemd unit use
  `/var/lib/unilb`. A startup warning when passwords would cross plain HTTP.

### Metrics
- `GET /metrics` on the admin port, in the Prometheus text format, behind
  the admin token: per backend requests, failures, in flight, health,
  weight, AI scale, share and a time-to-first-byte histogram; answers per
  route by status class; requests that matched no route; AI mode and
  pending suggestions; build info, uptime and Go memory. No new dependency.

### Saved settings
- Weights, locks, the AI mode and the policy changed through the dashboard
  or API are saved to `state.json` in the data folder (atomically: write,
  sync, rename) and restored at startup. Each value records what the
  config file said when it was changed, so a later edit of that setting
  in the file wins. The AI's scale is not saved; `-demo` saves nothing.

### Live config reload
- Saving `config.yaml` applies it within a few seconds; so do SIGHUP,
  `systemctl reload` and `POST /reload`. A new configuration is built and
  put behind the same ports in one step, so no request is refused or
  dropped: those in progress finish on the old one, open WebSockets keep
  going, and new rules also hold on connections that are already open. Unchanged
  backends keep their health, stats and AI scale. A config with a mistake
  is refused and the running one stays, unchanged. The AI's cooldowns,
  snoozed suggestions and history carry over.

### Control plane
- Advisors: built-in rules, or a local model through Ollama with a fallback
  to the rules.
- Every suggestion is verified against the measurements, then limited by
  guardrails (step size, cooldown, minimum share, locks).
- Modes: off, suggest (a human approves) and auto. Plain-English policies,
  such as hours when a machine should stay low.
- `cmd/advisor-eval`: a benchmark of advisors on 34 labeled situations.

### Dashboard
- The traffic flow as the main view: ribbons as wide as each backend's
  share, live requests as moving dots, failures in red.
- AI suggestions on the flow, with a preview of the new split on hover.
- Light and dark themes, a switch for the animation, token login.

### Easy to launch
- `unilb host:port ...`: backends on the command line, no config needed.
- `unilb -demo`: built-in backends and traffic.
- `unilb -init`: writes a short, commented starter config.
- `-listen`, `-health` and `-access-log` flags; a startup banner.
- Installers for Linux and macOS (`install.sh`) and Windows (`install.ps1`)
  that verify checksums; `install.sh --service` sets up a systemd service
  with its config in one command, upgrades it and removes it.
- A dashboard reachable from other machines gets a random token by itself;
  `unilb -show-token` prints it. `docker run` needs no settings.
- `deploy/compose.apps.yaml`: UniLB in front of your own Compose services.

### Documentation
- `docs/guide.md`: UniLB explained from zero, every feature in plain
  words, with a troubleshooting table and self-check questions.
- `docs/usage.md` (recipes), `docs/reference.md`, `docs/releasing.md`.

### Security
- Admin API on localhost by default, never exposed without a token. Constant-time token checks, CSRF protection, a strict CSP, and
  protection from DNS rebinding.
- The proxy limits how long a backend may take to start answering and how
  long a client may stall. Uploads must keep a minimum speed, and their size
  can be capped.
- Client mistakes (broken or stalled uploads, leaving early) are never
  counted against a backend. A backend dying mid-answer is.
- The client's Host is passed on, and a spoofed X-Real-IP is replaced.
- Backend traffic ignores the machine's HTTP_PROXY setting.

### Packaging
- Static binaries for Linux, macOS and Windows on x86-64, ARM64 and 32-bit
  ARM (Raspberry Pi).
- A distroless container image that runs as non-root.
- Docker Compose (with the local AI), systemd and Kubernetes setups.
- Signed releases with build provenance and SBOMs; actions pinned by commit.

[Unreleased]: https://github.com/guy-uy/unilb/compare/v0.1.0...main
[0.1.0]: https://github.com/guy-uy/unilb/releases/tag/v0.1.0
