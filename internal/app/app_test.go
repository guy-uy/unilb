package app

// End-to-end tests: the REAL load balancer (real ports, real HTTP backends),
// put through the situations that break load balancers in production.

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"crypto/tls"
	"crypto/x509"
	"github.com/guy-uy/unilb/internal/balancer"
	"github.com/guy-uy/unilb/internal/config"
	"regexp"
)

// ---------- helpers ----------

// backend is a fake server that counts its requests.
type backend struct {
	name  string
	srv   *httptest.Server
	hits  atomic.Int64
	delay atomic.Int64 // nanoseconds to wait before answering
}

func newBackend(t *testing.T, name string) *backend {
	t.Helper()
	b := &backend{name: name}
	b.srv = httptest.NewServer(b.handler())
	t.Cleanup(b.srv.Close)
	return b
}

func (b *backend) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		b.hits.Add(1)
		if d := time.Duration(b.delay.Load()); d > 0 {
			select {
			case <-time.After(d):
			case <-r.Context().Done():
				return
			}
		}
		w.Header().Set("X-Forwarded-For-Seen", r.Header.Get("X-Forwarded-For"))
		fmt.Fprintf(w, "hello from %s", b.name)
	})
	return mux
}

// restart brings a closed backend back on the same address.
func (b *backend) restart(t *testing.T) {
	t.Helper()
	addr := b.srv.Listener.Addr().String()
	var ln net.Listener
	var err error
	for range 50 { // the OS may need a moment to release the port
		if ln, err = net.Listen("tcp", addr); err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err != nil {
		t.Fatalf("restart %s: %v", b.name, err)
	}
	b.srv = httptest.NewUnstartedServer(b.handler())
	b.srv.Listener.Close()
	b.srv.Listener = ln
	b.srv.Start()
	t.Cleanup(b.srv.Close)
}

type lbOptions struct {
	algorithm string
	weights   []int
	extra     string // more YAML appended to the config
}

// startLB writes a config for these backends and starts a real load balancer.
func startLB(t *testing.T, opts lbOptions, backends ...*backend) *App {
	t.Helper()
	var y strings.Builder
	fmt.Fprintf(&y, "listen: \"127.0.0.1:0\"\nalgorithm: %s\nbackends:\n", cmpOr(opts.algorithm, "round_robin"))
	for i, b := range backends {
		fmt.Fprintf(&y, "  - name: %s\n    url: %s\n", b.name, b.srv.URL)
		if i < len(opts.weights) {
			fmt.Fprintf(&y, "    weight: %d\n", opts.weights[i])
		}
	}
	// Quick, but with slack: a busy CI machine can pause for 50 ms, and one
	// slow answer must not take a backend out in the middle of a test.
	y.WriteString(`health_check:
  interval: 200ms
  timeout: 190ms
  unhealthy_threshold: 2
  healthy_threshold: 1
admin:
  listen: "127.0.0.1:0"
`)
	y.WriteString(opts.extra)
	if !strings.Contains(opts.extra, "data_dir:") {
		fmt.Fprintf(&y, "data_dir: %q\n", t.TempDir()) // never the real user folder
	}
	if !strings.Contains(opts.extra, "control:") {
		y.WriteString("control:\n  mode: \"off\"\n")
	}

	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(y.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatalf("config: %v\n%s", err, y.String())
	}
	a, err := New(cfg, "test")
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = a.Shutdown(ctx)
	})
	return a
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

var client = &http.Client{Timeout: 10 * time.Second}

func get(t *testing.T, url string) (int, string, http.Header) {
	t.Helper()
	resp, err := client.Get(url)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(body), resp.Header
}

// eventually retries check until it passes or the time is up.
func eventually(t *testing.T, within time.Duration, what string, check func() bool) {
	t.Helper()
	deadline := time.Now().Add(within)
	for time.Now().Before(deadline) {
		if check() {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for: %s", what)
}

// ---------- traffic ----------

func TestWeightsAndHeaders(t *testing.T) {
	a, b, c := newBackend(t, "a"), newBackend(t, "b"), newBackend(t, "c")
	lb := startLB(t, lbOptions{algorithm: "weighted_round_robin", weights: []int{3, 1, 1}}, a, b, c)

	for range 50 {
		code, body, h := get(t, "http://"+lb.ProxyAddr()+"/")
		if code != 200 || !strings.HasPrefix(body, "hello from") {
			t.Fatalf("got %d %q", code, body)
		}
		if h.Get("X-Served-By") == "" {
			t.Fatal("missing X-Served-By")
		}
		if h.Get("X-Forwarded-For-Seen") == "" {
			t.Fatal("backend didn't receive X-Forwarded-For")
		}
	}
	if a.hits.Load() != 30 || b.hits.Load() != 10 || c.hits.Load() != 10 {
		t.Errorf("hits = %d/%d/%d, want 30/10/10 for weights 3/1/1", a.hits.Load(), b.hits.Load(), c.hits.Load())
	}
}

func TestDrainWithWeightZero(t *testing.T) {
	a, b := newBackend(t, "a"), newBackend(t, "b")
	lb := startLB(t, lbOptions{algorithm: "weighted_round_robin"}, a, b)

	req, _ := http.NewRequest("PUT", "http://"+lb.AdminAddr()+"/backends/b/weight", strings.NewReader(`{"weight": 0}`))
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("drain: status %d", resp.StatusCode)
	}
	for range 20 {
		get(t, "http://"+lb.ProxyAddr()+"/")
	}
	if b.hits.Load() != 0 || a.hits.Load() != 20 {
		t.Errorf("hits a=%d b=%d, want all on a after draining b", a.hits.Load(), b.hits.Load())
	}
}

// ---------- failures ----------

func TestBackendDiesAndComesBack(t *testing.T) {
	a, b := newBackend(t, "a"), newBackend(t, "b")
	lb := startLB(t, lbOptions{}, a, b)
	url := "http://" + lb.ProxyAddr() + "/"
	ready := func() int { code, _, _ := get(t, "http://"+lb.AdminAddr()+"/readyz"); return code }

	// One backend dies: users must not notice (GETs are retried on the other).
	b.srv.Close()
	for i := range 20 {
		if code, _, _ := get(t, url); code != 200 {
			t.Fatalf("request %d after b died: %d", i, code)
		}
	}
	eventually(t, 2*time.Second, "b marked down", func() bool { return !lb.Backends[1].Healthy() })
	if ready() != 200 {
		t.Error("readyz should stay 200 while one backend is alive")
	}

	// Both die: a clear error, never a hang, and readiness fails.
	a.srv.Close()
	if code, _, _ := get(t, url); code != http.StatusBadGateway && code != http.StatusServiceUnavailable {
		t.Errorf("all backends dead: status %d, want 502 or 503", code)
	}
	eventually(t, 2*time.Second, "readyz 503", func() bool { return ready() == 503 })

	// A backend comes back: traffic and readiness recover on their own.
	b.restart(t)
	eventually(t, 3*time.Second, "b back up", func() bool { return lb.Backends[1].Healthy() })
	if code, body, _ := get(t, url); code != 200 || body != "hello from b" {
		t.Errorf("after recovery: %d %q", code, body)
	}
	if ready() != 200 {
		t.Error("readyz should recover")
	}
}

// A POST that fails must NOT be sent to a second backend: it may already
// have done its work (charged a card) before the connection broke.
func TestFailedPostIsNotRetried(t *testing.T) {
	var secondSaw atomic.Int64
	crash := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			return
		}
		conn, _, _ := w.(http.Hijacker).Hijack()
		conn.Close() // the backend "crashes" mid-request
	}))
	defer crash.Close()
	ok := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			secondSaw.Add(1)
		}
	}))
	defer ok.Close()
	crashB := &backend{name: "crash", srv: crash}
	okB := &backend{name: "ok", srv: ok}
	lb := startLB(t, lbOptions{extra: "proxy:\n  max_attempts: 3\n"}, crashB, okB)

	resp, err := client.Post("http://"+lb.ProxyAddr()+"/pay", "application/json", strings.NewReader(`{"amount": 10}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway {
		t.Errorf("status %d, want 502", resp.StatusCode)
	}
	if secondSaw.Load() != 0 {
		t.Error("the POST was retried on another backend: it could run twice")
	}
}

func TestServerErrorsShowInStats(t *testing.T) {
	broken := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			return
		}
		http.Error(w, "boom", 500)
	}))
	defer broken.Close()
	lb := startLB(t, lbOptions{}, &backend{name: "broken", srv: broken})
	for range 5 {
		if code, _, _ := get(t, "http://"+lb.ProxyAddr()+"/"); code != 500 {
			t.Fatalf("status %d, want the backend's 500 passed through", code)
		}
	}
	if s := lb.Backends[0].Stats.Snapshot(); s.Failures != 5 {
		t.Errorf("failures = %d, want 5 (5xx answers count as failures)", s.Failures)
	}
}

// ---------- bodies, streaming, slow clients ----------

func TestLargeBodyStreamsThrough(t *testing.T) {
	echo := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(w, r.Body)
	}))
	defer echo.Close()
	lb := startLB(t, lbOptions{}, &backend{name: "echo", srv: echo})

	body := bytes.Repeat([]byte("0123456789abcdef"), 2<<20) // 32 MB
	resp, err := client.Post("http://"+lb.ProxyAddr()+"/upload", "application/octet-stream", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	got, _ := io.ReadAll(resp.Body)
	if sha256.Sum256(got) != sha256.Sum256(body) {
		t.Errorf("body changed on the way: sent %d bytes, got %d", len(body), len(got))
	}
}

// Server-sent events (how AI chat apps stream tokens) must arrive as they're
// produced, not all at once at the end.
func TestStreamingIsNotBuffered(t *testing.T) {
	release := make(chan struct{})
	sse := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: first\n\n")
		w.(http.Flusher).Flush()
		<-release // the second event only comes after the client saw the first
		fmt.Fprint(w, "data: second\n\n")
	}))
	defer sse.Close()
	defer close(release)
	lb := startLB(t, lbOptions{}, &backend{name: "sse", srv: sse})

	resp, err := client.Get("http://" + lb.ProxyAddr() + "/stream") //nolint:bodyclose // closed by the defer below, via body
	if err != nil {
		t.Fatal(err)
	}
	body := resp.Body
	defer body.Close()
	line := make(chan string, 1)
	go func() {
		s, _ := bufio.NewReader(body).ReadString('\n')
		line <- s
	}()
	select {
	case s := <-line:
		if s != "data: first\n" {
			t.Errorf("first line = %q", s)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the first event was held back: the proxy buffers streams")
	}
}

// A client that gives up must not leave a request "in flight" forever.
func TestClientGivesUp(t *testing.T) {
	slow := newBackend(t, "slow")
	slow.delay.Store(int64(5 * time.Second))
	lb := startLB(t, lbOptions{}, slow)

	impatient := &http.Client{Timeout: 100 * time.Millisecond}
	resp, err := impatient.Get("http://" + lb.ProxyAddr() + "/")
	if err == nil {
		resp.Body.Close()
		t.Fatal("expected a client timeout")
	}
	eventually(t, 2*time.Second, "in-flight back to 0", func() bool { return lb.Backends[0].Stats.InFlight() == 0 })
	if lb.Backends[0].Healthy() == false {
		t.Error("a client giving up is not the backend's fault")
	}
}

// ---------- lifecycle ----------

func TestGracefulShutdownFinishesRequests(t *testing.T) {
	slow := newBackend(t, "slow")
	slow.delay.Store(int64(400 * time.Millisecond))
	lb := startLB(t, lbOptions{}, slow)

	result := make(chan int, 1)
	go func() {
		resp, err := client.Get("http://" + lb.ProxyAddr() + "/")
		if err != nil {
			result <- 0
			return
		}
		resp.Body.Close()
		result <- resp.StatusCode
	}()
	eventually(t, 2*time.Second, "request in flight", func() bool { return slow.hits.Load() == 1 })

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := lb.Shutdown(ctx); err != nil {
		t.Fatalf("shutdown: %v", err)
	}
	if code := <-result; code != 200 {
		t.Errorf("request in flight during shutdown got %d, want 200", code)
	}
	if _, err := net.DialTimeout("tcp", lb.ProxyAddr(), 200*time.Millisecond); err == nil {
		t.Error("still accepting connections after shutdown")
	}
}

func TestPortAlreadyInUse(t *testing.T) {
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer taken.Close()

	b := newBackend(t, "a")
	path := filepath.Join(t.TempDir(), "c.yaml")
	y := fmt.Sprintf("listen: %q\ndata_dir: %q\nbackends:\n  - name: a\n    url: %s\n", taken.Addr().String(), t.TempDir(), b.srv.URL)
	if err := os.WriteFile(path, []byte(y), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	a, err := New(cfg, "test")
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Start(context.Background()); err == nil || !strings.Contains(err.Error(), "load balancer port") {
		t.Errorf("err = %v, want a clear 'port in use' error instead of a crash", err)
	}
}

// ---------- control plane ----------

func TestAutoModeTurnsDownSlowBackend(t *testing.T) {
	fast, slow := newBackend(t, "fast"), newBackend(t, "slow")
	slow.delay.Store(int64(40 * time.Millisecond))
	lb := startLB(t, lbOptions{extra: `control:
  mode: auto
  interval: 200ms
  cooldown: 1s
  rules:
    min_samples: 3
`}, fast, slow)

	stop := make(chan struct{})
	defer close(stop)
	go func() { // steady traffic
		for {
			select {
			case <-stop:
				return
			default:
				if resp, err := client.Get("http://" + lb.ProxyAddr() + "/"); err == nil {
					resp.Body.Close()
				}
			}
		}
	}()
	eventually(t, 5*time.Second, "slow backend turned down", func() bool { return lb.Backends[1].Scale() < 100 })
	if lb.Backends[0].Scale() != 100 {
		t.Error("the fast backend should keep full traffic")
	}
}

// With the AI unreachable, the rules take over and traffic never suffers.
func TestModelDownFallsBackToRules(t *testing.T) {
	fast, slow := newBackend(t, "fast"), newBackend(t, "slow")
	slow.delay.Store(int64(40 * time.Millisecond))
	lb := startLB(t, lbOptions{extra: `control:
  mode: auto
  interval: 300ms
  cooldown: 1s
  advisor: ollama
  ollama:
    url: http://127.0.0.1:1
    timeout: 100ms
    fallback: rules
  rules:
    min_samples: 3
`}, fast, slow)

	stop := make(chan struct{})
	defer close(stop)
	go func() {
		for {
			select {
			case <-stop:
				return
			default:
				if resp, err := client.Get("http://" + lb.ProxyAddr() + "/"); err == nil {
					resp.Body.Close()
				}
			}
		}
	}()
	eventually(t, 5*time.Second, "rules took over", func() bool {
		h := lb.Control.Status().History
		return len(h) > 0 && h[0].Advisor == "rules"
	})
}

// ---------- admin API ----------

func TestAdminTokenEndToEnd(t *testing.T) {
	t.Setenv(config.TokenEnv, "e2e-secret-token-0123456789")
	lb := startLB(t, lbOptions{}, newBackend(t, "a"))
	admin := "http://" + lb.AdminAddr()

	if code, _, _ := get(t, admin+"/healthz"); code != 200 {
		t.Errorf("healthz needs no token, got %d", code)
	}
	if code, _, _ := get(t, admin+"/backends"); code != 401 {
		t.Errorf("no token: %d, want 401", code)
	}
	req, _ := http.NewRequest("GET", admin+"/backends", nil)
	req.Header.Set("Authorization", "Bearer e2e-secret-token-0123456789")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var list []map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&list); err != nil || resp.StatusCode != 200 || len(list) != 1 {
		t.Errorf("with token: %d, %v, %v", resp.StatusCode, err, list)
	}
}

// Many clients at once while a human changes settings: no errors, no races
// (CI runs this with the race detector).
func TestConcurrentTrafficAndAdminChanges(t *testing.T) {
	a, b, c := newBackend(t, "a"), newBackend(t, "b"), newBackend(t, "c")
	lb := startLB(t, lbOptions{algorithm: "least_connections"}, a, b, c)

	var wg sync.WaitGroup
	var failed atomic.Int64
	for range 30 {
		wg.Go(func() {
			for range 20 {
				resp, err := client.Get("http://" + lb.ProxyAddr() + "/")
				if err != nil || resp.StatusCode != 200 {
					failed.Add(1)
				}
				if resp != nil {
					resp.Body.Close()
				}
			}
		})
	}
	wg.Go(func() { // meanwhile, someone keeps changing weights and locks
		for i := range 40 {
			body := fmt.Sprintf(`{"weight": %d}`, i%3+1)
			req, _ := http.NewRequest("PUT", "http://"+lb.AdminAddr()+"/backends/b/weight", strings.NewReader(body))
			if resp, err := client.Do(req); err == nil {
				resp.Body.Close()
			}
			lock := fmt.Sprintf(`{"locked": %v}`, i%2 == 0)
			req, _ = http.NewRequest("PUT", "http://"+lb.AdminAddr()+"/backends/c/lock", strings.NewReader(lock))
			if resp, err := client.Do(req); err == nil {
				resp.Body.Close()
			}
		}
	})
	wg.Wait()
	if failed.Load() != 0 {
		t.Errorf("%d of 600 requests failed", failed.Load())
	}
	if total := a.hits.Load() + b.hits.Load() + c.hits.Load(); total != 600 {
		t.Errorf("backends saw %d requests, want 600", total)
	}
}

// ---------- routing ----------

// One address per app: each name reaches its own backend, anything else the
// catch-all; health checks use each route's own page.
func TestRoutesEndToEnd(t *testing.T) {
	photos, nas, other := newBackend(t, "photos"), newBackend(t, "nas"), newBackend(t, "other")
	extra := fmt.Sprintf(`routes:
  - host: photos.home.lan
    backends: [{name: photos, url: %s}]
  - host: "*.nas.lan"
    path: /files
    strip_prefix: true
    health_path: /health
    backends: [{name: nas, url: %s}]
`, photos.srv.URL, nas.srv.URL)
	lb := startLB(t, lbOptions{extra: extra}, other)

	call := func(host, path string) string {
		req, _ := http.NewRequest("GET", "http://"+lb.ProxyAddr()+path, nil)
		req.Host = host
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		return string(body)
	}
	for _, c := range []struct{ host, path, want string }{
		{"photos.home.lan", "/albums", "hello from photos"},
		{"box.nas.lan:8080", "/files/report.pdf", "hello from nas"},
		{"box.nas.lan", "/", "hello from other"}, // right host, wrong path: the catch-all
		{"unknown.example", "/", "hello from other"},
	} {
		if got := call(c.host, c.path); got != c.want {
			t.Errorf("%s%s: %q, want %q", c.host, c.path, got, c.want)
		}
	}

	// Each route has one backend, so each gets 100% of ITS route's traffic.
	var list []struct {
		Name  string  `json:"name"`
		Route string  `json:"route"`
		Share float64 `json:"share_percent"`
	}
	resp, err := client.Get("http://" + lb.AdminAddr() + "/backends")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.NewDecoder(resp.Body).Decode(&list); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	routes := map[string]string{}
	for _, b := range list {
		routes[b.Name] = b.Route
		if b.Share != 100 {
			t.Errorf("%s: share %.0f%%, want 100%% of its route", b.Name, b.Share)
		}
	}
	if routes["photos"] != "photos.home.lan" || routes["nas"] != "*.nas.lan/files" || routes["other"] != "" {
		t.Errorf("routes = %v", routes)
	}
	code, body, _ := get(t, "http://"+lb.AdminAddr()+"/routes")
	if code != 200 || !strings.Contains(body, `"*.nas.lan"`) || !strings.Contains(body, `"strip_prefix": true`) {
		t.Errorf("GET /routes: %d %s", code, body)
	}
}

// ---------- HTTPS ----------

// HTTPS with the local CA: a device that trusts the CA gets a valid
// certificate for each app's name, over HTTP/2; plain HTTP visitors are
// sent to HTTPS, except for the CA download itself.
func TestHTTPSEndToEnd(t *testing.T) {
	var sawProto atomic.Value
	photos := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawProto.Store(r.Header.Get("X-Forwarded-Proto"))
		io.WriteString(w, "photos")
	}))
	defer photos.Close()
	routes := fmt.Sprintf(`
routes:
  - host: photos.home.lan
    backends: [{name: photos, url: %s}]
`, photos.URL)
	https := fmt.Sprintf("data_dir: %q\nhttps:\n  listen: \"127.0.0.1:0\"\n", t.TempDir())
	lb := startLB(t, lbOptions{extra: https + routes}, newBackend(t, "other"))
	if lb.CA == nil || lb.HTTPSAddr() == "" {
		t.Fatal("HTTPS with the local CA should be on")
	}

	// A device that installed the CA.
	pool := x509.NewCertPool()
	pool.AddCert(lb.CA.Cert)
	device := &http.Client{Transport: &http.Transport{
		TLSClientConfig:   &tls.Config{RootCAs: pool},
		ForceAttemptHTTP2: true,
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, lb.HTTPSAddr()) // as if DNS pointed here
		},
	}}
	resp, err := device.Get("https://photos.home.lan/albums")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(body) != "photos" || resp.ProtoMajor != 2 || sawProto.Load() != "https" {
		t.Errorf("https://photos.home.lan: %q over %s, app saw X-Forwarded-Proto %v", body, resp.Proto, sawProto.Load())
	}
	if resp, err := device.Get("https://bank.example/"); err == nil {
		resp.Body.Close()
		t.Error("the CA signed a public name nobody listed")
	}
	_, port, _ := net.SplitHostPort(lb.HTTPSAddr())
	if resp, err := (&http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool}}}).Get("https://127.0.0.1:" + port + "/"); err != nil {
		t.Errorf("by IP address: %v", err)
	} else {
		resp.Body.Close()
	}

	// Plain HTTP: sent on to HTTPS, with the same path and query.
	noFollow := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	req, _ := http.NewRequest("POST", "http://"+lb.ProxyAddr()+"/albums?sort=new", nil)
	req.Host = "photos.home.lan"
	resp, err = noFollow.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if want := "https://photos.home.lan:" + port + "/albums?sort=new"; resp.StatusCode != http.StatusTemporaryRedirect || resp.Header.Get("Location") != want {
		t.Errorf("plain HTTP: %d to %q, want 307 to %q", resp.StatusCode, resp.Header.Get("Location"), want)
	}
	code, crt, _ := get(t, "http://"+lb.ProxyAddr()+"/unilb-ca.crt")
	if code != 200 || crt != string(lb.CA.CertPEM()) {
		t.Errorf("CA download over plain HTTP: %d", code)
	}
}

// With redirect off, plain HTTP keeps serving the apps.
func TestHTTPSWithoutRedirect(t *testing.T) {
	extra := fmt.Sprintf("data_dir: %q\nhttps:\n  listen: \"127.0.0.1:0\"\n  redirect: false\n", t.TempDir())
	lb := startLB(t, lbOptions{extra: extra}, newBackend(t, "web"))
	if code, body, _ := get(t, "http://"+lb.ProxyAddr()+"/"); code != 200 || body != "hello from web" {
		t.Errorf("plain HTTP with redirect off: %d %q", code, body)
	}
}

// ---------- metrics ----------

func TestMetrics(t *testing.T) {
	a := newBackend(t, "a")
	lb := startLB(t, lbOptions{extra: `routes:
  - host: other.lan
    backends: [{name: o, url: http://127.0.0.1:1}]
`}, a)
	for range 3 {
		if code, _, _ := get(t, "http://"+lb.ProxyAddr()+"/"); code != 200 {
			t.Fatal(code)
		}
	}
	code, body, hdr := get(t, "http://"+lb.AdminAddr()+"/metrics")
	if code != 200 || !strings.HasPrefix(hdr.Get("Content-Type"), "text/plain; version=0.0.4") {
		t.Fatalf("GET /metrics: %d %s", code, hdr.Get("Content-Type"))
	}
	for _, want := range []string{
		`unilb_build_info{version="test"} 1`,
		`unilb_backend_requests_total{route="",backend="a"} 3`,
		`unilb_backend_up{route="",backend="a"} 1`,
		`unilb_backend_share_ratio{route="",backend="a"} 1`,
		`unilb_backend_weight{route="other.lan",backend="o"} 1`,
		`unilb_backend_latency_seconds_count{route="",backend="a"} 3`,
		`unilb_backend_latency_seconds_bucket{route="",backend="a",le="+Inf"} 3`,
		`unilb_responses_total{route="",code="2xx"} 3`,
		`unilb_ai_mode{mode="off"} 1`,
		"# TYPE unilb_backend_latency_seconds histogram",
	} {
		if !strings.Contains(body, want+"\n") && !strings.Contains(body, want) {
			t.Errorf("missing %q", want)
		}
	}
	// Every line is a comment or "name{labels} value", as Prometheus parses it.
	line := regexp.MustCompile(`^[a-zA-Z_:][a-zA-Z0-9_:]*(\{([a-zA-Z_][a-zA-Z0-9_]*="([^"\\]|\\.)*",?)*\})? [-+0-9.eEInfNa]+$`)
	for _, l := range strings.Split(strings.TrimSpace(body), "\n") {
		if !strings.HasPrefix(l, "# ") && !line.MatchString(l) {
			t.Errorf("not a valid line: %q", l)
		}
	}
}

// ---------- saved settings ----------

// Changes made on the dashboard survive a restart, unless the config file
// was edited since: then the file wins.
func TestSettingsSurviveRestart(t *testing.T) {
	a, b := newBackend(t, "a"), newBackend(t, "b")
	dir, data := t.TempDir(), t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	writeConfig := func(weightA int) {
		y := fmt.Sprintf(`listen: "127.0.0.1:0"
data_dir: %q
admin: {listen: "127.0.0.1:0"}
control: {mode: "off"}
backends:
  - {name: a, url: %s, weight: %d}
  - {name: b, url: %s}
`, data, a.srv.URL, weightA, b.srv.URL)
		if err := os.WriteFile(path, []byte(y), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	start := func() *App {
		cfg, err := config.Load(path)
		if err != nil {
			t.Fatal(err)
		}
		lb, err := New(cfg, "test")
		if err != nil {
			t.Fatal(err)
		}
		if err := lb.Start(context.Background()); err != nil {
			t.Fatal(err)
		}
		return lb
	}
	stop := func(lb *App) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = lb.Shutdown(ctx)
	}
	put := func(lb *App, path, body string) {
		req, _ := http.NewRequest("PUT", "http://"+lb.AdminAddr()+path, strings.NewReader(body))
		req.Host = "localhost"
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Fatalf("PUT %s: %d", path, resp.StatusCode)
		}
	}
	byName := func(lb *App) map[string]*balancer.Backend {
		m := map[string]*balancer.Backend{}
		for _, be := range lb.Backends {
			m[be.Name] = be
		}
		return m
	}

	writeConfig(1)
	lb := start()
	put(lb, "/backends/a/weight", `{"weight": 5}`)
	put(lb, "/backends/b/lock", `{"locked": true}`)
	put(lb, "/control/mode", `{"mode": "auto"}`)
	put(lb, "/control/policy", `{"policy": "keep b low at night"}`)
	stop(lb)

	lb = start()
	be := byName(lb)
	if st := lb.Control.Status(); be["a"].Weight() != 5 || !be["b"].Locked() || st.Mode != "auto" || st.Policy != "keep b low at night" {
		t.Errorf("after restart: weight %d, locked %v, mode %s, policy %q", be["a"].Weight(), be["b"].Locked(), st.Mode, st.Policy)
	}
	// Back to the file's value: nothing left to remember for it.
	put(lb, "/backends/b/lock", `{"locked": false}`)
	stop(lb)
	saved, _ := os.ReadFile(filepath.Join(data, "state.json"))
	if strings.Contains(string(saved), `"locked"`) {
		t.Errorf("an unlock back to the default should be forgotten:\n%s", saved)
	}

	// You edit the file: your new weight wins over the dashboard's 5.
	writeConfig(2)
	lb = start()
	defer stop(lb)
	if w := byName(lb)["a"].Weight(); w != 2 {
		t.Errorf("after editing the file: weight %d, want the file's 2", w)
	}
	if lb.Control.Status().Mode != "auto" {
		t.Error("the mode wasn't touched in the file: it should still be restored")
	}
}
