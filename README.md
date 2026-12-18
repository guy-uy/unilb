# Universal Load Balancer

A lightweight HTTP load balancer written in Go, growing into an **AI-assisted** load balancer: a fast, simple data plane routes every request, and a separate control plane (later, an AI model chosen per load balancer) tunes it. The user can always override it.

> Status: round robin, weighted round robin and least-connections; active and passive health checks; safe retries; live per-backend stats; an admin API to change weights at runtime.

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
- `internal/balancer`: `Backend`, live `Stats`, the `Balancer` interface and the algorithms
- `internal/health`: active and passive health checks with up/down thresholds
- `internal/proxy`: forwards requests with `httputil.ReverseProxy`, retries safe requests
- `internal/admin`: control panel API (stats, weights)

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

## Admin API

Listens on `127.0.0.1:9090` by default (this machine only).

```
curl.exe http://127.0.0.1:9090/backends
curl.exe -X PUT http://127.0.0.1:9090/backends/server-2/weight -d '{\"weight\": 0}'
```

Setting a weight to 0 drains a backend: it gets no new requests. When its `in_flight` is 0, it's safe to switch off.

## Test

```
go test ./...
```

## Roadmap

1. ✅ MVP: round robin, health checks, config file
2. ✅ Passive health checks, safe retries, weighted round robin
3. ✅ Live stats, least-connections, admin API
4. Control plane with rule-based tuning
5. AI advisor with per-LB model/effort and off / suggest / auto modes
6. Security levels (none → API key → TLS → mTLS) and a dashboard
7. Docker image, single-binary releases, multiple LBs
