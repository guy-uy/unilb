# UniLB

**A tiny reverse proxy and load balancer for your home and private network,
with an AI co-pilot that you supervise.**

One program in front of your apps: each gets its own address, traffic is
shared between copies, failures are routed around, and an optional *local*
AI suggests how to rebalance, in plain English. Nothing changes until you
approve it.

[![CI](https://github.com/guy-uy/unilb/actions/workflows/ci.yml/badge.svg)](https://github.com/guy-uy/unilb/actions/workflows/ci.yml)
![Go](https://img.shields.io/badge/go-1.27-00ADD8?logo=go&logoColor=white)
![Image](https://img.shields.io/badge/image-6%20MB-2496ED?logo=docker&logoColor=white)
[![License: MIT](https://img.shields.io/badge/license-MIT-green)](LICENSE)
![Platforms](https://img.shields.io/badge/runs%20on-Linux%20%7C%20macOS%20%7C%20Windows%20%7C%20Raspberry%20Pi-555)

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/dashboard-dark.png">
  <img alt="Dashboard: live traffic flow from clients through UniLB to three backends, with an AI suggestion waiting for approval" src="docs/dashboard-light.png">
</picture>

## Install

**Linux, macOS, Raspberry Pi**

```sh
curl -fsSL https://github.com/guy-uy/unilb/releases/latest/download/install.sh | sh
```

**Windows** (PowerShell)

```powershell
irm https://github.com/guy-uy/unilb/releases/latest/download/install.ps1 | iex
```

**Docker**: nothing to install, see [below](#keep-it-running).
**By hand**: every [release](https://github.com/guy-uy/unilb/releases) has
the program for each system. With Go:
`go install github.com/guy-uy/unilb/cmd/unilb@latest`.

The installers check the download against the release's checksums. Run them
again to upgrade.

## Try it

```sh
unilb -demo
```

Open **http://127.0.0.1:9090**. You'll see traffic flow to three built-in
backends, one of them slow on purpose. Within about 10 seconds the advisor
suggests turning it down: approve it, and watch the traffic move.

## Use it

**One address per app:**

```sh
unilb -route photos.home.lan=192.168.1.20:2283 -route nas.home.lan=192.168.1.21:5000
```

([How to make those names work](docs/usage.md#one-address-per-app-home-lab)
on your network.)

**Several copies of one app:**

```sh
unilb 192.168.1.20:3000 192.168.1.21:3000
```

Visitors go to port **8080**; the dashboard is on **http://127.0.0.1:9090**.

**Keep it in a file:** put `-init` in front of the same arguments, and UniLB
writes them to a short, commented `config.yaml`. After that, plain `unilb`
starts it, and saving the file applies it: no restart.

## Keep it running

**As a Linux service**, started with the machine. After `--service` comes
what you'd type after `unilb`:

```sh
curl -fsSL https://github.com/guy-uy/unilb/releases/latest/download/install.sh | sudo sh -s -- --service -listen :80 -route photos.home.lan=192.168.1.20:2283
```

**With Docker:**

```sh
docker run -d --name unilb --restart unless-stopped \
  -p 80:8080 -p 127.0.0.1:9090:9090 -v unilb-data:/var/lib/unilb \
  ghcr.io/guy-uy/unilb -route photos.home.lan=192.168.1.20:2283

docker exec unilb unilb -show-token    # the password for the dashboard
```

**In front of your Docker Compose apps:** copy
[`deploy/compose.apps.yaml`](deploy/compose.apps.yaml) and list your services
in it. Kubernetes and the details: [docs/deployment.md](docs/deployment.md).

## What it does

| | |
|---|---|
| **Routing** | by name, wildcard and path, with [health checks and safe retries](docs/usage.md) |
| **[HTTPS](docs/https.md)** | `-https`: certificates from its own local authority, or yours |
| **[Private apps](docs/usage.md#keep-an-app-private)** | `-allow lan` for your network only, or a password |
| **[AI co-pilot](docs/ai-advisor.md)** | runs on your machine through Ollama. It can only turn a backend *down* from the weight you set, and every suggestion is checked against the measurements. No AI wanted? Built-in rules spot slow and failing backends |
| **[Live changes](docs/usage.md#change-the-config-while-it-runs)** | save the config, or change a weight on the dashboard: no connection is dropped |
| **[Metrics](docs/usage.md#graphs-with-prometheus-and-grafana)** | Prometheus format, on the dashboard's port |
| **Small** | one 11 MB program with a single dependency; a 6 MB image without a shell |
| **[Safe by default](SECURITY.md)** | private dashboard, timeouts against frozen servers and stalling clients, unprivileged service and container, signed releases |

Not in this version: automatic discovery of Docker containers, certificates
straight from Let's Encrypt, and running several UniLBs as a cluster.

## Learn more

- [**UniLB, explained from zero**](docs/guide.md): every feature in plain
  words, no background needed
- [Using UniLB](docs/usage.md): recipes, one per task
- [Reference](docs/reference.md): commands, settings, how it decides, the API
- [Deployment](docs/deployment.md): Docker, systemd, Kubernetes, verifying a release
- [Changelog](CHANGELOG.md) · [Contributing](CONTRIBUTING.md) · [Security](SECURITY.md)

## License

[MIT](LICENSE): use it, change it and share it freely, and keep the copyright
notice.
