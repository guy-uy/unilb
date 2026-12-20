# HTTPS at home

Browsers mark plain `http://` pages "Not secure", some features (camera,
clipboard, installable web apps) only work over HTTPS, and on plain HTTP
anyone on your Wi-Fi can read what passes, passwords included. UniLB can
serve every app over HTTPS, with two ways to get certificates:

| | Local CA (default) | Your own files |
|---|---|---|
| Setup | `unilb -https ...` | `cert_file:` and `key_file:` |
| Names | anything: `photos.home.lan`, `nas`, `192.168.1.10` | the names on your certificate |
| Devices | install one certificate on each, once | nothing to install |
| Good for | home networks | a domain you own (e.g. Let's Encrypt with a DNS challenge) |

## The local CA in 3 steps

**1. Turn it on.** Add `-https` to the command, or to `config.yaml`:

```yaml
https:
  listen: ":8443"    # or ":443", so addresses need no port number
```

The first start makes a small certificate authority in the data folder
and prints where. From then on, plain `http://` visitors are sent to
`https://` (set `redirect: false` to keep both).

**2. Trust it on each device, once.** On the phone or laptop, open
`http://<UniLB machine>:8080/unilb-ca` (the banner prints the exact
address). That page has the certificate and short steps for iPhone,
Android, Windows, Mac, Linux and Firefox. Check that the fingerprint it
shows starts like the one the banner printed.

**3. Visit your apps over HTTPS**, e.g. `https://photos.home.lan:8443`.

UniLB signs a certificate for each app name the first time a browser asks,
valid for a month, and renews it on its own. It only signs names it knows:
every route's `host`, the names under `https.hosts`, `localhost`, and IP
addresses. With top-level `backends:` (the catch-all, which answers any
name), home names like `nas`, `nas.lan` or `x.home.arpa` work too. To use
another name, add it:

```yaml
https:
  listen: ":443"
  hosts: [myhome.example.com]
```

If a browser can't connect at all, the log says which name UniLB refused.

## Where things are kept

The CA is two files in the data folder:

- `unilb-ca.crt`: the certificate you install on devices. Public.
- `unilb-ca.key`: its private key. **Anyone who gets it can impersonate
  any website to the devices that trust your CA.** It's written readable
  by you only; keep it that way, and don't copy it around.

The data folder is `data_dir:` in the config, or the `UNILB_DATA_DIR`
environment variable, else `unilb` in your user config folder
(`%AppData%\unilb` on Windows, `~/.config/unilb` on Linux,
`~/Library/Application Support/unilb` on macOS). The container image and
the systemd service use `/var/lib/unilb`: keep it on a volume, or every new
container makes a new CA that devices don't trust yet.

To start over, stop UniLB, delete both files, start it again, and install
the new certificate on your devices. Remove the old one from them too.

## Your own certificate

```yaml
https:
  listen: ":443"
  cert_file: /etc/letsencrypt/live/home.example.com/fullchain.pem
  key_file:  /etc/letsencrypt/live/home.example.com/privkey.pem
```

UniLB checks the files every 30 seconds and switches to a renewed
certificate on its own: no restart after `certbot renew`. If the new files
are broken, it keeps the old certificate and says so in the log.

## Good to know

- **HTTP/2** is on for HTTPS visitors. Apps behind UniLB keep talking plain
  HTTP/1.1 to it, and see `X-Forwarded-Proto: https`.
- **Port 443** needs administrator rights on Linux and macOS: run with
  `sudo`, or give the binary the right once with
  `sudo setcap cap_net_bind_service=+ep $(which unilb)`. The systemd unit
  has the lines to uncomment.
- **The redirect** is a 307 ("temporary"), so browsers don't remember it:
  turning HTTPS off later just works.
- **Passwords** (`users:`) should only be used over HTTPS. UniLB warns at
  startup when they aren't.
- TLS 1.2 is the oldest version accepted.
