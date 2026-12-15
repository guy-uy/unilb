# Universal Load Balancer

A lightweight HTTP load balancer written in Go, growing into an **AI-assisted** load balancer: a fast, simple data plane routes every request, and a separate control plane (later, an AI model chosen per load balancer) tunes it. The user can always override it.

> Status: **MVP**: round robin, active health checks, YAML config, graceful shutdown.

## Architecture

```
Client ──▶ proxy (internal/proxy) ──asks──▶ Balancer interface (internal/balancer)
                    │                              ▲ reads up/down
                    ▼                              │
               backend servers ◀──probes── health checker (internal/health)
```

- `cmd/lb`: the load balancer program
- `cmd/testbackend`: a fake server for local testing
- `internal/config`: loads and validates `config.yaml`
- `internal/balancer`: `Backend`, the `Balancer` interface, round robin
- `internal/health`: active health checks with up/down thresholds
- `internal/proxy`: forwards requests with `httputil.ReverseProxy`

## Run it locally

Start three fake backends (each in its own terminal):

```
go run ./cmd/testbackend -port 9001 -name server-1
go run ./cmd/testbackend -port 9002 -name server-2
go run ./cmd/testbackend -port 9003 -name server-3
```

Start the load balancer:

```
go run ./cmd/lb -config config.yaml
```

Send requests and watch the `X-Served-By` header rotate:

```
curl.exe -i http://localhost:8080/
```

Stop one backend, and within about 3 health-check intervals the load balancer stops sending it traffic. Restart it and it comes back.

## Test

```
go test ./...
```

## Roadmap

1. ✅ MVP: round robin, health checks, config file
2. Passive health checks and retries, weighted and least-connections algorithms, metrics endpoint
3. Control plane with rule-based tuning
4. AI advisor with per-LB model/effort and off / suggest / auto modes
5. Security levels (none → API key → TLS → mTLS) and a dashboard
6. Docker image, single-binary releases, multiple LBs
