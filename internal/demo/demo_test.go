package demo

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// The demo backends answer on loopback, one is slow on purpose, and they
// all stop when the context ends.
func TestBackends(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	backends, err := Backends(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(backends) != len(machines) {
		t.Fatalf("got %d backends, want %d", len(backends), len(machines))
	}
	for i, b := range backends {
		start := time.Now()
		resp, err := http.Get(b.URL + "/hello")
		if err != nil {
			t.Fatalf("%s: %v", b.Name, err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if !strings.Contains(string(body), "Hello from "+b.Name) {
			t.Errorf("%s answered %q", b.Name, body)
		}
		if took := time.Since(start); took < machines[i].delay*8/10 {
			t.Errorf("%s answered in %v, should take about %v", b.Name, took, machines[i].delay)
		}
	}
	cancel()
	time.Sleep(50 * time.Millisecond)
	if resp, err := http.Get(backends[0].URL); err == nil {
		resp.Body.Close()
		t.Error("backends should stop with the context")
	}
}

// Traffic keeps sending requests until it's told to stop.
func TestTraffic(t *testing.T) {
	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	Traffic(ctx, srv.URL, 40) // returns when ctx ends
	if n := hits.Load(); n < 8 || n > 40 {
		t.Errorf("%d requests in 0.5s at ~40/s", n)
	}
}
