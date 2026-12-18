package admin

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"universal-lb/internal/balancer"
)

func setup() ([]*balancer.Backend, http.Handler) {
	u, _ := url.Parse("http://localhost:9001")
	backends := []*balancer.Backend{balancer.NewBackend("server-1", u, 3)}
	return backends, NewHandler(backends)
}

func do(h http.Handler, method, path, body string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(method, path, strings.NewReader(body)))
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
