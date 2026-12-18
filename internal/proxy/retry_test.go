package proxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/guy-uy/unilb/internal/balancer"
)

// deadBackend returns a backend whose server has been shut down,
// so connecting to it gets "connection refused", just like a crashed machine.
func deadBackend(t *testing.T, name string) *balancer.Backend {
	srv := httptest.NewServer(http.NotFoundHandler())
	u, _ := url.Parse(srv.URL)
	srv.Close()
	return balancer.NewBackend(name, u, 1)
}

func liveBackend(t *testing.T, name string, hits *atomic.Int64) *balancer.Backend {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		io.WriteString(w, "hello from "+name)
	}))
	t.Cleanup(srv.Close)
	u, _ := url.Parse(srv.URL)
	return balancer.NewBackend(name, u, 1)
}

func TestRetryGetOnAnotherBackend(t *testing.T) {
	var hits atomic.Int64
	dead := deadBackend(t, "dead")
	live := liveBackend(t, "live", &hits)
	backends := []*balancer.Backend{dead, live} // round robin tries "dead" first

	var reported []string
	h := New(balancer.NewRoundRobin(backends), backends, Options{
		MaxAttempts: 3,
		OnFailure:   func(b *balancer.Backend) { reported = append(reported, b.Name) },
	})

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/", nil))

	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "hello from live") {
		t.Fatalf("got %d %q, want 200 from live", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("X-Served-By"); got != "live" {
		t.Errorf("X-Served-By = %q, want live", got)
	}
	if len(reported) != 1 || reported[0] != "dead" {
		t.Errorf("passive failures reported = %v, want [dead]", reported)
	}
}

func TestNoRetryForPost(t *testing.T) {
	var hits atomic.Int64
	dead := deadBackend(t, "dead")
	live := liveBackend(t, "live", &hits)
	backends := []*balancer.Backend{dead, live}

	h := New(balancer.NewRoundRobin(backends), backends, Options{MaxAttempts: 3})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/pay", strings.NewReader(`{"amount":10}`)))

	if rec.Code != http.StatusBadGateway {
		t.Errorf("status = %d, want 502 (POST must not be retried)", rec.Code)
	}
	if hits.Load() != 0 {
		t.Errorf("live backend got %d requests, want 0", hits.Load())
	}
}

func TestMaxAttempts1MeansNoRetry(t *testing.T) {
	var hits atomic.Int64
	backends := []*balancer.Backend{deadBackend(t, "dead"), liveBackend(t, "live", &hits)}

	h := New(balancer.NewRoundRobin(backends), backends, Options{MaxAttempts: 1})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/", nil))

	if rec.Code != http.StatusBadGateway {
		t.Errorf("status = %d, want 502", rec.Code)
	}
}

func TestAllBackendsDead(t *testing.T) {
	backends := []*balancer.Backend{deadBackend(t, "a"), deadBackend(t, "b")}

	h := New(balancer.NewRoundRobin(backends), backends, Options{MaxAttempts: 5})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/", nil))

	if rec.Code != http.StatusBadGateway {
		t.Errorf("status = %d, want 502", rec.Code)
	}
	if got := rec.Header().Get("X-Served-By"); got != "" {
		t.Errorf("X-Served-By = %q on a failed request, want empty", got)
	}
}
