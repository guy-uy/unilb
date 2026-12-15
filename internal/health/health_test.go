package health

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	"universal-lb/internal/balancer"
	"universal-lb/internal/config"
)

func TestThresholds(t *testing.T) {
	// A fake backend whose health we can flip from the test.
	var up atomic.Bool
	up.Store(true)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if up.Load() {
			w.WriteHeader(http.StatusOK)
		} else {
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer srv.Close()

	u, _ := url.Parse(srv.URL)
	be := balancer.NewBackend("fake", u, 1)
	c := NewChecker([]*balancer.Backend{be}, config.HealthCheck{
		Path: "/health", Timeout: time.Second,
		UnhealthyThreshold: 3, HealthyThreshold: 2,
	})
	ctx := context.Background()

	up.Store(false)
	c.CheckAll(ctx)
	c.CheckAll(ctx)
	if !be.Healthy() {
		t.Fatal("marked down after 2 failures; threshold is 3")
	}
	c.CheckAll(ctx)
	if be.Healthy() {
		t.Fatal("still up after 3 failures")
	}

	up.Store(true)
	c.CheckAll(ctx)
	if be.Healthy() {
		t.Fatal("marked up after 1 success; threshold is 2")
	}
	c.CheckAll(ctx)
	if !be.Healthy() {
		t.Fatal("still down after 2 successes")
	}
}
