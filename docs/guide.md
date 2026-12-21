# UniLB, explained from zero

This guide explains everything UniLB does, assuming you know nothing about
proxies or networking. It takes about 20 minutes. Each feature has the same
four parts: what it is in one sentence, a picture to remember it by, how to
try it, and how it works inside.

If you only want to get going, the [README](../README.md) is shorter.

---

## 1. The problem

You run a few apps at home: a photo library on one machine, a NAS on
another, a wiki on a Raspberry Pi. Today you reach them like this:

```
http://192.168.1.20:2283     photos
http://192.168.1.21:5000     NAS
http://192.168.1.22:3000     wiki
```

That's three numbers to remember. Every app has its own login screen, or none.
None has the padlock. If the photo machine crashes, you only find out when
the page doesn't load.

UniLB sits in front of all of them, so you can use addresses like these:

```
https://photos.home.lan      https://nas.home.lan      https://wiki.home.lan
```

Each name leads to the right machine. UniLB keeps outsiders out, notices
when something breaks, and can share the work between several copies of
an app.

## 2. Words you'll meet

| Word | Meaning |
|---|---|
| **Client** | Whoever makes a request: your browser, your phone, an app. |
| **Request** | One "please give me this page" message. A web page is often dozens of them. |
| **Backend** | A machine (or program) that really runs an app. UniLB passes requests to backends. |
| **Port** | A numbered door on a machine. `:8080` means door 8080. One machine has thousands. |
| **Proxy** | A middleman that passes messages along. |
| **Reverse proxy** | A middleman on the *server's* side: clients talk to it, thinking it's the app. |
| **Load balancer** | A reverse proxy that spreads requests over several backends. UniLB is both. |
| **Route** | A rule like "requests for `photos.home.lan` go to these backends". |
| **Health check** | UniLB asking a backend "are you OK?" every few seconds. |
| **Config file** | `config.yaml`: a text file with all your settings. Optional. |

## 3. The big picture: a front desk

Think of UniLB as **the front desk of an office building**.

```
                         ┌───────────────────────────────┐
 visitors  ──▶  door  ──▶│  FRONT DESK (UniLB)           │──▶ Photos Inc.  (2 employees)
 (requests)    (port)    │  • checks who you are         │──▶ NAS Ltd.     (1 employee)
                         │  • sends you to the right     │──▶ Wiki Co.     (1 employee)
                         │    company and a free employee│
                         └──────────────▲────────────────┘
                                        │ notes and suggestions
                         ┌──────────────┴────────────────┐
                         │  OFFICE MANAGER upstairs (AI) │
                         │  reads the reports every 10 s │
                         └───────────────────────────────┘
```

- The **building's address** is UniLB's address (port 8080, or 80).
- Each **company** in the building is one of your apps, matched by a **route**.
- A company's **employees** are its backends: copies of the same app.
- The **receptionist** handles every visitor, fast. This is the **data plane**.
- The **office manager** never meets visitors. They read reports and suggest
  changes like "Bob is slow today, send him fewer visitors". This is the
  **control plane**, where the AI lives.
- **You** are the building owner. The manager suggests; you decide (unless you
  tell the manager to act alone).

Keep this picture in mind: every feature below is one of the front desk's jobs.

## 4. The life of one request

Here is what happens, step by step, when your phone opens
`https://photos.home.lan/album/42`. Each step is one place in the code
(`internal/proxy/proxy.go` runs most of them, in this order):

1. **The door.** The phone connects to UniLB's port. With HTTPS, they first
   agree on encryption (section 5.6).
2. **Odd paths are refused.** A path like `/album/../../secret` is a classic
   trick to climb out of a folder, so UniLB refuses it before anything else.
3. **Which company?** UniLB reads the name the phone asked for
   (`photos.home.lan`) and the path (`/album/42`), and finds the best
   matching route. No match: "404, no app is set up at this address".
4. **The guard.** The route's rules are checked: is this device allowed
   (for example, only home devices)? Does the route need a password? If
   not allowed: 403 (forbidden) or 401 (please log in).
5. **Which employee?** The route's balancer picks one healthy backend,
   according to the weights.
6. **Pass it on.** UniLB sends the request to that backend and streams the
   answer back to the phone, adding headers like "this came from client
   192.168.1.50" so the app knows who's really asking.
7. **If the backend fails**, and the request is safe to repeat (step 5.3),
   UniLB quietly tries another backend. The phone never knows.
8. **Notes.** UniLB records how long it took and whether it worked. The
   office manager reads these notes later.

Steps 1-8 take a few hundredths of a second. The AI is never part of them:
it can't slow down a visitor.

## 5. Every feature, one by one

### 5.1 Spreading the traffic (load balancing)

**In one sentence:** when an app has several backends, UniLB shares the
requests between them.

**Picture:** the receptionist doesn't send every visitor to the same
employee.

**Try it:**

```sh
unilb localhost:3000 localhost:3001
```

**How it works:** you choose an **algorithm**, the rule for picking:

| Algorithm | Rule | Good for |
|---|---|---|
| `round_robin` (default) | Take turns: A, B, A, B... | identical machines |
| `weighted_round_robin` | Take turns by **weight**: with weights 3 and 1, A gets 3 of every 4, mixed in (A A B A), not in a row | a big machine and a small one |
| `least_connections` | Pick whoever is busy with the fewest requests right now | requests that take very different times |

**Weight 0** means "no new visitors": that's **draining**, how you update
a machine safely. Its current visitors finish; new ones go elsewhere.

The code is in `internal/balancer`. Each backend there is a small object with
its name, address, weight, health and counters.

### 5.2 Noticing broken machines (health checks)

**In one sentence:** UniLB checks every backend every 5 seconds and stops
sending visitors to one that's down.

**Picture:** the receptionist calls each employee's desk regularly. No answer
three times in a row: that employee is marked "out sick".

**How it works:** two kinds of checks, in `internal/health`.

- **Active checks:** every 5 s, UniLB asks each backend for a page (`/` by
  default, or `-health /healthz`). Any 2xx or 3xx answer within 2 s counts
  as "up". **3 failures in a row → DOWN**. **2 successes in a row → UP**
  again. Requiring several in a row stops one hiccup from flipping it back
  and forth.
- **Passive checks:** when a *real* request fails (the backend refused the
  connection or crashed mid-answer), that counts as a failure too. A dead
  machine is noticed after a few real requests, without waiting for the
  next check.

A client's mistake (like a broken upload) is never blamed on the backend.

### 5.3 Second tries (safe retries)

**In one sentence:** if a backend fails, UniLB retries the request on another
one, but only when repeating it can't hurt.

**Picture:** if the employee you were sent to faints, the receptionist sends
you to a colleague, but only for questions, never for "please pay this bill"
(the first employee may already have paid it).

**How it works:** only GET, HEAD and OPTIONS without a body are retried:
these only *read*. A POST (submit a form, upload, pay) is never sent twice.
One request tries at most 3 backends (`proxy.max_attempts`).

### 5.4 One address per app (routing)

**In one sentence:** UniLB looks at the name and path a visitor asks for, and
sends them to the matching app.

**Picture:** the building directory: "Photos Inc., 3rd floor".

**Try it:**

```sh
unilb -route photos.localhost=192.168.1.20:2283 -route wiki.localhost=192.168.1.22:3000
```

Open `http://photos.localhost:8080`. Names ending in `.localhost` always
point to your own computer, so this works with no setup. For real names
like `photos.home.lan`, add them to your router's DNS or a hosts file
([how](usage.md#one-address-per-app-home-lab)).

**How it works** (`internal/proxy/route.go`): a route matches a **host** (the
name), a **path** (`/api`), or both. When several routes match, the most
specific one wins:

1. an exact name (`photos.home.lan`) beats a wildcard (`*.home.lan`), and
   a wildcard beats "any name";
2. then, the longer path wins: `/api/v2` beats `/api`.

Paths match on whole segments: `/api` matches `/api/users` but not `/apiary`.
With `strip_prefix: true`, `/api/users` reaches the backend as `/users`.

Requests that match no route go to the "catch-all" backends (the ones
listed without `-route`), or get a 404 if there are none. Each route has
its own balancer and its own health page.

### 5.5 Keeping apps private (access control)

**In one sentence:** you choose who may reach each app: only home devices,
only people with a password, or both.

**Picture:** a guard at the desk. They check where you're coming from, and
your badge.

**The allowlist (where you come from):**

```yaml
allow: [lan]               # only devices on your network
allow: [lan, 100.64.0.0/10] # ...plus your Tailscale devices
```

`lan` means the private address ranges (192.168.x.x, 10.x.x.x,
172.16-31.x.x and their IPv6 versions) plus this machine. A visitor from
the internet (say, through a forwarded router port) gets "403 forbidden".
UniLB uses the real network address of the connection, never a header the
visitor wrote, so it can't be faked.

**Passwords (who you are):**

```sh
unilb -hash-password        # type a password; it prints a hash
```

```yaml
users:
  guy: pbkdf2-sha256$600000$...   # the hash, never the password
```

The browser shows a login box.

**How passwords are kept safe** (`internal/access`):

- **A hash, not the password.** A hash is a one-way scramble: easy to
  compute from the password, impossible to turn back. UniLB scrambles
  600,000 times in a row (PBKDF2). Checking one login costs a fraction of a
  second, but trying millions of guesses on a stolen config takes years.
- **Wrong guesses are slowed down.** After 10 wrong guesses in a minute
  from one address, that address must wait a minute (429, "too many
  requests").
- **A correct login is remembered for 10 minutes**, so the slow check runs
  once, not for every image on a page.
- **The app never sees the password.** UniLB removes it before passing the
  request on.

Rules at the top of the config apply to every route; a route can have its
own, or `allow: [any]` and `users: {}` to be public.

### 5.6 HTTPS and the padlock (local certificate authority)

**In one sentence:** UniLB encrypts traffic between your devices and itself,
with certificates it makes, so you get the padlock at home.

**Picture:** sealed envelopes instead of postcards. Anyone on the way can
read a postcard (that's plain HTTP: your Wi-Fi neighbor could read your
password). An envelope can only be opened by its addressee.

But how does your phone know the envelope really came from `photos.home.lan`
and not an impostor? Each site shows a **certificate**: an ID card, signed
by a **certificate authority (CA)** your phone trusts. Public CAs (like
Let's Encrypt) only sign names that exist on the internet, and
`photos.home.lan` doesn't. So UniLB **becomes your home's own CA**.

**Try it:**

```sh
unilb -https -route photos.localhost=192.168.1.20:2283
```

Then, **once per device**, open `http://<UniLB machine>:8080/unilb-ca`.
That page has the CA's certificate and steps for each kind of device
(iPhone, Android, Windows, Mac, Linux, Firefox) to trust it. After that,
`https://photos.localhost:8443` shows the padlock.

**How it works** (`internal/certs`):

- **The CA:** made on first start, kept in the data folder (section 6):
  `unilb-ca.crt` (public, what devices trust) and `unilb-ca.key` (secret,
  readable only by you). It's valid for 10 years and can only sign
  website certificates, not other CAs.
- **Site certificates** are made on the spot when a device first connects,
  valid for 30 days, renewed automatically. UniLB only signs names it
  actually serves (your routes, `localhost`...), so a trick request can't
  make it sign `google.com`.
- **Compare the fingerprint.** The startup banner prints the CA's
  fingerprint (its unique code). If the page you downloaded the
  certificate from shows the same one, nobody swapped it on the way.
- **HTTP visitors are sent to HTTPS** (a "307 redirect"), except the trust
  page, which must stay reachable before a device trusts the CA.
- **HTTP/2** comes for free with HTTPS: many requests share one connection,
  so pages load faster.

Already have a real certificate? `cert_file:` and `key_file:` use it
instead (renewals are picked up within 30 s). More in [https.md](https.md).

### 5.7 The dashboard and the admin API

**In one sentence:** a web page (and the API behind it) to watch and steer
UniLB live.

**Picture:** the building owner's office, with a live view of the lobby.

Open **http://127.0.0.1:9090**. You see:

- **The traffic flow:** clients, UniLB, and each backend, with its share of
  the traffic, speed, errors and health.
- **Per backend:** change its weight, **lock** it (the AI won't touch it),
  see which route it serves.
- **The AI panel:** its mode, your policy text, its suggestions (hover one
  to preview the new split, then approve or reject), and its activity:
  what it changed, and what the safety checks vetoed.

**How it's protected** (`internal/admin`):

- It listens on **this computer only** (127.0.0.1) by default. To open it
  from another device, listen on `:9090`: it then asks for a **token** (a
  long random password). UniLB makes one by itself, and
  `unilb -show-token` prints it, so the dashboard is never open by accident.
- It rejects requests from other websites and **DNS rebinding**: a trick
  where a malicious web page makes your browser talk to `127.0.0.1` under
  another name. The dashboard checks the name it's addressed by.

Everything the dashboard does goes through the **admin API**: `GET /backends`,
`PUT /backends/{name}/weight`, and so on (the list is in [reference.md](reference.md#admin-api)). Scripts
can use it too.

### 5.8 The AI co-pilot (control plane)

**In one sentence:** every 10 seconds, an advisor looks at the numbers and
suggests turning down slow or failing backends, or follows your
plain-English policy.

**Picture:** the office manager. They read the reports, write suggestions on
sticky notes, and the owner (you) approves them, unless you said "just do
it".

**Try it:** `unilb -demo`. One of the three demo backends (`old-laptop`) is
slow on purpose. Within about 10 seconds a suggestion appears to turn it
down.

**The pieces** (`internal/control`):

- **Scale.** The AI never changes your weight. It sets a **scale** from
  1% to 100% on top of it: the real share is weight × scale. So the AI
  can only turn a backend *down* from what you set, never above.
- **Two advisors.** The **rules** advisor is built in: plain math ("3× slower
  than the others → turn down"). The **Ollama** advisor is a small AI model
  running on your own computer, which also understands policies like
  *"old-laptop is overflow only: keep it low between 09:00 and 18:00"*.
  Nothing leaves your network.
- **The AI chooses, the code calculates.** The model only answers
  "decrease", "increase" or "hold", with a reason. The code does the
  numbers. Small models are good with words and bad at math, so each side
  does what it's good at.

**Three safety checks** stand between a suggestion and your traffic:

1. **Verify:** the suggestion must agree with the measurements. "Raise the
   slow one" is vetoed. "Lower a healthy one" is vetoed, unless your
   policy asks for it.
2. **Guardrails:** at most halve or double per step, wait 30 s before
   changing the same backend again, never below 10%. Locked and unhealthy
   backends are never touched.
3. **Mode:**
   - `off`: nothing happens;
   - `suggest`: it waits for your Approve (the default);
   - `auto`: it applies the change by itself.

Rejecting a suggestion snoozes it for 10 minutes. In `auto`, a turned-down
backend is tried again later, so it can earn its share back once it's fast.

The routes matter here too: the AI only compares backends **of the same
app**. A photo server isn't "slow" because the wiki is faster.

### 5.9 Remembering your changes (saved settings)

**In one sentence:** weights, locks, the AI mode and policy you change on
the dashboard survive a restart.

**Picture:** the manager's notebook. Before going home, they write down
what changed today.

**How it works** (`internal/state`): after each change, UniLB writes
`state.json` in the data folder. To make sure a power cut can never leave a
half-written file, it writes a new file first, then swaps it in.

**Who wins, the notebook or the config file?** Each saved change also
records what `config.yaml` said at the time. At startup:

- the file still says the same → your dashboard change comes back;
- you edited that setting in the file since → **the file wins** (you
  clearly meant the new value).

### 5.10 Changing settings while it runs (live reload)

**In one sentence:** save `config.yaml` and UniLB applies it within a few
seconds, without dropping anyone.

**Picture:** the building's directory board is updated while visitors keep
coming in. Visitors already inside finish their business the old way;
newcomers follow the new board.

**How it works** (`internal/app/reload.go`):

1. UniLB checks the file every 2 seconds. When it changed, it waits for one
   more check so a half-saved file is never read.
2. It builds a complete new setup from the file. **If the file has a
   mistake, it's refused**, the reason goes to the log, and the running
   setup keeps working.
3. The new setup goes behind **the same ports**. The part that listens
   (`port.go`) stays; only what answers behind it is swapped, in one step.
   The door never closes, and nobody standing in it is sent away.
4. Requests already in progress finish on the old setup. The next one,
   even on a connection that was already open, gets the new rules.
5. Backends you didn't change are **carried over** with their health,
   statistics and AI scale. Only new or changed ones start fresh.

You can also reload by hand: `kill -HUP <pid>` (Linux, macOS),
`systemctl reload unilb`, or `POST /reload` on the admin API.

### 5.11 Graphs (Prometheus metrics)

**In one sentence:** `http://127.0.0.1:9090/metrics` lists UniLB's numbers in
a format graphing tools understand.

**Picture:** the tally sheet the receptionist keeps: visitors per employee,
how long each took, how many were turned away.

**How it works** (`internal/metrics`): **Prometheus** (a free tool) reads
that page every few seconds and stores the history; **Grafana** draws the
graphs. You get requests, failures, in-flight requests, a response-time
histogram per backend, answers per route and status, health, weights and
the AI's scale. A "histogram" counts answers by speed: how many took under
5 ms, under 10 ms, and so on, so you can see the slow tail, not only an
average.

### 5.12 Protection against misbehaving clients and backends

**In one sentence:** timeouts and limits so nobody can hold UniLB hostage.

**Picture:** the receptionist doesn't wait forever for a visitor who
mumbles their name one letter per minute, or for an employee who never
picks up.

| Protection | Default | Stops |
|---|---|---|
| Header timeout | 10 s | **Slowloris**: a client sends its request extremely slowly to tie up connections |
| `client_timeout` | 60 s | a client that stalls while uploading or stops reading the answer |
| `connect_timeout` | 2 s | waiting on a backend machine that's off |
| `response_timeout` | 2 min | a backend that accepts the request but never answers |
| `max_body_size` | off | huge uploads (set e.g. `100MB`) |
| Client-IP headers | always | a client pretending to be someone else with a fake `X-Forwarded-For` header: UniLB replaces it with the real address |

A stalled upload gets "408 request timeout"; the next visitor isn't affected.
Long downloads and live streams are fine: only a *stall* is cut, not a long
transfer.

### 5.13 The request log

**In one sentence:** `-access-log` prints one line per request.

Each line has the client, method, name, path, status, size, time, route and
the backend that answered. Query strings (the `?token=...` part of a URL)
are never logged, because they often contain secrets.

## 6. Where things live

| What | Where | What's in it |
|---|---|---|
| The program | one file: `unilb` (`unilb.exe` on Windows) | everything, including the dashboard |
| Settings | `config.yaml` (optional) | backends, routes, rules. [`config.yaml`](../config.yaml) in the repository explains every option |
| The data folder | Windows: `%AppData%\unilb`; Linux: `~/.config/unilb`; macOS: `~/Library/Application Support/unilb`; Docker and the Linux service: `/var/lib/unilb` | `unilb-ca.crt` and `unilb-ca.key` (the CA), `state.json` (your dashboard changes) |

Back up the data folder: losing `unilb-ca.key` means trusting a new CA on
every device again. Never share that key: whoever has it can impersonate
your apps to your devices.

Settings come from three places. If two say different things, the first one
wins:

1. the command line (`-route`, `-allow`, ...);
2. environment variables (`UNILB_ADMIN_TOKEN`, ...);
3. `config.yaml`.

## 7. The code, folder by folder

The whole program is Go, with one outside library (to read YAML). Every
folder is a separate piece with one job:

```
cmd/unilb           the program: reads the flags, prints the banner, starts everything
internal/app        connects all the pieces; live reload; end-to-end tests
internal/config     reads config.yaml, fills in defaults, rejects mistakes
internal/proxy      the receptionist: routing, forwarding, retries, timeouts
internal/balancer   backends, their counters, and the three algorithms
internal/health     active and passive health checks
internal/access     the guard: allowlists, password hashes, the login limiter
internal/certs      the local CA and certificates; the /unilb-ca page
internal/control    the office manager: advisors, verification, guardrails, modes
internal/admin      the dashboard and admin API (the page itself is in admin/ui)
internal/metrics    the /metrics page
internal/state      state.json: saving and restoring dashboard changes
internal/demo       the three fake backends and traffic of -demo
cmd/testbackend     a fake backend for experiments (-delay makes it slow)
cmd/advisor-eval    measures how often each advisor is right
```

A good reading order: `internal/balancer/backend.go` → `internal/proxy/proxy.go`
→ `internal/health/health.go` → `internal/control/controller.go`
→ `internal/app/app.go`. The comments explain the why, not just the what,
and the tests (`*_test.go`) show each piece in action.

## 8. When something goes wrong

| What you see | Likely reason | What to do |
|---|---|---|
| `port: address already in use` at start | another program uses that port | pick another: `-listen :8081` |
| 404 "no app is set up at this address" | the name or path matches no route, and there's no catch-all | check the name you typed against `GET /routes` (or the banner) |
| 503 "no healthy backends" | every backend of that route is DOWN | check the dashboard: is the app running? Does its health page answer? |
| 502 "bad gateway" | the backend refused, crashed, or took longer than `response_timeout` to start answering | check the app's own log; for slow jobs, raise `proxy.response_timeout` |
| 403 forbidden | the route's `allow:` doesn't include this device | add its address or network to `allow:` |
| 429 too many requests | 10 wrong passwords in a minute from this address | wait a minute |
| Browser warns "not secure" on HTTPS | this device doesn't trust UniLB's CA yet | open `/unilb-ca` on port 8080 from that device |
| A config change didn't apply | the file has a mistake | the log says why; the old config is still running |
| Dashboard unreachable from the phone | it listens on this computer only | set `admin.listen: ":9090"`, then log in with the token from `unilb -show-token` |

## 9. Check yourself

Try to answer before opening each answer.

<details>
<summary>1. What's the difference between the data plane and the control plane?</summary>

The data plane (the receptionist) handles every request, immediately. The
control plane (the manager) looks at statistics every few seconds and
changes settings. The AI is only in the control plane, so it can never slow
down or block a request.
</details>

<details>
<summary>2. A backend has weight 4, and the AI set its scale to 50%. Two other backends have weight 2 and scale 100%. What share does the first one get?</summary>

Its effective weight is 4 × 50% = 2. The total is 2 + 2 + 2 = 6, so it gets
2/6, one third. The AI could only lower it, never raise it above weight 4.
</details>

<details>
<summary>3. A GET request fails on backend A. What happens? And a POST?</summary>

The GET is retried on another backend: reading twice is harmless. The POST
gets an error and is not retried, because backend A may already have done
the work (saved the form, charged the card) before failing.
</details>

<details>
<summary>4. Two routes: <code>*.home.lan</code> and <code>photos.home.lan/api</code>. Which one gets <code>photos.home.lan/api/albums</code>? And <code>photos.home.lan/</code>?</summary>

`/api/albums` goes to `photos.home.lan/api`: an exact name beats a wildcard.
`photos.home.lan/` doesn't match that route's path, so it goes to
`*.home.lan`.
</details>

<details>
<summary>5. Why does UniLB store a hash of your password, scrambled 600,000 times, instead of the password?</summary>

If someone steals the config file, they get the hash, not the password.
A hash can't be reversed, so they would have to guess passwords and
scramble each guess 600,000 times to compare. That makes each guess slow,
and millions of guesses impractical.
</details>

<details>
<summary>6. Why must each device trust UniLB's CA once, and why does the trust page stay on plain HTTP?</summary>

Devices only accept certificates signed by a CA they trust, and they've
never heard of your home's CA. The trust page must be reachable *before*
the device trusts the CA: over HTTPS, it would show a warning, the very
thing you're trying to fix. The fingerprint lets you check the certificate
wasn't swapped on the way.
</details>

<details>
<summary>7. You save config.yaml with a typo. What happens to your apps?</summary>

Nothing: UniLB refuses the new config, writes the reason in its log, and
keeps running the previous one. Fix the typo and save again.
</details>

<details>
<summary>8. You set a weight to 0 on the dashboard, then restart UniLB. What weight does that backend have? What if you changed its weight in config.yaml before restarting?</summary>

0: the dashboard change was saved in `state.json` and comes back. But if you
edited that backend's weight in `config.yaml` in between, the file wins,
because you changed it after the dashboard change.
</details>
