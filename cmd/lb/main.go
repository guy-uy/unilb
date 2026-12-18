// Command lb is the Universal Load Balancer.
//
//	go run ./cmd/lb -config config.yaml
package main

import (
	"context"
	"errors"
	"flag"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"syscall"
	"time"

	"universal-lb/internal/admin"
	"universal-lb/internal/balancer"
	"universal-lb/internal/config"
	"universal-lb/internal/control"
	"universal-lb/internal/health"
	"universal-lb/internal/proxy"
)

func main() {
	configPath := flag.String("config", "config.yaml", "path to the config file")
	flag.Parse()

	// 1. Load settings.
	cfg, err := config.Load(*configPath)
	if err != nil {
		log.Fatal(err)
	}

	// 2. Turn the config entries into Backend objects.
	backends := make([]*balancer.Backend, 0, len(cfg.Backends))
	for _, bc := range cfg.Backends {
		u, _ := url.Parse(bc.URL) // already validated in config.Load
		b := balancer.NewBackend(bc.Name, u, bc.WeightOrDefault())
		b.Platform, b.Notes = bc.Platform, bc.Notes
		backends = append(backends, b)
	}

	// 3. ctx is cancelled when you press Ctrl+C (SIGINT) or the OS asks us
	// to stop (SIGTERM, e.g. Docker stopping the container).
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// 4. Start health checks in the background. `go` starts a goroutine:
	// the function runs concurrently while main continues.
	checker := health.NewChecker(backends, cfg.HealthCheck)
	go checker.Run(ctx)

	// 5. Wire the pieces: algorithm -> proxy -> HTTP server.
	algo, err := balancer.New(cfg.Algorithm, backends)
	if err != nil {
		log.Fatal(err)
	}
	handler := proxy.New(algo, backends, proxy.Options{
		MaxAttempts:    cfg.Proxy.MaxAttempts,
		ConnectTimeout: cfg.Proxy.ConnectTimeout,
		OnFailure:      checker.ReportFailure, // passive health checks
	})
	server := &http.Server{
		Addr:    cfg.Listen,
		Handler: handler,
		// Protects against clients that open a connection and send headers
		// very slowly to tie up the server (the "Slowloris" attack).
		ReadHeaderTimeout: 10 * time.Second,
	}

	go func() {
		log.Printf("load balancer listening on %s with %d backends (%s)", cfg.Listen, len(backends), cfg.Algorithm)
		if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatal(err)
		}
	}()

	// 6. The control plane: looks at the stats every few seconds and
	// suggests (or makes) traffic adjustments.
	mode, _ := control.ParseMode(cfg.Control.Mode) // already validated in config.Load
	advisor := buildAdvisor(ctx, cfg.Control)
	ctrl := control.New(backends, advisor, control.Settings{
		Mode:     mode,
		Interval: cfg.Control.Interval,
		MinScale: cfg.Control.MinScale,
		Cooldown: cfg.Control.Cooldown,

		Thresholds:   thresholds(cfg.Control.Rules),
		Policy:       cfg.Control.Policy,
		FeedbackFile: cfg.Control.FeedbackFile,
	})
	go ctrl.Run(ctx)
	log.Printf("control plane: mode=%s advisor=%s every %s", mode, advisor.Name(), cfg.Control.Interval)

	// 7. The admin API (control panel) on its own port.
	adminServer := &http.Server{
		Addr:              cfg.Admin.Listen,
		Handler:           admin.NewHandler(backends, ctrl),
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() {
		log.Printf("admin API listening on %s", cfg.Admin.Listen)
		if err := adminServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatal(err)
		}
	}()

	// 8. Wait here until Ctrl+C, then shut down gracefully:
	// stop accepting new requests but let in-flight ones finish (up to 10s).
	<-ctx.Done()
	log.Println("shutting down...")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := server.Shutdown(shutdownCtx); err != nil {
		log.Printf("shutdown error: %v", err)
	}
	if err := adminServer.Shutdown(shutdownCtx); err != nil {
		log.Printf("admin shutdown error: %v", err)
	}
	log.Println("bye")
}

// buildAdvisor creates the "brain" chosen in the config.
func buildAdvisor(ctx context.Context, c config.Control) control.Advisor {
	rules := control.Rules{Thresholds: thresholds(c.Rules)}
	if c.Advisor != "ollama" {
		return rules
	}

	effort, _ := control.ParseEffort(c.Ollama.Effort) // already validated
	ai := control.NewOllama(c.Ollama.URL, c.Ollama.Model, effort, c.Ollama.Timeout)

	// Check the model in the background: loading it can take a minute, and
	// the load balancer should start serving traffic right away.
	go func() {
		checkCtx, cancel := context.WithTimeout(ctx, 3*time.Minute)
		defer cancel()
		if err := ai.Check(checkCtx); err != nil {
			log.Printf("control: WARNING: %v", err)
		}
	}()

	if c.Ollama.Fallback == "rules" {
		return control.WithFallback{Primary: ai, Fallback: rules}
	}
	return ai
}

// thresholds converts the config section into the control package's type.
func thresholds(r config.Rules) control.Thresholds {
	return control.Thresholds{
		MinSamples:   r.MinSamples,
		SlowRatio:    r.SlowRatio,
		RecoverRatio: r.RecoverRatio,
		MaxErrorRate: r.MaxErrorRate,
		ProbeAfter:   r.ProbeAfter,
	}
}
