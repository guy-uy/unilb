# Contributing

Thanks for helping! Bug reports, ideas and pull requests are welcome.

## Before you start

- For a bug, open an issue with the steps to reproduce it.
- For a bigger change, open an issue first, so we can agree on the approach
  before you spend time on it.
- Security problems: see [SECURITY.md](SECURITY.md), never a public issue.
- Everyone taking part follows the [code of conduct](CODE_OF_CONDUCT.md).

## Development

You need [Go](https://go.dev/dl/) (version in `go.mod`). Docker is optional.

```sh
go test ./...                      # all tests, including end-to-end ones
go test -race ./...                # what CI runs (needs a C compiler)
golangci-lint run                  # lint + formatting
go run ./cmd/testbackend -port 9001 -name a &
go run ./cmd/unilb -config config.yaml
```

Changing the AI prompt or the rules? Run the benchmark before and after, and
put both results in the pull request:

```sh
go run ./cmd/advisor-eval -runs 3 -advisors "rules,ollama:gemma4:e4b-it-qat@low"
```

## How the code is organised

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

## Pull requests

- One topic per pull request, with tests for new behaviour.
- CI must pass: lint, tests on Linux, Windows and macOS, the vulnerability
  scan, builds, and the container smoke test.
- Write commit messages that say *why*, not only *what*.
