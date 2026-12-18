// Command lb is the Universal Load Balancer.
//
//	lb -config config.yaml      run it
//	lb -version                 print the version
//	lb -healthcheck             exit 0 if the running LB is alive (for Docker)
package main

import (
	"cmp"
	"context"
	"flag"
	"fmt"
	"log"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"runtime/debug"
	"syscall"
	"time"
	// Embeds the time zone database (~450 KB) so TZ=Europe/Paris works
	// everywhere, even in minimal containers and on Windows.
	_ "time/tzdata"

	"universal-lb/internal/app"
	"universal-lb/internal/config"
)

// version is set at build time by the release pipeline:
//
//	go build -ldflags "-X main.version=v1.2.3" ./cmd/lb
var version = "dev"

func main() {
	configPath := flag.String("config", cmp.Or(os.Getenv("ULB_CONFIG"), "config.yaml"), "path to the config file (or set ULB_CONFIG)")
	showVersion := flag.Bool("version", false, "print the version and exit")
	healthcheck := flag.Bool("healthcheck", false, "check that the running load balancer is alive, then exit 0 (yes) or 1 (no)")
	flag.Parse()

	if *showVersion {
		fmt.Println(fullVersion())
		return
	}

	cfg, err := config.Load(*configPath)
	if err != nil {
		log.Fatal(err)
	}
	if *healthcheck {
		os.Exit(checkHealth(cfg.Admin.Listen))
	}
	if cfg.Log.Format == "json" {
		// One JSON object per line: easy for Docker, Loki or CloudWatch to
		// parse. slog.SetDefault also routes every log.Printf through it.
		slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stderr, nil)))
	}

	// ctx is cancelled on Ctrl+C (SIGINT) or when the system asks us to stop
	// (SIGTERM: what Docker, systemd and Kubernetes send).
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Policies like "09:00-18:00" are read in this time zone. Containers
	// default to UTC: set TZ (e.g. TZ=America/New_York) to use yours.
	zone, _ := time.Now().Zone()
	log.Printf("time zone: %s (%s), local time %s: policy hours use this clock",
		cmp.Or(os.Getenv("TZ"), "system default"), zone, time.Now().Format("15:04"))

	lb, err := app.New(cfg, fullVersion())
	if err != nil {
		log.Fatal(err)
	}
	if err := lb.Start(ctx); err != nil {
		log.Fatal(err)
	}

	exitCode := 0
	select {
	case <-ctx.Done():
		log.Println("shutting down: finishing requests in flight (up to 15s)...")
	case err := <-lb.Errors():
		log.Printf("fatal: %v", err)
		exitCode = 1
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := lb.Shutdown(shutdownCtx); err != nil {
		log.Printf("shutdown: %v", err)
	}
	log.Println("bye")
	os.Exit(exitCode)
}

// fullVersion is the release version, or the Go module version when built
// with `go install`, or "dev" for a local build.
func fullVersion() string {
	if version != "dev" {
		return version
	}
	if info, ok := debug.ReadBuildInfo(); ok && info.Main.Version != "" && info.Main.Version != "(devel)" {
		return info.Main.Version
	}
	return version
}

// checkHealth asks the admin API's /healthz. The container image has no
// shell and no curl (less to attack), so the binary checks itself.
func checkHealth(adminListen string) int {
	host, port, err := net.SplitHostPort(adminListen)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if ip := net.ParseIP(host); host == "" || (ip != nil && ip.IsUnspecified()) {
		host = "127.0.0.1" // ":9090" listens everywhere, including here
	}
	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Get("http://" + net.JoinHostPort(host, port) + "/healthz")
	if err != nil {
		fmt.Fprintln(os.Stderr, "unhealthy:", err)
		return 1
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		fmt.Fprintln(os.Stderr, "unhealthy: status", resp.StatusCode)
		return 1
	}
	return 0
}
