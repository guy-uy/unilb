package app

import (
	"io"
	"runtime"
	"strconv"
	"time"

	"github.com/guy-uy/unilb/internal/balancer"
	"github.com/guy-uy/unilb/internal/metrics"
)

// writeMetrics answers GET /metrics on the admin port.
func (a *App) writeMetrics(w io.Writer) {
	m := metrics.New(w)
	defer m.Flush()

	m.Sample("unilb_build_info", metrics.Gauge, "Always 1: the labels say which UniLB this is.", 1, "version", a.version)
	m.Sample("unilb_uptime_seconds", metrics.Gauge, "Seconds since UniLB started.", time.Since(a.started).Seconds())

	shares := balancer.Shares(a.Backends)
	per := func(name, kind, help string, value func(b *balancer.Backend) float64) {
		for _, b := range a.Backends {
			m.Sample(name, kind, help, value(b), "route", b.Route, "backend", b.Name)
		}
	}
	bool01 := func(v bool) float64 {
		if v {
			return 1
		}
		return 0
	}
	per("unilb_backend_up", metrics.Gauge, "1 if health checks say the backend is up.", func(b *balancer.Backend) float64 { return bool01(b.Healthy()) })
	per("unilb_backend_weight", metrics.Gauge, "The weight you set.", func(b *balancer.Backend) float64 { return float64(b.Weight()) })
	per("unilb_backend_ai_scale_ratio", metrics.Gauge, "How far the AI turned the backend down: 1 = not at all.", func(b *balancer.Backend) float64 { return float64(b.Scale()) / 100 })
	per("unilb_backend_share_ratio", metrics.Gauge, "Part of its route's traffic the backend gets now (0 to 1).", func(b *balancer.Backend) float64 { return shares[b] / 100 })
	per("unilb_backend_locked", metrics.Gauge, "1 if the AI may not change this backend.", func(b *balancer.Backend) float64 { return bool01(b.Locked()) })
	per("unilb_backend_in_flight", metrics.Gauge, "Requests the backend is handling right now.", func(b *balancer.Backend) float64 { return float64(b.Stats.InFlight()) })
	per("unilb_backend_requests_total", metrics.Counter, "Requests sent to the backend.", func(b *balancer.Backend) float64 { return float64(b.Stats.Snapshot().Requests) })
	per("unilb_backend_failures_total", metrics.Counter, "Requests that failed because of the backend (unreachable, 5xx, broke off).", func(b *balancer.Backend) float64 { return float64(b.Stats.Snapshot().Failures) })
	for _, b := range a.Backends {
		h := b.Stats.Latency()
		m.Histogram("unilb_backend_latency_seconds", "Time until the backend's answer started (time to first byte).",
			balancer.LatencyBuckets[:], h.Cumulative, h.Count, h.Sum, "route", b.Route, "backend", b.Name)
	}

	for _, r := range a.handler.Answers() {
		for c, n := range r.ByClass {
			m.Sample("unilb_responses_total", metrics.Counter, "Answers sent to visitors, by route and status class.",
				float64(n), "route", r.Route, "code", strconv.Itoa(c+1)+"xx")
		}
	}
	m.Sample("unilb_unrouted_requests_total", metrics.Counter, "Requests that matched no route (answered 404).", float64(a.handler.Unrouted()))

	st := a.Control.Status()
	for _, mode := range []string{"off", "suggest", "auto"} {
		m.Sample("unilb_ai_mode", metrics.Gauge, "1 for the control plane's current mode.", bool01(string(st.Mode) == mode), "mode", mode)
	}
	m.Sample("unilb_ai_pending_suggestions", metrics.Gauge, "Suggestions waiting for your approval.", float64(len(st.Pending)))

	var mem runtime.MemStats
	runtime.ReadMemStats(&mem)
	m.Sample("go_goroutines", metrics.Gauge, "Goroutines running now.", float64(runtime.NumGoroutine()))
	m.Sample("go_memstats_heap_alloc_bytes", metrics.Gauge, "Bytes of memory in use by Go objects.", float64(mem.HeapAlloc))
	m.Sample("go_memstats_sys_bytes", metrics.Gauge, "Bytes of memory UniLB got from the operating system.", float64(mem.Sys))
}
