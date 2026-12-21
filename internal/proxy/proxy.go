// Package proxy receives client requests and forwards them to a backend.
package proxy

import (
	"context"
	"errors"
	"log"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"strings"
	"sync/atomic"
	"time"

	"github.com/guy-uy/unilb/internal/access"
	"github.com/guy-uy/unilb/internal/balancer"
)

// Options tune how the proxy behaves.
type Options struct {
	// MaxAttempts is how many backends one request may try (1 = no retries).
	MaxAttempts int

	// ConnectTimeout limits how long we wait to open a connection to a backend.
	ConnectTimeout time.Duration

	// ResponseTimeout limits how long a backend may think before it starts
	// answering (0 = forever). It doesn't cut long downloads or streams:
	// once the answer has started, it may take as long as it needs.
	ResponseTimeout time.Duration

	// ClientTimeout is how long a client may stay silent while sending its
	// request, or refuse to read our answer (0 = forever). It's the time
	// BETWEEN two pieces, not a total, so big uploads and downloads at any
	// normal speed are fine; only clients that stall are cut off.
	ClientTimeout time.Duration

	// MaxBodySize is the largest request body accepted, in bytes (0 = no limit).
	MaxBodySize int64

	// AccessLog logs one line per request: who asked for what, and the answer.
	AccessLog bool

	// OnFailure is called when a request to a backend fails. The health checker
	// plugs in here (passive health checks). It's a plain function, so the proxy
	// doesn't need to know anything about the health package.
	OnFailure func(*balancer.Backend)
}

// Route is one group of backends and the requests it takes (see route.go).
type Route struct {
	Name        string
	Hosts       []string       // "photos.home.lan", "*.home.lan"; empty = any host
	Path        string         // a prefix like "/api"; "" = any path
	StripPrefix bool           // forward /api/users as /users
	Access      *access.Policy // who may use it; nil = anyone
	Balancer    balancer.Balancer
	Backends    []*balancer.Backend
}

// RouteAnswers counts one route's answers by status class.
type RouteAnswers struct {
	Route   string
	ByClass [5]int64 // 1xx, 2xx, 3xx, 4xx, 5xx
}

// Answers returns every route's answer counts, in config order.
func (h *Handler) Answers() []RouteAnswers {
	out := make([]RouteAnswers, len(h.routes))
	for i, rt := range h.routes {
		out[i].Route = rt.Name
		for c := range 5 {
			out[i].ByClass[c] = h.answers[rt][c].Load()
		}
	}
	return out
}

// Unrouted counts requests that matched no route (they got a 404).
func (h *Handler) Unrouted() int64 { return h.unrouted.Load() }

// CarryCounts continues old's counters after a config reload, for the
// routes both have: counters that drop to zero look like a restart. Call it
// before h serves. Requests old is still finishing are counted too.
func (h *Handler) CarryCounts(old *Handler) {
	h.unrouted = old.unrouted
	for _, was := range old.routes {
		for _, rt := range h.routes {
			if rt.Name == was.Name {
				h.answers[rt] = old.answers[was]
			}
		}
	}
}

// Handler is an http.Handler: anything with a ServeHTTP method can serve web requests.
type Handler struct {
	routes []*Route
	opts   Options
	gate   *access.Gate

	// Answers per route by status class (1xx..5xx), for metrics.
	answers  map[*Route]*[5]atomic.Int64
	unrouted *atomic.Int64 // requests that matched no route

	// One ReverseProxy per backend. Each one has its target baked in, and
	// its own Transport (connection settings), so later a cloud backend can
	// use TLS while a LAN backend uses plain HTTP.
	proxies map[*balancer.Backend]*httputil.ReverseProxy
}

// New builds a Handler that sends every request to these backends. It only
// depends on the Balancer interface, so any algorithm can be plugged in.
func New(b balancer.Balancer, backends []*balancer.Backend, opts Options) *Handler {
	return NewRouter([]Route{{Balancer: b, Backends: backends}}, opts)
}

// NewRouter builds a Handler that first picks a route for each request.
func NewRouter(routes []Route, opts Options) *Handler {
	if opts.MaxAttempts < 1 {
		opts.MaxAttempts = 1
	}
	if opts.ConnectTimeout == 0 {
		opts.ConnectTimeout = 2 * time.Second
	}
	h := &Handler{opts: opts, gate: access.NewGate(), proxies: make(map[*balancer.Backend]*httputil.ReverseProxy),
		answers: map[*Route]*[5]atomic.Int64{}, unrouted: new(atomic.Int64)}
	for i := range routes {
		rt := &routes[i]
		h.routes = append(h.routes, rt)
		h.answers[rt] = new([5]atomic.Int64)
		for _, be := range rt.Backends {
			h.proxies[be] = h.newReverseProxy(be, rt)
		}
	}
	return h
}

// attemptKey is how the ReverseProxy hooks hand results back to ServeHTTP.
// A private type as the key guarantees no other package can collide with it.
type attemptKey struct{}

// attempt is the "result slot" of one try at one backend.
type attempt struct {
	started  time.Time
	upload   *clientBody   // the client's request body (nil if none)
	answered bool          // the backend sent its response headers
	ttfb     time.Duration // how long that took ("time to first byte")

	err         error // the backend couldn't be reached / didn't answer
	bodyErr     error // the backend's answer broke off half-way
	serverError bool  // the backend answered, but with a 5xx status
}

func (h *Handler) newReverseProxy(be *balancer.Backend, rt *Route) *httputil.ReverseProxy {
	// Start from Go's default connection settings, then adjust them.
	transport := http.DefaultTransport.(*http.Transport).Clone()
	// The default is 30s, far too long to wait before trying another backend.
	transport.DialContext = (&net.Dialer{Timeout: h.opts.ConnectTimeout, KeepAlive: 30 * time.Second}).DialContext
	transport.ResponseHeaderTimeout = h.opts.ResponseTimeout
	// Go keeps only 2 spare connections per backend by default: under load,
	// every other request had to open a new one. Opening a connection costs a
	// network round trip (and a TLS handshake for https), so keep more around.
	transport.MaxIdleConns = 0 // no global cap: the cap per backend applies
	transport.MaxIdleConnsPerHost = 128
	// Never send backend traffic through the machine's HTTP_PROXY: backends
	// are reached directly. (Go's default reads that variable, so a proxy
	// setting meant for something else would silently reroute our traffic.)
	transport.Proxy = nil

	return &httputil.ReverseProxy{
		Transport: transport,
		Rewrite: func(r *httputil.ProxyRequest) {
			if rt.Access.HasPassword() {
				// The password was for UniLB: the app behind it never sees it.
				r.Out.Header.Del("Authorization")
			}
			if rt.StripPrefix {
				stripPrefix(r.Out.URL, rt.Path) // before SetURL, which adds the backend's own path
			}
			r.SetURL(be.URL)  // send it to this backend
			r.SetXForwarded() // X-Forwarded-For/-Host/-Proto: the backend learns who really asked
			// Keep the Host the client asked for (shop.example.com), like Caddy and
			// Traefik: apps need it for redirects, links, cookies and virtual hosts.
			// For an https backend, its own name must stay: the TLS certificate
			// and the server behind it expect it.
			if be.URL.Scheme == "http" {
				r.Out.Host = r.In.Host
			}
			// X-Real-IP is a common "client IP" header. Never pass on the client's
			// own (anyone can type a fake one): set it to the address we see.
			r.Out.Header.Del("X-Real-Ip")
			if ip, _, err := net.SplitHostPort(r.In.RemoteAddr); err == nil {
				r.Out.Header.Set("X-Real-Ip", ip)
			}
		},
		// ModifyResponse sees every answer before it goes to the client. A 5xx
		// means the backend is broken even though it answered: it counts as a
		// failure in the stats (error rate), but it is NOT retried (the backend
		// may have done the work) and doesn't mark the backend down (one broken
		// page doesn't mean the whole server is down).
		ModifyResponse: func(resp *http.Response) error {
			a, ok := resp.Request.Context().Value(attemptKey{}).(*attempt)
			if !ok {
				return nil
			}
			// The upload failed (broken or stalled): the backend got a cut-off
			// request, so its answer means nothing. Returning an error sends
			// this attempt to ErrorHandler, and the client gets a 400 or 408.
			if err := a.upload.err(); err != nil {
				return err
			}
			// Latency = time until the answer STARTS. A live stream or a
			// WebSocket can stay open for hours; that's not slowness.
			a.answered, a.ttfb = true, time.Since(a.started)
			a.serverError = resp.StatusCode >= 500
			// Watch the body for a backend that dies half-way through its answer.
			// (Not for a WebSocket: the proxy needs the raw connection there.)
			if resp.StatusCode != http.StatusSwitchingProtocols {
				resp.Body = &backendBody{ReadCloser: resp.Body, a: a}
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
func (h *Handler) ServeHTTP(rw http.ResponseWriter, r *http.Request) {
	w := newResponseWriter(rw, h.opts.ClientTimeout, isUpgrade(r))
	defer w.finish()
	if h.opts.AccessLog {
		defer logAccess(w, r, time.Now())
	}

	if h.opts.MaxBodySize > 0 && r.ContentLength > h.opts.MaxBodySize {
		http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
		return
	}
	// Watch the upload: if the client sends a broken body, stalls, or sends
	// too much, that's the CLIENT's fault and must not count against the backend.
	var body *clientBody
	if r.Body != nil && r.Body != http.NoBody {
		body = newClientBody(rw, r.Body, h.opts.ClientTimeout, h.opts.MaxBodySize)
		r.Body = body
	}

	// Which app is this for? Paths with "/../" are refused first: matching
	// "/public/../admin" as /public while the app reads /admin would let a
	// request slip past a route's rules.
	if hasDotSegment(r.URL.Path) {
		refuseDotSegments(w, r)
		return
	}
	rt := h.match(r)
	if rt == nil {
		h.unrouted.Add(1)
		http.Error(w, "no app is set up at this address", http.StatusNotFound)
		return
	}
	w.route = rt.Name
	defer func() {
		status := w.status
		if status == 0 && isUpgrade(r) {
			status = http.StatusSwitchingProtocols
		}
		if class := status/100 - 1; class >= 0 && class < 5 { // 0 = nobody left to answer
			h.answers[rt][class].Add(1)
		}
	}()
	if _, ok := h.gate.Check(w, r, rt.Access); !ok {
		return
	}

	var tried []*balancer.Backend
	for n := 1; n <= h.opts.MaxAttempts; n++ {
		be := rt.Balancer.Next(tried...) // never pick a backend that already failed this request
		if be == nil {
			break
		}
		tried = append(tried, be)

		// Attach an empty "result slot" to this attempt's request.
		a := &attempt{started: time.Now(), upload: body}
		ctx := context.WithValue(r.Context(), attemptKey{}, a)

		// Tell the client which backend answered. Great for learning and debugging.
		w.Header().Set("X-Served-By", be.Name)
		w.backend = be.Name

		h.forward(be, w, r.WithContext(ctx), a, body)

		if a.err == nil {
			return // success: the response has been sent to the client
		}
		// The client's own upload failed: tell it why, don't blame the backend.
		// (Checked first: Go also cancels the request when an upload stalls,
		// but this client is still there, waiting for an answer.)
		if err := body.err(); err != nil {
			w.Header().Del("X-Served-By")
			msg, status := clientErrorText(err)
			http.Error(w, msg, status)
			return
		}
		// The client hung up: not the backend's fault, and nobody to answer.
		if r.Context().Err() != nil {
			return
		}

		log.Printf("proxy: %s failed for %s %s (attempt %d/%d): %v",
			be.Name, r.Method, r.URL.Path, n, h.opts.MaxAttempts, a.err)
		if !retryable(r) {
			break
		}
	}

	w.Header().Del("X-Served-By")
	w.backend = ""
	if len(tried) == 0 {
		http.Error(w, "no healthy backends", http.StatusServiceUnavailable)
		return
	}
	http.Error(w, "bad gateway", http.StatusBadGateway)
}

// forward sends one attempt to one backend and records the outcome.
func (h *Handler) forward(be *balancer.Backend, w http.ResponseWriter, r *http.Request, a *attempt, body *clientBody) {
	be.Stats.Start()
	// The outcome is recorded in a defer so it runs even if the ReverseProxy
	// panics (it does that on purpose when an answer breaks off half-way).
	// Without it, the in-flight counter would stay too high forever.
	defer func() {
		clientsFault := r.Context().Err() != nil || body.err() != nil
		backendsFault := !clientsFault && (a.err != nil || a.bodyErr != nil)
		switch {
		case backendsFault:
			be.Stats.Done(0, true)
			if h.opts.OnFailure != nil {
				h.opts.OnFailure(be) // passive health check
			}
		case a.serverError:
			be.Stats.Done(0, true)
		case a.answered:
			be.Stats.Done(a.ttfb, false)
		default:
			// The client gave up or sent a broken request before the backend
			// answered: it says nothing about the backend, good or bad.
			be.Stats.Abandon()
		}
	}()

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

// isUpgrade reports whether the client asks to switch protocols (WebSocket).
func isUpgrade(r *http.Request) bool {
	for _, v := range r.Header.Values("Connection") {
		for token := range strings.SplitSeq(v, ",") {
			if strings.EqualFold(strings.TrimSpace(token), "upgrade") {
				return true
			}
		}
	}
	return false
}

// clientErrorText picks the answer for a client whose upload failed.
func clientErrorText(err error) (string, int) {
	var tooBig *http.MaxBytesError
	var ne net.Error
	switch {
	case errors.As(err, &tooBig):
		return "request body too large", http.StatusRequestEntityTooLarge
	case errors.As(err, &ne) && ne.Timeout():
		return "request timeout: the upload stalled", http.StatusRequestTimeout
	default:
		return "bad request: the request body is malformed", http.StatusBadRequest
	}
}

// logAccess writes one line per request. Only the path is logged, never the
// query string (?token=... or ?email=... would end up in the logs).
func logAccess(w *responseWriter, r *http.Request, start time.Time) {
	status := w.status
	if status == 0 && isUpgrade(r) {
		status = http.StatusSwitchingProtocols // the WebSocket answer bypasses w
	}
	client, _, _ := net.SplitHostPort(r.RemoteAddr)
	slog.LogAttrs(r.Context(), slog.LevelInfo, "access",
		slog.String("client", client),
		slog.String("method", r.Method),
		slog.String("host", r.Host),
		slog.String("path", r.URL.Path),
		slog.Int("status", status),
		slog.Int64("bytes", w.bytes),
		slog.Float64("ms", float64(time.Since(start).Microseconds())/1000),
		slog.String("route", w.route),
		slog.String("backend", w.backend),
	)
}
