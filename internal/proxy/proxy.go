// Package proxy receives client requests and forwards them to a backend.
package proxy

import (
	"context"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"time"

	"github.com/guy-uy/unilb/internal/balancer"
)

// Options tune how the proxy behaves.
type Options struct {
	// MaxAttempts is how many backends one request may try (1 = no retries).
	MaxAttempts int

	// ConnectTimeout limits how long we wait to open a connection to a backend.
	ConnectTimeout time.Duration

	// OnFailure is called when a request to a backend fails. The health checker
	// plugs in here (passive health checks). It's a plain function, so the proxy
	// doesn't need to know anything about the health package.
	OnFailure func(*balancer.Backend)
}

// Handler is an http.Handler: anything with a ServeHTTP method can serve web requests.
type Handler struct {
	balancer balancer.Balancer
	opts     Options

	// One ReverseProxy per backend. Each one has its target baked in, and
	// its own Transport (connection settings), so later a cloud backend can
	// use TLS while a LAN backend uses plain HTTP.
	proxies map[*balancer.Backend]*httputil.ReverseProxy
}

// New builds a Handler. It only depends on the Balancer interface,
// so any algorithm can be plugged in.
func New(b balancer.Balancer, backends []*balancer.Backend, opts Options) *Handler {
	if opts.MaxAttempts < 1 {
		opts.MaxAttempts = 1
	}
	if opts.ConnectTimeout == 0 {
		opts.ConnectTimeout = 2 * time.Second
	}
	h := &Handler{balancer: b, opts: opts, proxies: make(map[*balancer.Backend]*httputil.ReverseProxy)}
	for _, be := range backends {
		h.proxies[be] = h.newReverseProxy(be)
	}
	return h
}

// attemptKey is how ErrorHandler hands the error back to ServeHTTP.
// A private type as the key guarantees no other package can collide with it.
type attemptKey struct{}

type attempt struct {
	err         error // the backend couldn't be reached / didn't answer
	serverError bool  // the backend answered, but with a 5xx status
}

func (h *Handler) newReverseProxy(be *balancer.Backend) *httputil.ReverseProxy {
	// Start from Go's default connection settings, then shorten the connect timeout
	// (the default is 30s, far too long to wait before trying another backend).
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DialContext = (&net.Dialer{Timeout: h.opts.ConnectTimeout, KeepAlive: 30 * time.Second}).DialContext

	return &httputil.ReverseProxy{
		Transport: transport,
		Rewrite: func(r *httputil.ProxyRequest) {
			r.SetURL(be.URL)  // send it to this backend
			r.SetXForwarded() // add X-Forwarded-For etc. so the backend knows the real client IP
		},
		// ModifyResponse sees every answer before it goes to the client. A 5xx
		// means the backend is broken even though it answered: it counts as a
		// failure in the stats (error rate), but it is NOT retried (the backend
		// may have done the work) and doesn't mark the backend down (one broken
		// page doesn't mean the whole server is down).
		ModifyResponse: func(resp *http.Response) error {
			if a, ok := resp.Request.Context().Value(attemptKey{}).(*attempt); ok && resp.StatusCode >= 500 {
				a.serverError = true
			}
			return nil
		},
		// ErrorHandler runs when the backend couldn't be reached or didn't answer.
		// It is only called BEFORE anything was sent to the client, which is
		// exactly what makes a retry possible. Instead of writing an error page,
		// we store the error and let ServeHTTP decide whether to retry.
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if a, ok := r.Context().Value(attemptKey{}).(*attempt); ok {
				a.err = err
				return
			}
			http.Error(w, "bad gateway", http.StatusBadGateway)
		},
	}
}

// ServeHTTP is called once per client request (each in its own goroutine).
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var tried []*balancer.Backend

	for n := 1; n <= h.opts.MaxAttempts; n++ {
		be := h.balancer.Next(tried...) // never pick a backend that already failed this request
		if be == nil {
			break
		}
		tried = append(tried, be)

		// Attach an empty "result slot" to this attempt's request.
		a := &attempt{}
		ctx := context.WithValue(r.Context(), attemptKey{}, a)

		// Tell the client which backend answered. Great for learning and debugging.
		w.Header().Set("X-Served-By", be.Name)

		// Measure the request: count it as "in flight" while it runs,
		// then record how long it took and whether it failed.
		h.forward(be, w, r.WithContext(ctx), a)

		if a.err == nil {
			return // success: the response has been sent to the client
		}

		// The client hung up: not the backend's fault, and nobody to answer.
		if r.Context().Err() != nil {
			return
		}

		log.Printf("proxy: %s failed for %s %s (attempt %d/%d): %v",
			be.Name, r.Method, r.URL.Path, n, h.opts.MaxAttempts, a.err)
		if h.opts.OnFailure != nil {
			h.opts.OnFailure(be)
		}

		if !retryable(r) {
			break
		}
	}

	w.Header().Del("X-Served-By")
	if len(tried) == 0 {
		http.Error(w, "no healthy backends", http.StatusServiceUnavailable)
		return
	}
	http.Error(w, "bad gateway", http.StatusBadGateway)
}

// forward sends one attempt to one backend and records its stats.
func (h *Handler) forward(be *balancer.Backend, w http.ResponseWriter, r *http.Request, a *attempt) {
	be.Stats.Start()
	started := time.Now()
	// defer makes sure Done runs even if ServeHTTP panics (Go's ReverseProxy
	// panics on purpose when the client disconnects mid-response). Without it,
	// the in-flight counter would stay too high forever.
	defer func() { be.Stats.Done(time.Since(started), a.err != nil || a.serverError) }()

	h.proxies[be].ServeHTTP(w, r)
}

// retryable reports whether it's safe to send this request to another backend.
//
// Two rules:
//  1. The method must be idempotent-and-safe (GET, HEAD, OPTIONS): doing it
//     twice has the same effect as doing it once. A POST /pay might have
//     charged the card before the backend crashed; retrying could charge twice.
//  2. There must be no body. A body is a stream: once the first backend read
//     it, it's gone and we couldn't send it again.
func retryable(r *http.Request) bool {
	switch r.Method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return r.Body == nil || r.Body == http.NoBody
	default:
		return false
	}
}
