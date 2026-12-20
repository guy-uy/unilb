// Package app assembles the whole load balancer from a config: backends,
// health checks, the proxy, the control plane and the admin API.
//
// It lives outside cmd/unilb so that tests can start the real thing in-process,
// send it traffic, break its backends, and shut it down again.
package app

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"sync"
	"time"

	"github.com/guy-uy/unilb/internal/access"
	"github.com/guy-uy/unilb/internal/admin"
	"github.com/guy-uy/unilb/internal/balancer"
	"github.com/guy-uy/unilb/internal/certs"
	"github.com/guy-uy/unilb/internal/config"
	"github.com/guy-uy/unilb/internal/control"
	"github.com/guy-uy/unilb/internal/health"
	"github.com/guy-uy/unilb/internal/proxy"
	"github.com/guy-uy/unilb/internal/state"
)

// App is one running load balancer.
type App struct {
	cfg      *config.Config
	version  string
	Backends []*balancer.Backend
	Routes   []admin.RouteInfo
	Control  *control.Controller

	checker *health.Checker
	advisor control.Advisor
	model   *control.Ollama // nil when the advisor is the rules
	proxy   *http.Server
	handler *proxy.Handler // the routing and forwarding behind proxy (and https)
	https   *http.Server   // nil when HTTPS is off
	admin   *http.Server

	// CA is UniLB's local certificate authority, when HTTPS uses it.
	CA *certs.Authority

	// Saved settings (state.go).
	fileWeight map[string]int // each backend's weight in the config file
	statePath  string         // "" = don't save
	saved      state.State
	stateMu    sync.Mutex

	proxyLn, adminLn, httpsLn net.Listener
	started                   time.Time
	cancel                    context.CancelFunc
	errs                      chan error     // a server that stopped unexpectedly
	wg                        sync.WaitGroup // background goroutines
}

// New builds everything but starts nothing.
func New(cfg *config.Config, version string) (*App, error) {
	a := &App{cfg: cfg, version: version, errs: make(chan error, 3), started: time.Now(), fileWeight: map[string]int{}}

	// The top-level backends are the catch-all route; each configured route
	// is a group of its own, with its own balancer.
	all := append([]config.Route{{Algorithm: cfg.Algorithm, Backends: cfg.Backends, Allow: cfg.Allow, Users: cfg.Users}}, cfg.Routes...)
	var routes []proxy.Route
	for i, rc := range all {
		if len(rc.Backends) == 0 {
			continue // no catch-all: requests matching no route get a 404
		}
		policy, err := access.NewPolicy(rc.Name, rc.Allow, rc.Users)
		if err != nil {
			return nil, err
		}
		rt := proxy.Route{Name: rc.Name, Hosts: rc.Host, Path: rc.Path, StripPrefix: rc.StripPrefix, Access: policy}
		for _, bc := range rc.Backends {
			u, err := url.Parse(bc.URL)
			if err != nil {
				return nil, fmt.Errorf("backend %q: %w", bc.Name, err)
			}
			b := balancer.NewBackend(bc.Name, u, bc.WeightOrDefault())
			b.Platform, b.Notes = bc.Platform, bc.Notes
			a.fileWeight[b.Name] = bc.WeightOrDefault()
			if i > 0 {
				b.Route, b.HealthPath = rc.Name, rc.HealthPath
			}
			rt.Backends = append(rt.Backends, b)
			a.Backends = append(a.Backends, b)
		}
		if rt.Balancer, err = balancer.New(rc.Algorithm, rt.Backends); err != nil {
			return nil, err
		}
		routes = append(routes, rt)
		a.Routes = append(a.Routes, admin.RouteInfo{
			Name: rt.Name, Hosts: rt.Hosts, Path: rt.Path, StripPrefix: rt.StripPrefix, Backends: names(rt.Backends),
			Allow: policy.AllowString(), Users: policy.Users(),
		})
	}

	a.checker = health.NewChecker(a.Backends, cfg.HealthCheck)
	a.handler = proxy.NewRouter(routes, proxy.Options{
		MaxAttempts:     cfg.Proxy.MaxAttempts,
		ConnectTimeout:  cfg.Proxy.ConnectTimeout,
		ResponseTimeout: max(cfg.Proxy.ResponseTimeout, 0), // negative = no limit
		ClientTimeout:   max(cfg.Proxy.ClientTimeout, 0),
		MaxBodySize:     int64(cfg.Proxy.MaxBodySize),
		AccessLog:       cfg.Log.Access,
		OnFailure:       a.checker.ReportFailure, // passive health checks
	})
	a.proxy = &http.Server{
		Handler: a.handler,
		// Protects against clients that send headers very slowly to tie up
		// the server (the "Slowloris" attack).
		ReadHeaderTimeout: 10 * time.Second,
		// Close connections a client keeps open but idle.
		IdleTimeout: 2 * time.Minute,
	}

	if cfg.HTTPS.Enabled() {
		if err := a.setupHTTPS(a.proxy.Handler); err != nil {
			return nil, err
		}
	}
	warnPlainPasswords(cfg)

	mode, err := control.ParseMode(cfg.Control.Mode)
	if err != nil {
		return nil, err
	}
	a.advisor, a.model = buildAdvisor(cfg.Control)
	a.Control = control.New(a.Backends, a.advisor, control.Settings{
		Mode:         mode,
		Interval:     cfg.Control.Interval,
		MinScale:     cfg.Control.MinScale,
		Cooldown:     cfg.Control.Cooldown,
		Thresholds:   Thresholds(cfg.Control.Rules),
		Policy:       cfg.Control.Policy,
		FeedbackFile: cfg.Control.FeedbackFile,
	})
	a.restoreState()

	a.admin = &http.Server{
		Handler: admin.NewHandler(a.Backends, a.Control, admin.Options{
			Version: version, Token: cfg.Admin.Token, AllowedHosts: cfg.Admin.AllowedHosts, Routes: a.Routes,
			Metrics: a.writeMetrics, OnChange: a.saveState,
		}),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second,
	}
	return a, nil
}

// Start opens both ports and starts every background job. Errors like
// "port already in use" are returned here instead of crashing later.
func (a *App) Start(ctx context.Context) error {
	var err error
	if a.proxyLn, err = net.Listen("tcp", a.cfg.Listen); err != nil {
		return fmt.Errorf("load balancer port: %w", err)
	}
	if a.adminLn, err = net.Listen("tcp", a.cfg.Admin.Listen); err != nil {
		a.proxyLn.Close()
		return fmt.Errorf("admin port: %w", err)
	}
	if a.https != nil {
		if a.httpsLn, err = net.Listen("tcp", a.cfg.HTTPS.Listen); err != nil {
			a.proxyLn.Close()
			a.adminLn.Close()
			return fmt.Errorf("https port: %w", err)
		}
	}

	ctx, a.cancel = context.WithCancel(ctx)
	if a.model != nil {
		// Check and load the model in the background: it can take a minute,
		// and the load balancer should serve traffic right away.
		a.goRun(func() {
			checkCtx, cancel := context.WithTimeout(ctx, 3*time.Minute)
			defer cancel()
			if err := a.model.Check(checkCtx); err != nil && ctx.Err() == nil {
				log.Printf("control: WARNING: %v", err)
			}
		})
	}

	a.goRun(func() { a.checker.Run(ctx) })
	a.goRun(func() { a.Control.Run(ctx) })
	a.serve("load balancer", a.proxy, a.proxyLn)
	a.serve("admin API", a.admin, a.adminLn)
	if a.https != nil {
		a.goRun(func() {
			// ServeTLS (not Serve) also turns on HTTP/2.
			if err := a.https.ServeTLS(a.httpsLn, "", ""); err != nil && !errors.Is(err, http.ErrServerClosed) {
				a.errs <- fmt.Errorf("https stopped: %w", err)
			}
		})
	}

	plural := "s"
	if len(a.Backends) == 1 {
		plural = ""
	}
	log.Printf("unilb %s: load balancer on %s with %d backend%s (%s), admin on %s",
		a.version, a.proxyLn.Addr(), len(a.Backends), plural, a.cfg.Algorithm, a.adminLn.Addr())
	if a.https != nil {
		log.Printf("https on %s", a.httpsLn.Addr())
	}
	log.Printf("control plane: mode=%s advisor=%s every %s", a.cfg.Control.Mode, a.advisor.Name(), a.cfg.Control.Interval)
	if !config.IsLoopback(a.cfg.Admin.Listen) && a.cfg.Admin.Token == "" {
		log.Printf("WARNING: the admin API on %s has no token (admin.insecure is set)", a.cfg.Admin.Listen)
	}
	return nil
}

func names(backends []*balancer.Backend) []string {
	out := make([]string, len(backends))
	for i, b := range backends {
		out[i] = b.Name
	}
	return out
}

func (a *App) goRun(f func()) {
	a.wg.Add(1)
	go func() { defer a.wg.Done(); f() }()
}

func (a *App) serve(name string, srv *http.Server, ln net.Listener) {
	a.goRun(func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			a.errs <- fmt.Errorf("%s stopped: %w", name, err)
		}
	})
}

// Errors reports a server that stopped on its own (it should never happen).
func (a *App) Errors() <-chan error { return a.errs }

// ProxyAddr and AdminAddr are the real addresses (useful with port ":0",
// which lets the OS pick a free port, as the tests do).
func (a *App) ProxyAddr() string { return a.proxyLn.Addr().String() }
func (a *App) AdminAddr() string { return a.adminLn.Addr().String() }

// Shutdown stops accepting new connections, lets requests in flight finish
// (until ctx expires), then stops the background jobs.
func (a *App) Shutdown(ctx context.Context) error {
	err := errors.Join(a.proxy.Shutdown(ctx), a.shutdownHTTPS(ctx), a.admin.Shutdown(ctx))
	a.cancel()
	done := make(chan struct{})
	go func() { a.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-ctx.Done():
		err = errors.Join(err, ctx.Err())
	}
	return err
}

// buildAdvisor creates the "brain" chosen in the config. It also returns
// the model (if any), so Start can load it in the background.
func buildAdvisor(c config.Control) (control.Advisor, *control.Ollama) {
	rules := control.Rules{Thresholds: Thresholds(c.Rules)}
	if c.Advisor != "ollama" {
		return rules, nil
	}
	effort, _ := control.ParseEffort(c.Ollama.Effort) // already validated
	ai := control.NewOllama(c.Ollama.URL, c.Ollama.Model, effort, c.Ollama.Timeout)
	if c.Ollama.Fallback == "rules" {
		return control.WithFallback{Primary: ai, Fallback: rules}, ai
	}
	return ai, ai
}

// Thresholds converts the config section into the control package's type.
func Thresholds(r config.Rules) control.Thresholds {
	return control.Thresholds{
		MinSamples:   r.MinSamples,
		SlowRatio:    r.SlowRatio,
		RecoverRatio: r.RecoverRatio,
		MaxErrorRate: r.MaxErrorRate,
		ProbeAfter:   r.ProbeAfter,
	}
}
