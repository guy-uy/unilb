// Package demo powers `unilb -demo`: three fake backends running inside the
// binary (one of them slow) and a gentle stream of requests, so the dashboard
// comes alive with one command and nothing else installed.
package demo

import (
	"context"
	"fmt"
	"io"
	"math"
	"math/rand/v2"
	"net"
	"net/http"
	"time"

	"github.com/guy-uy/unilb/internal/config"
)

// machine is one pretend server.
type machine struct {
	name, platform, notes string
	weight                int
	delay                 time.Duration // simulated work per request
}

var machines = []machine{
	{"cloud-vm", "cloud", "4 vCPU in Frankfurt", 2, 4 * time.Millisecond},
	{"lan-server", "lan", "the office rack", 1, 2 * time.Millisecond},
	{"old-laptop", "home", "an old laptop: slow on purpose", 1, 150 * time.Millisecond},
}

// Backends starts the fake servers on random loopback ports and returns them
// as config entries. They stop when ctx is cancelled.
func Backends(ctx context.Context) ([]config.Backend, error) {
	var out []config.Backend
	for _, m := range machines {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			return nil, fmt.Errorf("demo backend %s: %w", m.name, err)
		}
		srv := &http.Server{Handler: handler(m), ReadHeaderTimeout: 5 * time.Second}
		go func() { _ = srv.Serve(ln) }()
		context.AfterFunc(ctx, func() { _ = srv.Close() })
		w := m.weight
		out = append(out, config.Backend{
			Name: m.name, URL: "http://" + ln.Addr().String(),
			Weight: &w, Platform: m.platform, Notes: m.notes,
		})
	}
	return out, nil
}

func handler(m machine) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// ±20% jitter so latency charts look like real life, not a flat line.
		d := time.Duration(float64(m.delay) * (0.8 + 0.4*rand.Float64()))
		select {
		case <-time.After(d):
		case <-r.Context().Done():
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		fmt.Fprintf(w, "Hello from %s (%s)\n", m.name, r.URL.Path)
	})
}

// Traffic sends requests to the proxy until ctx is cancelled: about rps per
// second, rising and falling slowly so the dashboard has something to show.
func Traffic(ctx context.Context, proxyURL string, rps float64) {
	client := &http.Client{Timeout: 10 * time.Second}
	inFlight := make(chan struct{}, 64) // never pile up more than this
	start := time.Now()
	for {
		// A one-minute wave between 60% and 140% of rps.
		phase := time.Since(start).Seconds() / 60 * 2 * math.Pi
		rate := rps * (1 + 0.4*math.Sin(phase))
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Duration(float64(time.Second) / rate)):
		}
		select {
		case inFlight <- struct{}{}:
		default:
			continue // the proxy is saturated: skip this one
		}
		go func() {
			defer func() { <-inFlight }()
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, proxyURL+"/", nil)
			if err != nil {
				return
			}
			resp, err := client.Do(req)
			if err != nil {
				return
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
		}()
	}
}
