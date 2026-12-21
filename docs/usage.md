# Using UniLB

Short recipes, one per thing you may want to do. New to reverse proxies?
Start with [the guide](guide.md). Looking for a setting?
[reference.md](reference.md).

## Run copies of one app behind one address

```sh
unilb -listen :80 app-1=192.168.1.20:3000 app-2=192.168.1.21:3000
```

If a copy stops answering, UniLB stops sending it visitors within seconds and
takes it back when it recovers. Safe requests (GET, HEAD) that fail are
retried on another copy; a POST is never sent twice.

Your app has a health page? `-health /healthz` makes UniLB check that page
instead of `/`. Any 2xx or 3xx answer counts as up.

## One address per app (home lab)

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
[`config.yaml`](../config.yaml).

On the dashboard each backend shows the address it serves, and the AI only
compares backends of the same app with each other.

## Keep an app private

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

## HTTPS at home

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
details, including where the CA is kept: [https.md](https.md).

## Give machines different shares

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

## Open the dashboard from another device

The dashboard listens on this computer only. To open it from your phone or
another PC, change one line in `config.yaml`:

```yaml
admin:
  listen: ":9090"
```

A dashboard others can reach always has a token (a long password). UniLB
makes one the first time and keeps it; this prints it:

```sh
unilb -show-token
```

Prefer your own? Set `UNILB_ADMIN_TOKEN` (16 characters or more) before
starting. As a Linux service, read it with
`sudo cat /var/lib/unilb/admin-token`.

## See every request

```sh
unilb -access-log localhost:3000
```

One line per request: client, method, host, path, status, size, time and the
backend that answered. Query strings are never logged, as they often carry
tokens or emails.

## Let the AI help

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

How the AI was chosen and measured: [ai-advisor.md](ai-advisor.md).

## Graphs with Prometheus and Grafana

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

## Change the config while it runs

Edit `config.yaml` and save: within a few seconds UniLB applies it. Add an
app, change a weight, turn on HTTPS: the ports stay open, requests in
flight finish on the old settings, and backends you didn't touch keep
their health and stats. A config with a mistake is refused, with the
reason in the log, and the running one keeps working. You can also reload
by hand: `kill -HUP <pid>`, `systemctl reload unilb`, or `POST /reload` on
the admin API. Moving UniLB to another port is the one thing that still
needs a restart if the new port is taken.
