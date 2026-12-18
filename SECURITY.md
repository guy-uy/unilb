# Security policy

## Reporting a vulnerability

Please **do not open a public issue** for security problems.

Report them privately through GitHub instead: **Security** tab → **Report a
vulnerability** ([private vulnerability reporting](https://docs.github.com/en/code-security/security-advisories/guidance-on-reporting-and-writing-information-about-vulnerabilities/privately-reporting-a-security-vulnerability)).
Only the maintainers can see the report.

Please include what you found, how to reproduce it, and the version
(`unilb -version`). You'll get an answer within 7 days. Once a fix is released,
a security advisory credits you, unless you prefer otherwise.

## Supported versions

Only the latest release gets security fixes. Releases are signed: see
[verifying a release](docs/deployment.md#verifying-a-release-yourself).

## Secure defaults

- The admin API and dashboard listen on `127.0.0.1` (this machine only).
- An admin port reachable from other machines **requires** a token
  (`UNILB_ADMIN_TOKEN`), or the load balancer refuses to start.
- Changes from other websites are refused (CSRF protection), and the
  dashboard is served with a strict Content-Security-Policy.
- The container image has no shell, runs as an unprivileged user, and works
  with a read-only filesystem.
- The AI advisor can never raise a backend above the weight a human set, and
  every suggestion is checked against the measured numbers before it can
  apply.

Keep secrets in environment variables or your platform's secret store, never
in the config file.
