package proxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/guy-uy/unilb/internal/access"
	"github.com/guy-uy/unilb/internal/balancer"
)

// routedProxy builds one route per spec. Each backend answers with its
// route's name and the path it received, so a test can see both.
func routedProxy(t *testing.T, specs ...Route) http.Handler {
	t.Helper()
	routes := make([]Route, len(specs))
	for i, spec := range specs {
		name := spec.Name
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			io.WriteString(w, name+" "+r.URL.EscapedPath())
		}))
		t.Cleanup(srv.Close)
		u, _ := url.Parse(srv.URL)
		be := balancer.NewBackend(name+"-backend", u, 1)
		spec.Backends = []*balancer.Backend{be}
		spec.Balancer = balancer.NewRoundRobin(spec.Backends)
		routes[i] = spec
	}
	return NewRouter(routes, Options{})
}

func ask(h http.Handler, method, host, target string) (int, string) {
	req := httptest.NewRequest(method, target, nil)
	req.Host = host
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec.Code, strings.TrimSpace(rec.Body.String())
}

func TestRouteMatching(t *testing.T) {
	h := routedProxy(t,
		Route{Name: "default"},
		Route{Name: "photos", Hosts: []string{"photos.home.lan", "photos.lan"}},
		Route{Name: "any-home", Hosts: []string{"*.home.lan"}},
		Route{Name: "deep-wildcard", Hosts: []string{"*.photos.home.lan"}},
		Route{Name: "photos-api", Hosts: []string{"photos.home.lan"}, Path: "/api"},
		Route{Name: "any-v2", Path: "/api/v2"},
	)
	for _, c := range []struct{ host, path, want string }{
		{"photos.home.lan", "/", "photos /"},
		{"PHOTOS.Home.Lan.:8080", "/albums", "photos /albums"}, // case, port and final dot don't matter
		{"photos.lan", "/", "photos /"},                        // a second name for the same app
		{"nas.home.lan", "/", "any-home /"},                    // the wildcard
		{"a.b.home.lan", "/", "any-home /"},                    // several labels deep
		{"x.photos.home.lan", "/", "deep-wildcard /"},          // the longer wildcard wins
		{"home.lan", "/", "default /"},                         // *.home.lan doesn't match home.lan itself
		{"photos.home.lan", "/api/users", "photos-api /api/users"},
		{"photos.home.lan", "/api", "photos-api /api"},
		{"photos.home.lan", "/apix", "photos /apix"},                   // a prefix is whole segments
		{"photos.home.lan", "//api/users", "photos-api //api/users"},   // doubled slashes can't dodge a route
		{"photos.home.lan", "/api/v2/x", "photos-api /api/v2/x"},       // an exact host beats a longer path on any host
		{"photos.home.lan", "/API/users", "photos-api /API/users"},     // case-insensitive servers read it as /api
		{"photos.home.lan", "/api;x/users", "photos-api /api;x/users"}, // Java servers read it as /api/users
		{"other.example", "/api/v2/x", "any-v2 /api/v2/x"},
		{"other.example", "/", "default /"},
		{"10.0.0.5", "/", "default /"},
	} {
		if code, body := ask(h, "GET", c.host, c.path); code != 200 || body != c.want {
			t.Errorf("%s%s: %d %q, want %q", c.host, c.path, code, body, c.want)
		}
	}
}

func TestNoRouteIs404(t *testing.T) {
	h := routedProxy(t, Route{Name: "photos", Hosts: []string{"photos.home.lan"}})
	if code, _ := ask(h, "GET", "unknown.example", "/"); code != http.StatusNotFound {
		t.Errorf("no matching route: %d, want 404", code)
	}
}

func TestStripPrefix(t *testing.T) {
	h := routedProxy(t, Route{Name: "api", Path: "/api", StripPrefix: true})
	for path, want := range map[string]string{
		"/api":                 "api /",
		"/api/":                "api /",
		"/api/users?x=1":       "api /users",
		"/api/files/a%2Fb.txt": "api /files/a%2Fb.txt", // encoded slashes survive
		"/API/users":           "api /users",           // matched whatever the case, so stripped too
	} {
		if code, body := ask(h, "GET", "x", path); code != 200 || body != want {
			t.Errorf("%s: %d %q, want %q", path, code, body, want)
		}
	}
}

// "/public/../admin" must not be matched as /public and then read as /admin
// by the app: that would let a request slip past a route's rules.
func TestDotSegmentsAreRefused(t *testing.T) {
	h := routedProxy(t, Route{Name: "public"}, Route{Name: "admin", Path: "/admin"})
	req := httptest.NewRequest("GET", "/", nil)
	for _, p := range []string{"/public/../admin/x", "/public/%2e%2e/admin/x", "/./admin/x"} {
		req.URL.Path, req.URL.RawPath = mustUnescape(p), ""
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusMovedPermanently || rec.Header().Get("Location") != "/admin/x" {
			t.Errorf("GET %s: %d to %q, want 301 to /admin/x", p, rec.Code, rec.Header().Get("Location"))
		}
	}
	if code, _ := ask(h, "POST", "x", "/public/../admin"); code != http.StatusBadRequest {
		t.Errorf("POST with ..: %d, want 400", code)
	}
}

func mustUnescape(p string) string {
	s, err := url.PathUnescape(p)
	if err != nil {
		panic(err)
	}
	return s
}

// A protected route checks the visitor before anything reaches the app,
// and the app never sees the password, which was meant for UniLB.
func TestRouteAccess(t *testing.T) {
	var sawAuth []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawAuth = append(sawAuth, r.Header.Get("Authorization"))
	}))
	defer srv.Close()
	u, _ := url.Parse(srv.URL)
	be := balancer.NewBackend("photos", u, 1)
	hash, err := access.HashPassword("s3cret")
	if err != nil {
		t.Fatal(err)
	}
	policy, err := access.NewPolicy("photos", []string{"lan"}, map[string]string{"guy": hash})
	if err != nil {
		t.Fatal(err)
	}
	h := NewRouter([]Route{{Name: "photos", Access: policy, Backends: []*balancer.Backend{be}, Balancer: balancer.NewRoundRobin([]*balancer.Backend{be})}}, Options{})

	send := func(ip, user, password string) int {
		req := httptest.NewRequest("GET", "/", nil)
		req.RemoteAddr = ip + ":50000"
		if user != "" {
			req.SetBasicAuth(user, password)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}
	if code := send("203.0.113.9", "guy", "s3cret"); code != http.StatusForbidden {
		t.Errorf("from outside: %d, want 403", code)
	}
	if code := send("192.168.1.5", "", ""); code != http.StatusUnauthorized {
		t.Errorf("no password: %d, want 401", code)
	}
	if code := send("192.168.1.5", "guy", "s3cret"); code != http.StatusOK {
		t.Errorf("right password: %d, want 200", code)
	}
	if len(sawAuth) != 1 || sawAuth[0] != "" {
		t.Errorf("the app got %d requests, Authorization %q: want 1 without the password", len(sawAuth), sawAuth)
	}
}

// A config reload builds a new Handler: the counters of the routes that
// stay go on from where they were.
func TestCarryCounts(t *testing.T) {
	old := NewRouter([]Route{{Name: "a"}, {Name: "gone"}}, Options{})
	old.answers[old.routes[0]][1].Add(7)
	old.unrouted.Add(3)

	next := NewRouter([]Route{{Name: "new"}, {Name: "a"}}, Options{})
	next.CarryCounts(old)
	got := next.Answers()
	if got[0].ByClass[1] != 0 || got[1].ByClass[1] != 7 || next.Unrouted() != 3 {
		t.Errorf("answers = %+v, unrouted = %d, want 7 on route a and 3", got, next.Unrouted())
	}
}
