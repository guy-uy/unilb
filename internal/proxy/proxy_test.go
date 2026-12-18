package proxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/guy-uy/unilb/internal/balancer"
)

// End-to-end: real HTTP servers as backends, a real request through the proxy.
func TestProxyForwardsAndRotates(t *testing.T) {
	var backends []*balancer.Backend
	for _, name := range []string{"one", "two"} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			io.WriteString(w, "hello from "+name+" "+r.URL.Path)
		}))
		defer srv.Close()
		u, _ := url.Parse(srv.URL)
		backends = append(backends, balancer.NewBackend(name, u, 1))
	}

	lb := httptest.NewServer(New(balancer.NewRoundRobin(backends), backends, Options{}))
	defer lb.Close()

	for _, want := range []string{"one", "two", "one"} {
		resp, err := http.Get(lb.URL + "/hi")
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()

		if got := resp.Header.Get("X-Served-By"); got != want {
			t.Errorf("X-Served-By = %q, want %q", got, want)
		}
		if !strings.Contains(string(body), "hello from "+want+" /hi") {
			t.Errorf("body = %q", body)
		}
	}
}

func TestProxyNoHealthyBackends(t *testing.T) {
	u, _ := url.Parse("http://unused.test")
	be := balancer.NewBackend("down", u, 1)
	be.SetHealthy(false)
	backends := []*balancer.Backend{be}

	rec := httptest.NewRecorder()
	New(balancer.NewRoundRobin(backends), backends, Options{}).ServeHTTP(rec, httptest.NewRequest("GET", "/", nil))

	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("status = %d, want 503", rec.Code)
	}
}

// A backend that answers 500 must show up as failing in the stats, but the
// response still goes to the client unchanged and isn't retried.
func TestServerErrorsCountAsFailures(t *testing.T) {
	calls := 0
	broken := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer broken.Close()
	u, _ := url.Parse(broken.URL)
	b := balancer.NewBackend("broken", u, 1)
	h := New(balancer.NewRoundRobin([]*balancer.Backend{b}), []*balancer.Backend{b}, Options{MaxAttempts: 3})

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/", nil))
	if rec.Code != 500 || calls != 1 {
		t.Errorf("status %d after %d calls, want the backend's 500 after exactly 1 call", rec.Code, calls)
	}
	if s := b.Stats.Snapshot(); s.Failures != 1 || s.Requests != 1 {
		t.Errorf("stats = %+v, want 1 request and 1 failure", s)
	}
}
