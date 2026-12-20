package proxy

// Regression tests for the weaknesses found by attacking UniLB (December
// 2026). Each test replays the attack, then checks that normal use still works.

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/guy-uy/unilb/internal/balancer"
)

// rig is one backend behind a real UniLB proxy, on real ports.
type rig struct {
	url      string // the proxy
	be       *balancer.Backend
	h        *Handler
	reported atomic.Int64 // passive health reports ("this backend is failing")
	conns    atomic.Int64 // connections the backend accepted
}

func newRig(t *testing.T, opts Options, backend http.HandlerFunc) *rig {
	t.Helper()
	r := &rig{}
	srv := httptest.NewUnstartedServer(backend)
	srv.Config.ConnState = func(_ net.Conn, s http.ConnState) {
		if s == http.StateNew {
			r.conns.Add(1)
		}
	}
	srv.Start()
	t.Cleanup(srv.Close)
	u, _ := url.Parse(srv.URL)
	r.be = balancer.NewBackend("be", u, 1)
	opts.OnFailure = func(*balancer.Backend) { r.reported.Add(1) }
	backends := []*balancer.Backend{r.be}
	r.h = New(balancer.NewRoundRobin(backends), backends, opts)
	lb := httptest.NewServer(r.h)
	t.Cleanup(lb.Close)
	r.url = lb.URL
	return r
}

func (r *rig) addr() string { return strings.TrimPrefix(r.url, "http://") }

// wait until nothing is in flight, then check the backend's record.
func (r *rig) expect(t *testing.T, failures int64, reported int64) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for r.be.Stats.InFlight() != 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if s := r.be.Stats.Snapshot(); s.InFlight != 0 || s.Failures != failures || r.reported.Load() != reported {
		t.Errorf("in flight %d, failures %d, health reports %d; want 0, %d, %d",
			s.InFlight, s.Failures, r.reported.Load(), failures, reported)
	}
}

// send writes a raw HTTP request and returns the status line of the answer.
func send(t *testing.T, addr, raw string) string {
	t.Helper()
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_, _ = io.WriteString(c, raw)
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	line, _ := bufio.NewReader(c).ReadString('\n')
	return strings.TrimSpace(line)
}

// drain reads and closes an answer, so its connection can be reused.
func drain(resp *http.Response) {
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
}

func echoBody(w http.ResponseWriter, r *http.Request) {
	n, err := io.Copy(io.Discard, r.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	fmt.Fprintf(w, "got %d bytes", n)
}

// Weakness 1: a few broken uploads got healthy backends marked down.
func TestBrokenUploadIsTheClientsFault(t *testing.T) {
	r := newRig(t, Options{}, echoBody)
	for range 5 {
		got := send(t, r.addr(), "POST / HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: chunked\r\n\r\nZZZ\r\n")
		if !strings.Contains(got, "400") {
			t.Fatalf("broken upload answered %q, want 400", got)
		}
	}
	r.expect(t, 0, 0)
}

// Weakness 3: a frozen backend held visitors forever.
func TestFrozenBackendTimesOut(t *testing.T) {
	r := newRig(t, Options{ResponseTimeout: 200 * time.Millisecond}, func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	})
	start := time.Now()
	resp, err := http.Get(r.url)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway || time.Since(start) > 2*time.Second {
		t.Errorf("got %d after %v, want 502 within 2s", resp.StatusCode, time.Since(start))
	}
	r.expect(t, 1, 1) // a frozen backend IS the backend's fault
}

// Weakness 3: an upload trickling at 1 byte per second was kept open forever.
func TestStalledUploadIsCut(t *testing.T) {
	r := newRig(t, Options{ClientTimeout: 300 * time.Millisecond}, echoBody)
	start := time.Now()
	got := send(t, r.addr(), "POST / HTTP/1.1\r\nHost: x\r\nContent-Length: 1000\r\n\r\nonly a little")
	if !strings.Contains(got, "408") || time.Since(start) > 3*time.Second {
		t.Errorf("stalled upload answered %q after %v, want 408 within 3s", got, time.Since(start))
	}
	r.expect(t, 0, 0)
}

// Sending 1 byte at a time is never silent, but too slow to be real:
// after the grace period, the average speed must reach minUploadRate.
func TestTrickleUploadIsCut(t *testing.T) {
	r := newRig(t, Options{ClientTimeout: 300 * time.Millisecond}, echoBody)
	c, err := net.Dial("tcp", r.addr())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_, _ = io.WriteString(c, "POST / HTTP/1.1\r\nHost: x\r\nContent-Length: 1000\r\n\r\n")
	answer := make(chan string, 1)
	go func() {
		line, _ := bufio.NewReader(c).ReadString('\n')
		answer <- strings.TrimSpace(line)
	}()
	start := time.Now()
	for {
		select {
		case got := <-answer:
			if !strings.Contains(got, "408") {
				t.Errorf("trickling upload answered %q, want 408", got)
			}
			r.expect(t, 0, 0)
			return
		case <-time.After(50 * time.Millisecond): // 20 bytes/s: never silent for long
			if time.Since(start) > 5*time.Second {
				t.Fatal("a 20 bytes/s upload is still accepted after 5s")
			}
			_, _ = io.WriteString(c, "x")
		}
	}
}

// ...but an upload that keeps going at a real speed is never cut.
func TestSteadyUploadIsNotCut(t *testing.T) {
	r := newRig(t, Options{ClientTimeout: 300 * time.Millisecond}, echoBody)
	pr, pw := io.Pipe()
	go func() {
		for range 12 { // 1.2s in total: 4x the timeout
			_, _ = pw.Write(bytes.Repeat([]byte("x"), 1000))
			time.Sleep(100 * time.Millisecond)
		}
		pw.Close()
	}()
	resp, err := http.Post(r.url, "text/plain", pr)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || string(body) != "got 12000 bytes" {
		t.Errorf("got %d %q", resp.StatusCode, body)
	}
}

// A client that never reads the answer must not hold the connection forever
// (a "slow read" attack).
func TestClientThatNeverReadsIsCut(t *testing.T) {
	r := newRig(t, Options{ClientTimeout: 300 * time.Millisecond}, func(w http.ResponseWriter, r *http.Request) {
		chunk := bytes.Repeat([]byte("x"), 64<<10)
		for r.Context().Err() == nil {
			if _, err := w.Write(chunk); err != nil {
				return
			}
		}
	})
	c, err := net.Dial("tcp", r.addr())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	io.WriteString(c, "GET / HTTP/1.1\r\nHost: x\r\n\r\n") // ...and never read
	deadline := time.Now().Add(10 * time.Second)
	for r.be.Stats.InFlight() != 0 || r.be.Stats.Snapshot().Requests == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the proxy is still sending to a client that doesn't read")
		}
		time.Sleep(20 * time.Millisecond)
	}
	r.expect(t, 0, 0) // the client's fault, not the backend's
}

// Live streams with long pauses must survive the client timeout: each new
// piece of data gives the client a fresh ClientTimeout.
func TestQuietStreamIsNotCut(t *testing.T) {
	r := newRig(t, Options{ClientTimeout: 200 * time.Millisecond, ResponseTimeout: 200 * time.Millisecond},
		func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			for i := range 3 {
				fmt.Fprintf(w, "data: %d\n\n", i)
				w.(http.Flusher).Flush()
				time.Sleep(400 * time.Millisecond) // twice the timeouts
			}
		})
	resp, err := http.Get(r.url)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(body), "data: 2") {
		t.Errorf("stream cut short: %q", body)
	}
}

// A WebSocket stays open through long silences, even on a connection that
// already served a normal request (and carries that request's deadline).
func TestWebSocketSurvivesSilence(t *testing.T) {
	r := newRig(t, Options{ClientTimeout: 200 * time.Millisecond}, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Upgrade") == "" {
			io.WriteString(w, "plain")
			return
		}
		c, rw, _ := w.(http.Hijacker).Hijack()
		defer c.Close()
		_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n")
		rw.Flush()
		for {
			line, err := rw.ReadString('\n')
			if err != nil {
				return
			}
			_, _ = rw.WriteString("echo " + line)
			rw.Flush()
		}
	})
	c, err := net.Dial("tcp", r.addr())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	br := bufio.NewReader(c)
	// status sends a raw request on the shared connection and reads the answer.
	status := func(raw string) int {
		_, _ = io.WriteString(c, raw)
		resp, err := http.ReadResponse(br, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close() // a 101 has no body: the connection stays open
		_, _ = io.Copy(io.Discard, resp.Body)
		return resp.StatusCode
	}

	status("GET / HTTP/1.1\r\nHost: x\r\n\r\n")
	time.Sleep(400 * time.Millisecond) // let that request's deadline pass

	if code := status("GET /ws HTTP/1.1\r\nHost: x\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n"); code != http.StatusSwitchingProtocols {
		t.Fatalf("upgrade answered %d", code)
	}
	time.Sleep(500 * time.Millisecond) // silence, longer than every timeout
	_, _ = io.WriteString(c, "hello\n")
	_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
	if line, _ := br.ReadString('\n'); line != "echo hello\n" {
		t.Errorf("after a silence the WebSocket answered %q", line)
	}
}

// Weakness 4: uploads had no size limit.
func TestMaxBodySize(t *testing.T) {
	r := newRig(t, Options{MaxBodySize: 1024}, echoBody)
	post := func(body io.Reader) int {
		resp, err := http.Post(r.url, "text/plain", body)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		return resp.StatusCode
	}
	if code := post(bytes.NewReader(make([]byte, 2048))); code != 413 { // size announced up front
		t.Errorf("2 KB with Content-Length: %d, want 413", code)
	}
	if code := post(io.MultiReader(bytes.NewReader(make([]byte, 2048)))); code != 413 { // size unknown: chunked
		t.Errorf("2 KB chunked: %d, want 413", code)
	}
	if code := post(bytes.NewReader(make([]byte, 512))); code != 200 {
		t.Errorf("512 bytes: %d, want 200", code)
	}
	r.expect(t, 0, 0)
}

// Weakness 5: visitors who left early counted as backend failures.
func TestClientLeavingIsNotAFailure(t *testing.T) {
	r := newRig(t, Options{}, func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(2 * time.Second):
		}
	})
	for range 5 {
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		req, _ := http.NewRequestWithContext(ctx, "GET", r.url, nil)
		if resp, err := http.DefaultClient.Do(req); err == nil {
			resp.Body.Close()
		}
		cancel()
	}
	r.expect(t, 0, 0)
}

// Weakness 6: a backend dying half-way through its answer counted as a success.
func TestBackendDyingMidAnswerIsAFailure(t *testing.T) {
	r := newRig(t, Options{}, func(w http.ResponseWriter, r *http.Request) {
		c, rw, _ := w.(http.Hijacker).Hijack()
		_, _ = rw.WriteString("HTTP/1.1 200 OK\r\nContent-Length: 1000\r\n\r\nonly a bit")
		rw.Flush()
		c.Close()
	})
	if resp, err := http.Get(r.url); err == nil {
		drain(resp)
	}
	r.expect(t, 1, 1)
}

// Weakness 7: one long stream made a fast backend look slow. Latency is the
// time until the answer starts, not until it ends.
func TestLatencyIsTimeToFirstByte(t *testing.T) {
	r := newRig(t, Options{}, func(w http.ResponseWriter, r *http.Request) {
		w.(http.Flusher).Flush() // answer at once...
		time.Sleep(time.Second)  // ...then keep streaming for a second
		io.WriteString(w, "done")
	})
	resp, err := http.Get(r.url)
	if err != nil {
		t.Fatal(err)
	}
	drain(resp)
	r.expect(t, 0, 0)
	if avg := r.be.Stats.Snapshot().AvgLatencyMs; avg > 200 {
		t.Errorf("latency %.0f ms, want the time to first byte (well under 200 ms)", avg)
	}
}

// Weaknesses 8 and 9: the Host header and a spoofed X-Real-IP.
func TestHeadersTheBackendSees(t *testing.T) {
	r := newRig(t, Options{}, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "%s|%s|%s", r.Host, r.Header.Get("X-Real-Ip"), r.Header.Get("X-Forwarded-For"))
	})
	req, _ := http.NewRequest("GET", r.url, nil)
	req.Host = "shop.example.com"
	req.Header.Set("X-Real-Ip", "6.6.6.6")
	req.Header.Set("X-Forwarded-For", "6.6.6.6")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if want := "shop.example.com|127.0.0.1|127.0.0.1"; string(body) != want {
		t.Errorf("backend saw %q, want %q", body, want)
	}
}

// An https backend keeps its own name as Host: its certificate expects it.
func TestHTTPSBackendKeepsItsHost(t *testing.T) {
	u, _ := url.Parse("https://api.example.net")
	be := balancer.NewBackend("tls", u, 1)
	h := New(balancer.NewRoundRobin([]*balancer.Backend{be}), []*balancer.Backend{be}, Options{})
	in := httptest.NewRequest("GET", "http://shop.example.com/", nil)
	pr := &httputil.ProxyRequest{In: in, Out: in.Clone(context.Background())}
	h.proxies[be].Rewrite(pr)
	if pr.Out.Host != "" || pr.Out.URL.Host != "api.example.net" { // "" = use the URL's host
		t.Errorf("Host %q, URL host %q: want the backend's own name", pr.Out.Host, pr.Out.URL.Host)
	}
}

// Weakness 10: only 2 spare connections per backend, so most requests under
// load opened a brand-new connection.
func TestConnectionsAreReused(t *testing.T) {
	r := newRig(t, Options{}, func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(time.Millisecond)
	})
	client := &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: 100}}
	defer client.CloseIdleConnections()
	var wg sync.WaitGroup
	for range 50 {
		wg.Go(func() {
			for range 40 {
				if resp, err := client.Get(r.url); err == nil {
					drain(resp)
				}
			}
		})
	}
	wg.Wait()
	if n := r.conns.Load(); n > 100 { // 50 clients need ~50; before the fix: ~900
		t.Errorf("2000 requests from 50 clients opened %d backend connections", n)
	}
}

// Weakness 11: an HTTP_PROXY variable on the machine rerouted backend traffic.
func TestIgnoresHTTPProxyVariable(t *testing.T) {
	r := newRig(t, Options{}, echoBody)
	if r.h.proxies[r.be].Transport.(*http.Transport).Proxy != nil {
		t.Error("backend traffic would follow HTTP_PROXY")
	}
}

// Weakness 12: no access log. One line per request, without the query string.
func TestAccessLog(t *testing.T) {
	var buf bytes.Buffer
	var mu sync.Mutex
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&lockedWriter{w: &buf, mu: &mu}, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })

	r := newRig(t, Options{AccessLog: true}, func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "hello")
	})
	resp, err := http.Get(r.url + "/page?token=secret")
	if err != nil {
		t.Fatal(err)
	}
	drain(resp)
	r.expect(t, 0, 0)

	mu.Lock()
	line := buf.String()
	mu.Unlock()
	for _, want := range []string{"msg=access", "method=GET", "path=/page", "status=200", "bytes=5", "backend=be"} {
		if !strings.Contains(line, want) {
			t.Errorf("access log %q lacks %q", line, want)
		}
	}
	if strings.Contains(line, "secret") {
		t.Errorf("the query string (it may hold secrets) was logged: %q", line)
	}
}

type lockedWriter struct {
	w  io.Writer
	mu *sync.Mutex
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}
