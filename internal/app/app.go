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
	"sync/atomic"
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

	// On a reload, backends shared with the running App must not change
	// until the new App has started: if it fails, the running one stays as
	// it was. Changes to them wait here (see change and commit).
	shared    map[*balancer.Backend]bool
	deferred  []func()
	statePath string // "" = don't save
	saved     state.State
	stateMu   sync.Mutex

	proxyLn, adminLn, httpsLn net.Listener
	ports                     map[string]*sharedListener // "proxy", "admin", "https"
	views                     []*view                    // this App's side of each port
	owned                     map[*sharedListener]bool   // ports to close at Shutdown
	reloader                  atomic.Pointer[func() error]
	started                   time.Time
	cancel                    context.CancelFunc
	errs                      chan error     // a server that stopped unexpectedly
	wg                        sync.WaitGroup // background goroutines
}

// New builds everything but starts nothing.
func New(cfg *config.Config, version string) (*App, error) { return build(cfg, version, nil) }

// build makes an App. On a reload, prev is the running one: backends that
// didn't change are taken over, with their health, stats and AI scale.
func build(cfg *config.Config, version string, prev *App) (*App, error) {
	a := &App{cfg: cfg, version: version, errs: make(chan error, 3), started: time.Now(), fileWeight: map[string]int{},
		ports: map[string]*sharedListener{}, owned: map[*sharedListener]bool{}}
	if prev != nil {
		a.errs, a.started = prev.errs, prev.started // one error channel and uptime across reloads
		a.reloader.Store(prev.reloader.Load())
	}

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
			if i > 0 {
				b.Route, b.HealthPath = rc.Name, rc.HealthPath
			}
			if same := prev.sameBackend(b); same != nil {
				b = same
				if a.shared == nil {
					a.shared = map[*balancer.Backend]bool{}
				}
				a.shared[b] = true
				w := bc.WeightOrDefault()
				a.change(b, func() { b.SetWeight(w); b.SetLocked(false) }) // restoreState may put back saved values
			}
			a.fileWeight[b.Name] = bc.WeightOrDefault()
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
	if prev != nil {
		a.handler.CarryCounts(prev.handler)
	}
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
	a.restoreState(prev == nil)

	a.admin = &http.Server{
		Handler: admin.NewHandler(a.Backends, a.Control, admin.Options{
			Version: version, Token: cfg.Admin.Token, AllowedHosts: cfg.Admin.AllowedHosts, Routes: a.Routes,
			Metrics: a.writeMetrics, OnChange: a.saveState, Reload: a.reload,
		}),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second,
	}
	return a, nil
}

// Start opens the ports and starts every background job. Errors like
// "port already in use" are returned here instead of crashing later.
func (a *App) Start(ctx context.Context) error { return a.start(ctx, nil) }

// start is Start; on a reload, prev's ports are taken over when their
// address didn't change, so they never close.
func (a *App) start(ctx context.Context, prev *App) error {
	var opened, taken []*sharedListener
	undo := func() {
		for _, s := range opened {
			s.Close()
		}
		for _, s := range taken { // give them back
			prev.owned[s] = true
		}
	}
	open := func(kind, addr, what string) (net.Listener, error) {
		if prev != nil {
			if s := prev.ports[kind]; s != nil && s.addr == addr {
				delete(prev.owned, s)
				taken = append(taken, s)
				a.ports[kind], a.owned[s] = s, true
				v := s.view()
				a.views = append(a.views, v)
				return v, nil
			}
		}
		s, err := listenShared(addr)
		if err != nil {
			undo()
			return nil, fmt.Errorf("%s port: %w", what, err)
		}
		opened = append(opened, s)
		a.ports[kind], a.owned[s] = s, true
		v := s.view()
		a.views = append(a.views, v)
		return v, nil
	}
	var err error
	if a.proxyLn, err = open("proxy", a.cfg.Listen, "load balancer"); err != nil {
		return err
	}
	if a.adminLn, err = open("admin", a.cfg.Admin.Listen, "admin"); err != nil {
		return err
	}
	if a.https != nil {
		if a.httpsLn, err = open("https", a.cfg.HTTPS.Listen, "https"); err != nil {
			return err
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

	if prev != nil {
		return nil // a reload: the Runner says what changed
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
	for s := range a.owned { // ports handed to a newer App aren't in owned
		s.Close()
	}
	return err
}

// change applies f to b now, or, if b is shared with the running App,
// once this App has started (commit).
func (a *App) change(b *balancer.Backend, f func()) {
	if a.shared[b] {
		a.deferred = append(a.deferred, f)
		return
	}
	f()
}

// commit applies the changes that waited for this App to start.
func (a *App) commit() {
	for _, f := range a.deferred {
		f()
	}
	a.deferred = nil
}

// sameBackend returns prev's backend that b replaces unchanged, or nil.
// Anything different (address, route, health page, labels) makes a new one.
func (prev *App) sameBackend(b *balancer.Backend) *balancer.Backend {
	if prev == nil {
		return nil
	}
	for _, old := range prev.Backends {
		if old.Name == b.Name && old.URL.String() == b.URL.String() && old.Route == b.Route &&
			old.HealthPath == b.HealthPath && old.Platform == b.Platform && old.Notes == b.Notes {
			return old
		}
	}
	return nil
}

// reload is POST /reload on the admin API.
func (a *App) reload() error {
	if f := a.reloader.Load(); f != nil {
		return (*f)()
	}
	return errors.New("reload isn't available here")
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
