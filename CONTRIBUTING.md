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

## Pull requests

- One topic per pull request, with tests for new behaviour.
- CI must pass: lint, tests on Linux, Windows and macOS, the vulnerability
  scan, builds, and the container smoke test.
- Write commit messages that say *why*, not only *what*.
