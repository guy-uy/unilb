package health

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	"github.com/guy-uy/unilb/internal/balancer"
	"github.com/guy-uy/unilb/internal/config"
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

// A redirect proves the app is running (think "/" sending you to /login),
// so it counts as healthy, and it is NOT followed: the target may be another
// host. 4xx and 5xx answers count as failures.
func TestProbeStatusRule(t *testing.T) {
	cases := []struct {
		status  int
		healthy bool
	}{
		{http.StatusOK, true},
		{http.StatusNoContent, true},
		{http.StatusFound, true},
		{http.StatusNotFound, false},
		{http.StatusServiceUnavailable, false},
	}
	for _, tc := range cases {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if tc.status == http.StatusFound {
				http.Redirect(w, r, "http://unreachable.invalid/login", tc.status)
				return
			}
			w.WriteHeader(tc.status)
		}))
		u, _ := url.Parse(srv.URL)
		be := balancer.NewBackend("app", u, 1)
		c := NewChecker([]*balancer.Backend{be}, config.HealthCheck{Path: "/", Timeout: time.Second})
		if got := c.probe(context.Background(), be); got != tc.healthy {
			t.Errorf("status %d: healthy = %v, want %v", tc.status, got, tc.healthy)
		}
		srv.Close()
	}
}

// Health checks must reach the backends themselves, even if the machine
// has an HTTP_PROXY setting meant for something else.
func TestHealthChecksIgnoreHTTPProxy(t *testing.T) {
	c := NewChecker(nil, config.HealthCheck{Timeout: time.Second})
	if c.client.Transport.(*http.Transport).Proxy != nil {
		t.Error("health checks would follow HTTP_PROXY")
	}
}
