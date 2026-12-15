// Package proxy receives client requests and forwards them to a backend.
package proxy

import (
	"log"
	"net/http"
	"net/http/httputil"

	"universal-lb/internal/balancer"
)

// Handler is an http.Handler: anything with a ServeHTTP method can serve web requests.
type Handler struct {
	balancer balancer.Balancer

	// One ReverseProxy per backend. Each keeps its own pool of open
	// connections to its backend, so we don't reconnect on every request.
	proxies map[*balancer.Backend]*httputil.ReverseProxy
}

// New builds a Handler. It only depends on the Balancer interface,
// so any algorithm can be plugged in.
func New(b balancer.Balancer, backends []*balancer.Backend) *Handler {
	proxies := make(map[*balancer.Backend]*httputil.ReverseProxy, len(backends))
	for _, be := range backends {
		proxies[be] = newReverseProxy(be)
	}
	return &Handler{balancer: b, proxies: proxies}
}

func newReverseProxy(be *balancer.Backend) *httputil.ReverseProxy {
	return &httputil.ReverseProxy{
		// Rewrite changes the incoming request into the outgoing one.
		Rewrite: func(r *httputil.ProxyRequest) {
			r.SetURL(be.URL)  // send it to this backend
			r.SetXForwarded() // add X-Forwarded-For etc. so the backend knows the real client IP
		},
		// ErrorHandler runs if the backend can't be reached mid-request.
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			log.Printf("proxy: %s failed for %s %s: %v", be.Name, r.Method, r.URL.Path, err)
			http.Error(w, "bad gateway", http.StatusBadGateway)
		},
	}
}

// ServeHTTP is called once per client request (each in its own goroutine).
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	be := h.balancer.Next()
	if be == nil {
		http.Error(w, "no healthy backends", http.StatusServiceUnavailable)
		return
	}

	// Tell the client which backend answered. Great for learning and debugging.
	w.Header().Set("X-Served-By", be.Name)
	h.proxies[be].ServeHTTP(w, r)
}
