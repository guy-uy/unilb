package proxy

import (
	"bufio"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/guy-uy/unilb/internal/balancer"
)

// h2Proxy serves one backend through the proxy over HTTPS with HTTP/2, as
// UniLB does with -https, and returns a client for it.
func h2Proxy(t *testing.T, opts Options, backend http.HandlerFunc) (string, *http.Client) {
	t.Helper()
	be := httptest.NewServer(backend)
	t.Cleanup(be.Close)
	u, _ := url.Parse(be.URL)
	b := balancer.NewBackend("be", u, 1)
	lb := httptest.NewUnstartedServer(New(balancer.NewRoundRobin([]*balancer.Backend{b}), []*balancer.Backend{b}, opts))
	lb.EnableHTTP2 = true
	lb.StartTLS()
	t.Cleanup(lb.Close)
	return lb.URL, lb.Client()
}

// Over HTTP/2 a write deadline is a timer that resets the stream when it
// fires, even while nothing is being written. A backend that takes longer
// than ClientTimeout to answer (allowed: that's ResponseTimeout's job) must
// not be cut off because of it.
func TestSlowBackendOverHTTP2(t *testing.T) {
	url, client := h2Proxy(t, Options{ClientTimeout: 200 * time.Millisecond, ResponseTimeout: 5 * time.Second},
		func(w http.ResponseWriter, r *http.Request) {
			time.Sleep(600 * time.Millisecond)
			io.WriteString(w, "worth the wait")
		})
	resp, err := client.Get(url)
	if err != nil {
		t.Fatalf("slow backend over HTTP/2: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.ProtoMajor != 2 || string(body) != "worth the wait" {
		t.Errorf("%s %q", resp.Proto, body)
	}
}

// A live stream that goes quiet for longer than ClientTimeout stays open
// over HTTP/2 too.
func TestQuietStreamOverHTTP2(t *testing.T) {
	url, client := h2Proxy(t, Options{ClientTimeout: 200 * time.Millisecond, ResponseTimeout: 5 * time.Second},
		func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			for i := range 3 {
				io.WriteString(w, "data: tick\n\n")
				w.(http.Flusher).Flush()
				if i < 2 {
					time.Sleep(500 * time.Millisecond)
				}
			}
		})
	resp, err := client.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	ticks := 0
	sc := bufio.NewScanner(resp.Body)
	for sc.Scan() {
		if strings.HasPrefix(sc.Text(), "data:") {
			ticks++
		}
	}
	if ticks != 3 || resp.ProtoMajor != 2 {
		t.Errorf("got %d of 3 events over %s (err %v)", ticks, resp.Proto, sc.Err())
	}
}

// A client that stops reading is still cut off over HTTP/2.
func TestClientThatNeverReadsIsCutOverHTTP2(t *testing.T) {
	done := make(chan struct{})
	url, client := h2Proxy(t, Options{ClientTimeout: 300 * time.Millisecond},
		func(w http.ResponseWriter, r *http.Request) {
			defer close(done)
			chunk := make([]byte, 64<<10)
			for r.Context().Err() == nil {
				if _, err := w.Write(chunk); err != nil {
					return
				}
			}
		})
	resp, err := client.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close() // never read
	select {
	case <-done: // the backend's answer was cut: its connection is free again
	case <-time.After(5 * time.Second):
		t.Error("a client that never reads held the backend for 5 s")
	}
}
