package app

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/guy-uy/unilb/internal/config"
)

// reloadRig is a running UniLB with a config file you can rewrite.
type reloadRig struct {
	t      *testing.T
	path   string
	data   string
	runner *Runner
	// A new connection per request: a kept-alive one stays with the server
	// it was opened to (the old config, briefly, after a reload).
	http *http.Client
}

func newReloadRig(t *testing.T, body string) *reloadRig {
	t.Helper()
	r := &reloadRig{t: t, path: filepath.Join(t.TempDir(), "config.yaml"), data: t.TempDir(),
		http: &http.Client{Transport: &http.Transport{DisableKeepAlives: true}, Timeout: 10 * time.Second}}
	r.write(body)
	cfg, err := config.Load(r.path)
	if err != nil {
		t.Fatal(err)
	}
	lb, err := New(cfg, "test")
	if err != nil {
		t.Fatal(err)
	}
	r.runner = NewRunner(context.Background(), lb, func() (*config.Config, error) { return config.Load(r.path) })
	if err := lb.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = r.runner.Shutdown(ctx)
	})
	return r
}

// write saves a config: the common part plus body.
func (r *reloadRig) write(body string) {
	r.t.Helper()
	y := fmt.Sprintf("listen: \"127.0.0.1:0\"\ndata_dir: %q\nadmin: {listen: \"127.0.0.1:0\"}\ncontrol: {mode: \"off\"}\n%s", r.data, body)
	if err := os.WriteFile(r.path, []byte(y), 0o644); err != nil {
		r.t.Fatal(err)
	}
}

// call sends a request for host to the proxy and returns the answer's body.
func (r *reloadRig) call(host string) string {
	r.t.Helper()
	req, _ := http.NewRequest("GET", "http://"+r.runner.App().ProxyAddr()+"/", nil)
	req.Host = host
	resp, err := r.http.Do(req)
	if err != nil {
		r.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return string(b)
}

func TestReload(t *testing.T) {
	a, b := newBackend(t, "a"), newBackend(t, "b")
	r := newReloadRig(t, "backends: [{name: a, url: "+a.srv.URL+"}]\n")
	before := r.runner.App()
	proxyAddr, adminAddr := before.ProxyAddr(), before.AdminAddr()
	if got := r.call("other.lan"); got != "hello from a" {
		t.Fatalf("before: %q", got)
	}

	// A new app on its own name, and HTTPS on: one reload.
	r.write(fmt.Sprintf(`backends: [{name: a, url: %s}]
routes:
  - host: other.lan
    backends: [{name: b, url: %s}]
https: {listen: "127.0.0.1:0", redirect: false} # keep plain HTTP answering, for call()
`, a.srv.URL, b.srv.URL))
	if err := r.runner.Reload(); err != nil {
		t.Fatal(err)
	}
	after := r.runner.App()
	if after == before || after.ProxyAddr() != proxyAddr || after.AdminAddr() != adminAddr {
		t.Errorf("the ports must stay the same: %s %s, was %s %s", after.ProxyAddr(), after.AdminAddr(), proxyAddr, adminAddr)
	}
	for range 20 { // every new connection, from the moment Reload returns
		if got := r.call("other.lan"); got != "hello from b" {
			t.Fatalf("new route: %q", got)
		}
	}
	if got := r.call("x.lan"); got != "hello from a" {
		t.Errorf("catch-all: %q", got)
	}
	if after.HTTPSAddr() == "" {
		t.Error("HTTPS turned on by a reload should be listening")
	}
	// a didn't change: the same backend, with its history.
	if after.Backends[0] != before.Backends[0] || after.Backends[0].Stats.Snapshot().Requests != 2 {
		t.Errorf("unchanged backend a should keep its stats, has %d requests", after.Backends[0].Stats.Snapshot().Requests)
	}
	req, _ := http.NewRequest("GET", "http://"+adminAddr+"/routes", nil)
	req.Host = "localhost"
	resp, err := r.http.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(string(body), "other.lan") {
		t.Errorf("the dashboard API should show the new route: %d %s", resp.StatusCode, body)
	}

	// A broken config is refused: the running one stays.
	r.write("backends: [{name: a, url: not a url}]\n")
	if err := r.runner.Reload(); err == nil || !strings.Contains(err.Error(), "the running one stays") {
		t.Errorf("broken config: %v", err)
	}
	if got := r.call("other.lan"); got != "hello from b" {
		t.Errorf("after a broken reload: %q", got)
	}
}

// A request in flight finishes on the old config, even if its backend is
// gone from the new one.
func TestReloadFinishesRequestsInFlight(t *testing.T) {
	slow, other := newBackend(t, "slow"), newBackend(t, "other")
	slow.delay.Store(int64(500 * time.Millisecond))
	r := newReloadRig(t, "backends: [{name: slow, url: "+slow.srv.URL+"}]\n")
	done := make(chan string, 1)
	go func() { done <- r.call("x") }()
	time.Sleep(150 * time.Millisecond) // the request is now waiting on the slow backend
	r.write("backends: [{name: other, url: " + other.srv.URL + "}]\n")
	if err := r.runner.Reload(); err != nil {
		t.Fatal(err)
	}
	if got := r.call("x"); got != "hello from other" {
		t.Errorf("new requests: %q", got)
	}
	if got := <-done; got != "hello from slow" {
		t.Errorf("the request in flight: %q, want it answered by the old backend", got)
	}
}

// Saving the file is enough; POST /reload works too.
func TestReloadTriggers(t *testing.T) {
	a, b := newBackend(t, "a"), newBackend(t, "b")
	r := newReloadRig(t, "backends: [{name: a, url: "+a.srv.URL+"}]\n")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go r.runner.Watch(ctx, r.path, 30*time.Millisecond)

	time.Sleep(50 * time.Millisecond)
	r.write("backends: [{name: b, url: " + b.srv.URL + "}]\n")
	deadline := time.Now().Add(5 * time.Second)
	for r.call("x") != "hello from b" {
		if time.Now().After(deadline) {
			t.Fatal("the changed file wasn't picked up")
		}
		time.Sleep(20 * time.Millisecond)
	}

	r.write("backends: [{name: a, url: " + a.srv.URL + "}]\n")
	cancel() // only the API from here
	req, _ := http.NewRequest("POST", "http://"+r.runner.App().AdminAddr()+"/reload", nil)
	req.Host = "localhost"
	resp, err := r.http.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 || r.call("x") != "hello from a" {
		t.Errorf("POST /reload: %d, then %q", resp.StatusCode, r.call("x"))
	}
}

// A reload that fails late (here: a certificate file that doesn't exist)
// leaves the running config exactly as it was, weights and locks included.
func TestFailedReloadChangesNothing(t *testing.T) {
	a := newBackend(t, "a")
	r := newReloadRig(t, "backends: [{name: a, url: "+a.srv.URL+", weight: 3}]\n")
	b := r.runner.App().Backends[0]
	b.SetLocked(true)
	r.write(fmt.Sprintf("backends: [{name: a, url: %s, weight: 1}]\nhttps: {listen: \"127.0.0.1:0\", cert_file: %q, key_file: %q}\n",
		a.srv.URL, filepath.Join(r.data, "missing.crt"), filepath.Join(r.data, "missing.key")))
	if err := r.runner.Reload(); err == nil {
		t.Fatal("a missing certificate should refuse the reload")
	}
	if b.Weight() != 3 || !b.Locked() {
		t.Errorf("after a refused reload: weight %d, locked %v; want 3 and locked, as before", b.Weight(), b.Locked())
	}
}
