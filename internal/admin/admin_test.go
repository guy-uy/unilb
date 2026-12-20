package admin

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/guy-uy/unilb/internal/balancer"
	"github.com/guy-uy/unilb/internal/control"
)

func setup() ([]*balancer.Backend, http.Handler) {
	backends, h, _ := setupWithControl()
	return backends, h
}

func setupWithControl() ([]*balancer.Backend, http.Handler, *control.Controller) {
	u, _ := url.Parse("http://localhost:9001")
	backends := []*balancer.Backend{balancer.NewBackend("server-1", u, 3)}
	ctrl := control.New(backends, control.Rules{}, control.Settings{Mode: control.ModeSuggest, Interval: time.Second, MinScale: 10})
	return backends, NewHandler(backends, ctrl, Options{Version: "test"}), ctrl
}

func TestLockResetsScale(t *testing.T) {
	backends, h := setup()
	backends[0].SetScale(30)

	if rec := do(h, "PUT", "/backends/server-1/lock", `{"locked": true}`); rec.Code != 200 {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	if !backends[0].Locked() || backends[0].Scale() != 100 {
		t.Errorf("locked=%v scale=%d, want true/100", backends[0].Locked(), backends[0].Scale())
	}
	if rec := do(h, "PUT", "/backends/server-1/lock", `{}`); rec.Code != 400 {
		t.Errorf("missing field: status %d, want 400", rec.Code)
	}
}

func TestControlMode(t *testing.T) {
	_, h, ctrl := setupWithControl()

	if rec := do(h, "PUT", "/control/mode", `{"mode": "auto"}`); rec.Code != 200 {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	if ctrl.Status().Mode != control.ModeAuto {
		t.Errorf("mode = %s, want auto", ctrl.Status().Mode)
	}
	if rec := do(h, "PUT", "/control/mode", `{"mode": "yolo"}`); rec.Code != 400 {
		t.Errorf("bad mode: status %d, want 400", rec.Code)
	}

	rec := do(h, "GET", "/control", "")
	var st control.Status
	if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil || st.Mode != control.ModeAuto || st.Advisor != "rules" {
		t.Errorf("GET /control = %s (err %v)", rec.Body, err)
	}
}

func TestApproveUnknownSuggestion(t *testing.T) {
	_, h := setup()
	if rec := do(h, "POST", "/control/suggestions/99/approve", ""); rec.Code != http.StatusConflict {
		t.Errorf("status %d, want 409", rec.Code)
	}
	if rec := do(h, "POST", "/control/suggestions/abc/approve", ""); rec.Code != 400 {
		t.Errorf("status %d, want 400", rec.Code)
	}
}

func do(h http.Handler, method, path, body string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Host = "localhost:9090" // how the dashboard is normally opened
	h.ServeHTTP(rec, req)
	return rec
}

func TestListBackends(t *testing.T) {
	backends, h := setup()
	backends[0].Stats.Start()

	rec := do(h, "GET", "/backends", "")
	if rec.Code != 200 {
		t.Fatalf("status %d", rec.Code)
	}
	var got []BackendInfo
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Name != "server-1" || got[0].Weight != 3 || !got[0].Healthy || got[0].Stats.InFlight != 1 {
		t.Errorf("got %+v", got)
	}
}

func TestSetWeight(t *testing.T) {
	backends, h := setup()

	if rec := do(h, "PUT", "/backends/server-1/weight", `{"weight": 0}`); rec.Code != 200 {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	if backends[0].Weight() != 0 {
		t.Errorf("weight = %d, want 0", backends[0].Weight())
	}
}

func TestSetWeightErrors(t *testing.T) {
	backends, h := setup()
	cases := []struct {
		path, body string
		want       int
	}{
		{"/backends/nope/weight", `{"weight": 1}`, 404},
		{"/backends/server-1/weight", `{"weight": -1}`, 400},
		{"/backends/server-1/weight", `{}`, 400},
		{"/backends/server-1/weight", `not json`, 400},
	}
	for _, c := range cases {
		if rec := do(h, "PUT", c.path, c.body); rec.Code != c.want {
			t.Errorf("PUT %s %s: status %d, want %d", c.path, c.body, rec.Code, c.want)
		}
	}
	if backends[0].Weight() != 3 {
		t.Errorf("weight changed to %d by a bad request", backends[0].Weight())
	}
	if rec := do(h, "POST", "/backends", ""); rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST /backends: status %d, want 405", rec.Code)
	}
}

func TestPolicyAndReject(t *testing.T) {
	_, h, ctrl := setupWithControl()

	if rec := do(h, "PUT", "/control/policy", `{"policy": "keep home machines light at night"}`); rec.Code != 200 {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	if got := ctrl.Status().Policy; got != "keep home machines light at night" {
		t.Errorf("policy = %q", got)
	}
	if rec := do(h, "PUT", "/control/policy", `{}`); rec.Code != 400 {
		t.Errorf("missing policy: status %d, want 400", rec.Code)
	}
	long := strings.Repeat("x", 2001)
	if rec := do(h, "PUT", "/control/policy", `{"policy": "`+long+`"}`); rec.Code != 400 {
		t.Errorf("too long: status %d, want 400", rec.Code)
	}
	if rec := do(h, "POST", "/control/suggestions/42/reject", ""); rec.Code != 409 {
		t.Errorf("unknown suggestion: status %d, want 409", rec.Code)
	}
}

func TestDashboardServed(t *testing.T) {
	_, h := setup()
	rec := do(h, "GET", "/", "")
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "UniLB") {
		t.Fatalf("status %d", rec.Code)
	}
	if rec.Header().Get("Content-Security-Policy") == "" {
		t.Error("missing Content-Security-Policy header")
	}
	if rec := do(h, "GET", "/app.js", ""); rec.Code != 200 {
		t.Errorf("app.js: status %d", rec.Code)
	}
}

// A browser request from another website must not be able to change anything.
func TestCrossSiteRequestBlocked(t *testing.T) {
	_, h, ctrl := setupWithControl()
	req := httptest.NewRequest("PUT", "/control/mode", strings.NewReader(`{"mode": "auto"}`))
	req.Host = "localhost:9090"
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	req.Header.Set("Origin", "https://evil.example")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden || ctrl.Status().Mode != control.ModeSuggest {
		t.Errorf("status %d, mode %s: cross-site change should be refused", rec.Code, ctrl.Status().Mode)
	}
}

func TestHealthEndpoints(t *testing.T) {
	backends, h := setup()
	if rec := do(h, "GET", "/healthz", ""); rec.Code != 200 || !strings.Contains(rec.Body.String(), `"version": "test"`) {
		t.Errorf("healthz: %d %s", rec.Code, rec.Body)
	}
	if rec := do(h, "GET", "/readyz", ""); rec.Code != 200 {
		t.Errorf("readyz with a healthy backend: %d", rec.Code)
	}
	backends[0].SetHealthy(false)
	if rec := do(h, "GET", "/readyz", ""); rec.Code != 503 {
		t.Errorf("readyz with no healthy backend: %d, want 503", rec.Code)
	}
	backends[0].SetHealthy(true)
	backends[0].SetWeight(0) // drained backends can't take traffic either
	if rec := do(h, "GET", "/readyz", ""); rec.Code != 503 {
		t.Errorf("readyz with only a drained backend: %d, want 503", rec.Code)
	}
}

func TestToken(t *testing.T) {
	u, _ := url.Parse("http://localhost:9001")
	backends := []*balancer.Backend{balancer.NewBackend("server-1", u, 1)}
	ctrl := control.New(backends, control.Rules{}, control.Settings{Mode: control.ModeSuggest, Interval: time.Second, MinScale: 10})
	h := NewHandler(backends, ctrl, Options{Token: "correct-horse-battery-staple"})

	call := func(method, path, auth string) int {
		req := httptest.NewRequest(method, path, strings.NewReader(`{"mode": "off"}`))
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}
	for _, p := range []string{"/", "/app.js", "/style.css", "/theme.js", "/favicon.svg", "/healthz", "/readyz"} {
		if code := call("GET", p, ""); code != 200 {
			t.Errorf("public %s: %d, want 200 without a token", p, code)
		}
	}
	if code := call("GET", "/backends", ""); code != 401 {
		t.Errorf("no token: %d, want 401", code)
	}
	if code := call("GET", "/backends", "Bearer wrong-token-of-some-length"); code != 401 {
		t.Errorf("wrong token: %d, want 401", code)
	}
	if code := call("PUT", "/control/mode", "correct-horse-battery-staple"); code != 401 {
		t.Errorf("token without 'Bearer ': %d, want 401", code)
	}
	if code := call("PUT", "/control/mode", "Bearer correct-horse-battery-staple"); code != 200 || ctrl.Status().Mode != control.ModeOff {
		t.Errorf("right token: %d, mode %s", code, ctrl.Status().Mode)
	}
	if code := call("PUT", "/healthz", ""); code == 200 {
		t.Error("public paths are public for reading only")
	}
}

// DNS rebinding: without a token, only names no outsider controls may reach
// the API. A page on evil.example that pointed its name at 127.0.0.1 used to
// be able to read the stats and set weights to 0.
func TestDNSRebindingBlocked(t *testing.T) {
	u, _ := url.Parse("http://localhost:9001")
	backends := []*balancer.Backend{balancer.NewBackend("server-1", u, 1)}
	ctrl := control.New(backends, control.Rules{}, control.Settings{Mode: control.ModeSuggest, Interval: time.Second, MinScale: 10})
	call := func(h http.Handler, method, path, host, auth string) int {
		req := httptest.NewRequest(method, path, strings.NewReader(`{"weight": 0}`))
		req.Host = host
		req.Header.Set("Sec-Fetch-Site", "same-origin") // what the rebound page's requests look like
		if auth != "" {
			req.Header.Set("Authorization", "Bearer "+auth)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}

	open := NewHandler(backends, ctrl, Options{AllowedHosts: []string{"UniLB.Example.com"}})
	for _, host := range []string{"evil.example:9090", "localhost.evil.example", "nas.local.evil.example"} {
		if code := call(open, "GET", "/backends", host, ""); code != http.StatusForbidden {
			t.Errorf("GET /backends as %s: %d, want 403", host, code)
		}
		if code := call(open, "PUT", "/backends/server-1/weight", host, ""); code != http.StatusForbidden {
			t.Errorf("PUT weight as %s: %d, want 403", host, code)
		}
		if code := call(open, "GET", "/healthz", host, ""); code != 200 {
			t.Errorf("/healthz as %s: %d; health checks may use any name", host, code)
		}
	}
	if backends[0].Weight() != 1 {
		t.Fatal("a blocked request changed the weight")
	}
	for _, host := range []string{"localhost:9090", "127.0.0.1:9090", "[::1]:9090", "10.0.0.5:9090",
		"nas", "nas.local", "pi.lan", "box.home.arpa", "app.internal", "x.localhost", "unilb.example.com:9090"} {
		if code := call(open, "GET", "/backends", host, ""); code != 200 {
			t.Errorf("GET /backends as %s: %d, want 200", host, code)
		}
	}

	// With a token there's nothing to steal: any name works, the token decides.
	locked := NewHandler(backends, ctrl, Options{Token: "correct-horse-battery-staple"})
	if code := call(locked, "GET", "/backends", "unilb.example.org", "correct-horse-battery-staple"); code != 200 {
		t.Errorf("token + any name: %d, want 200", code)
	}
	if code := call(locked, "GET", "/backends", "evil.example", ""); code != 401 {
		t.Errorf("no token: %d, want 401", code)
	}
}
