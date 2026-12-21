package app

import (
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Reloads must be invisible: visitors who connect at that very moment, or
// reuse a connection, get an answer from the old config or the new one.
func TestNoRequestFailsDuringReloads(t *testing.T) {
	for _, scheme := range []string{"http", "https"} {
		t.Run(scheme, func(t *testing.T) {
			t.Parallel()
			a, b := newBackend(t, "a"), newBackend(t, "b")
			body := func(url string) string {
				y := "backends: [{name: x, url: " + url + "}]\n"
				if scheme == "https" {
					y += "https: {listen: \"127.0.0.1:0\"}\n"
				}
				return y
			}
			r := newReloadRig(t, body(a.srv.URL))
			url := "http://" + r.runner.App().ProxyAddr() + "/"
			if scheme == "https" {
				url = "https://" + r.runner.App().HTTPSAddr() + "/"
			}

			var stop atomic.Bool
			var total, failed atomic.Int64
			var wg sync.WaitGroup
			for i := range 12 {
				wg.Go(func() {
					tr := &http.Transport{
						DisableKeepAlives: i%2 == 0, // half connect anew each time
						ForceAttemptHTTP2: i%3 == 0,
						TLSClientConfig:   &tls.Config{InsecureSkipVerify: true}, // the test's own CA
					}
					defer tr.CloseIdleConnections()
					c := &http.Client{Transport: tr, Timeout: 10 * time.Second}
					for !stop.Load() {
						total.Add(1)
						resp, err := c.Get(url)
						if err == nil {
							_, err = io.Copy(io.Discard, resp.Body)
							resp.Body.Close()
							if resp.StatusCode != 200 {
								err = fmt.Errorf("status %d", resp.StatusCode)
							}
						}
						if err != nil && failed.Add(1) == 1 {
							t.Errorf("client %d: %v", i, err)
						}
					}
				})
			}
			for i := range 30 {
				r.write(body([]string{b.srv.URL, a.srv.URL}[i%2]))
				if err := r.runner.Reload(); err != nil {
					t.Error(err)
				}
				time.Sleep(20 * time.Millisecond)
			}
			stop.Store(true)
			wg.Wait()
			if n := failed.Load(); n > 0 {
				t.Errorf("%d of %d requests failed", n, total.Load())
			}
		})
	}
}

// New rules apply at once, also to visitors whose connection was already
// open: someone who is no longer allowed in must not keep their way in.
func TestReloadReachesOpenConnections(t *testing.T) {
	a := newBackend(t, "a")
	r := newReloadRig(t, "backends: [{name: a, url: "+a.srv.URL+"}]\n")
	get := func() (status int, reused bool) {
		req, _ := http.NewRequest("GET", "http://"+r.runner.App().ProxyAddr()+"/", nil)
		req = req.WithContext(httptrace.WithClientTrace(req.Context(), &httptrace.ClientTrace{
			GotConn: func(i httptrace.GotConnInfo) { reused = i.Reused },
		}))
		resp, err := r.http.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		_, _ = io.Copy(io.Discard, resp.Body)
		return resp.StatusCode, reused
	}
	if status, _ := get(); status != 200 {
		t.Fatalf("before: %d", status)
	}
	r.write("backends: [{name: a, url: " + a.srv.URL + "}]\nallow: [203.0.113.7]\n")
	if err := r.runner.Reload(); err != nil {
		t.Fatal(err)
	}
	if status, reused := get(); status != 403 || !reused {
		t.Errorf("after: %d (same connection: %v), want 403 on the same connection", status, reused)
	}
}

// Moving to another port opens the new one and closes the old one; if the
// new one is taken, the old one keeps answering.
func TestReloadMovesPort(t *testing.T) {
	a := newBackend(t, "a")
	r := newReloadRig(t, "backends: [{name: a, url: "+a.srv.URL+"}]\n")
	before := r.runner.App().ProxyAddr()

	taken, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	r.listen = taken.Addr().String()
	r.write("backends: [{name: a, url: " + a.srv.URL + "}]\n")
	if err := r.runner.Reload(); err == nil {
		t.Fatal("the port is taken: want an error")
	}
	if got := r.call("x"); got != "hello from a" {
		t.Errorf("after a refused move: %q", got)
	}

	taken.Close()
	if err := r.runner.Reload(); err != nil {
		t.Fatal(err)
	}
	if got := r.call("x"); r.runner.App().ProxyAddr() == before || got != "hello from a" {
		t.Errorf("after the move: %q on %s", got, r.runner.App().ProxyAddr())
	}
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		c, err := net.DialTimeout("tcp", before, time.Second)
		if err != nil {
			break // closed, as it should be
		}
		c.Close()
		if time.Now().After(deadline) {
			t.Fatal("the old port is still open")
		}
	}
}
