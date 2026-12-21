package app

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"sync/atomic"
	"time"
)

// port is one address UniLB listens on, with the HTTP server behind it. A
// config reload keeps the port and its server, and only swaps what answers
// (see serve). That way a reload is invisible: every request, whether on a
// new connection or an open one, is answered by the old config or the new
// one, and requests in progress finish where they started.
//
// The obvious alternative, a new server that takes over while the old one
// shuts down, loses requests: http.Server.Shutdown drops connections whose
// request it has read but not begun to answer.
type port struct {
	what string // for messages: "load balancer", "admin", "https"
	addr string // as configured, to tell whether a reload can keep it
	ln   net.Listener
	srv  *http.Server
	live atomic.Pointer[side]
	done chan struct{} // closed when srv has stopped; nil until it runs
}

// side is what answers on a port: the part that a reload replaces.
type side struct {
	handler http.Handler
	tls     *tls.Config // nil on plain HTTP ports
}

// openPort listens on addr. Nothing is answered until serve: visitors who
// connect in between wait in the system's queue.
func openPort(what, addr string) (*port, error) {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("%s port: %w", what, err)
	}
	p := &port{what: what, addr: addr, ln: ln}
	p.srv = &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			p.live.Load().handler.ServeHTTP(w, r)
		}),
		// Protects against clients that send headers very slowly to tie up
		// the server (the "Slowloris" attack). Limits the TLS handshake too.
		ReadHeaderTimeout: 10 * time.Second,
		// Close connections a client keeps open but idle.
		IdleTimeout: 2 * time.Minute,
		ErrorLog:    log.New(quietHandshakes{}, "", 0),
	}
	return p, nil
}

// serve makes s answer from now on, and starts the server the first time.
// A server that stops on its own reports to errs.
func (p *port) serve(s *side, errs chan<- error) {
	p.live.Store(s)
	if p.done != nil {
		return // a reload: the server is already running
	}
	p.done = make(chan struct{})
	run := func() error { return p.srv.Serve(p.ln) }
	if s.tls != nil {
		p.srv.TLSConfig = s.tls.Clone()
		p.srv.TLSConfig.GetCertificate = func(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
			return p.live.Load().tls.GetCertificate(hello)
		}
		// ServeTLS (not Serve) also turns on HTTP/2.
		run = func() error { return p.srv.ServeTLS(p.ln, "", "") }
	}
	go func() {
		defer close(p.done)
		if err := run(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errs <- fmt.Errorf("%s stopped: %w", p.what, err)
		}
	}()
}

// shutdown closes the port and lets requests in progress finish, until ctx
// expires.
func (p *port) shutdown(ctx context.Context) error {
	if err := p.srv.Shutdown(ctx); err != nil {
		return fmt.Errorf("%s: %w", p.what, err)
	}
	<-p.done
	return nil
}
