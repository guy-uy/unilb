// Command unilb is UniLB, a lightweight load balancer with an AI co-pilot.
//
//	unilb http://10.0.0.5:3000 http://10.0.0.6:3000   balance these, no file needed
//	unilb -demo                                        try it with built-in backends
//	unilb -route photos.lan=10.0.0.5:2283 -route ...    one address per app
//	unilb -init localhost:3000                         write a starter config.yaml to edit
//	unilb -config config.yaml                          everything from a file
//	unilb -version                                     print the version
//	unilb -healthcheck                                 exit 0 if the running LB is alive (for Docker)
package main

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"strings"
	"syscall"
	"time"
	// Embeds the time zone database (~450 KB) so TZ=Europe/Paris works
	// everywhere, even in minimal containers and on Windows.
	_ "time/tzdata"

	"github.com/guy-uy/unilb/internal/access"
	"github.com/guy-uy/unilb/internal/app"
	"github.com/guy-uy/unilb/internal/certs"
	"github.com/guy-uy/unilb/internal/config"
	"github.com/guy-uy/unilb/internal/demo"
)

// version is set at build time by the release pipeline:
//
//	go build -ldflags "-X main.version=v1.2.3" ./cmd/unilb
var version = "dev"

func main() {
	configPath := flag.String("config", cmp.Or(os.Getenv("UNILB_CONFIG"), "config.yaml"), "path to the config file (or set UNILB_CONFIG)")
	listen := flag.String("listen", "", "address for the proxy, e.g. :80 (default :8080)")
	healthPath := flag.String("health", "", "path the health check asks for (default / for backends given here, /health in a config file)")
	accessLog := flag.Bool("access-log", false, "log every request (or log.access: true in the config file)")
	var routes []config.Route
	flag.Func("route", "send a host or path to its own backends, e.g. photos.home.lan=192.168.1.20:2283 (repeat for each app)", func(s string) error {
		r, err := config.ParseRoute(s)
		routes = append(routes, r)
		return err
	})
	var allow []string
	flag.Func("allow", "who may connect: lan (devices on your network), localhost, or addresses/networks, comma-separated", func(s string) error {
		for e := range strings.SplitSeq(s, ",") {
			allow = append(allow, strings.TrimSpace(e))
		}
		_, err := access.ParseAllow(allow)
		return err
	})
	var httpsAddr string
	flag.Var(httpsFlag{&httpsAddr}, "https", "serve HTTPS too, with certificates from UniLB's local CA (-https=:443 picks the port; default :8443)")
	showToken := flag.Bool("show-token", false, "print the dashboard token (UniLB makes one if the dashboard is reachable from other machines and you set none)")
	hashPw := flag.Bool("hash-password", false, "ask for a password and print the hash to put under users: in the config file")
	initMode := flag.Bool("init", false, "write a starter config file (with the backends given, if any) and exit")
	demoMode := flag.Bool("demo", false, "run three built-in demo backends and send them some traffic")
	showVersion := flag.Bool("version", false, "print the version and exit")
	healthcheck := flag.Bool("healthcheck", false, "check that the running load balancer is alive, then exit 0 (yes) or 1 (no)")
	flag.Usage = usage
	flag.Parse()

	if *showVersion {
		fmt.Println(fullVersion())
		return
	}

	// ctx is cancelled on Ctrl+C (SIGINT) or when the system asks us to stop
	// (SIGTERM: what Docker, systemd and Kubernetes send).
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Backends from the command line: "unilb host:port name=http://host:port ..."
	if *hashPw {
		if err := hashPassword(); err != nil {
			log.Fatal(err)
		}
		return
	}
	o := config.Overrides{Listen: *listen, HealthPath: *healthPath, AccessLog: *accessLog, Routes: routes, Allow: allow, HTTPS: httpsAddr}
	if args := flag.Args(); len(args) > 0 {
		o.Backends = config.ParseBackends(strings.Join(args, ","))
	}
	if *initMode {
		if err := config.WriteStarter(*configPath, o); err != nil {
			log.Fatal(err)
		}
		fmt.Printf("Wrote %s. Edit it, then start UniLB in this folder with:  unilb\n", *configPath)
		return
	}
	if *demoMode {
		if len(o.Backends) > 0 || len(o.Routes) > 0 {
			log.Fatal("-demo brings its own backends: leave out the URLs and routes")
		}
		backends, err := demo.Backends(ctx)
		if err != nil {
			log.Fatal(err)
		}
		o.Backends = backends
	}

	o.ReadOnly = *healthcheck || *showToken
	if o.ReadOnly && len(o.Backends) == 0 {
		// These only need the admin settings. Docker runs them without the
		// container's arguments, so the backends given on the command line
		// ("docker run ... unilb http://a") aren't here: don't let their
		// absence fail the command.
		o.Backends = []config.Backend{{Name: "placeholder", URL: "http://127.0.0.1"}}
		if os.Getenv(config.BackendsEnv) != "" {
			o.Backends = nil // the real list is in the environment
		}
	}
	cfg, err := config.LoadWith(*configPath, o)
	if errors.Is(err, os.ErrNotExist) && !*healthcheck {
		usage() // first run with nothing to balance: show how to start
		os.Exit(2)
	}
	if err != nil {
		log.Fatal(err)
	}
	if *showToken {
		if err := printToken(cfg); err != nil {
			log.Fatal(err)
		}
		return
	}
	// tweak is what UniLB changes on top of the config, at start and on
	// every reload.
	tweak := func(cfg *config.Config) *config.Config {
		if *demoMode {
			cfg.Algorithm = "weighted_round_robin" // so cloud-vm's weight 2 shows
		}
		cfg.Ephemeral = *demoMode // the demo's backends shouldn't leave saved settings behind
		if *demoMode && cfg.HTTPS.Enabled() {
			off := false
			cfg.HTTPS.Redirect = &off // the demo's own traffic uses plain HTTP
		}
		return cfg
	}
	cfg = tweak(cfg)
	if *healthcheck {
		os.Exit(checkHealth(cfg.Admin.Listen))
	}
	if cfg.Log.Format == "json" {
		// One JSON object per line: easy for Docker, Loki or CloudWatch to
		// parse. slog.SetDefault also routes every log.Printf through it.
		slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stderr, nil)))
	}

	// Policies like "09:00-18:00" are read in this time zone. Containers
	// default to UTC: set TZ (e.g. TZ=America/New_York) to use yours.
	zone, _ := time.Now().Zone()
	log.Printf("time zone: %s (%s), local time %s: policy hours use this clock",
		cmp.Or(os.Getenv("TZ"), "system default"), zone, time.Now().Format("15:04"))

	lb, err := app.New(cfg, fullVersion())
	if err != nil {
		log.Fatal(err)
	}
	// The runner swaps in a new configuration without closing the ports.
	runner := app.NewRunner(ctx, lb, func() (*config.Config, error) {
		cfg, err := config.LoadWith(*configPath, o)
		if err != nil {
			return nil, err
		}
		return tweak(cfg), nil
	})
	if err := lb.Start(ctx); err != nil {
		log.Fatal(err)
	}
	if cfg.Admin.TokenMade {
		// Where to find it, not the token itself: logs get copied around.
		log.Printf("dashboard token: UniLB made one, kept in %s. To see it, run: unilb -show-token (in Docker: docker exec CONTAINER unilb -show-token)",
			filepath.Join(cfg.DataDir, config.TokenFile))
	}
	proxyURL := displayURL(lb.ProxyAddr())
	if cfg.Log.Format == "text" {
		banner(cfg, lb, *demoMode)
	}
	if *demoMode {
		go demo.Traffic(ctx, proxyURL, 12)
	}
	// Saving the config file applies it: no restart needed.
	if _, err := os.Stat(*configPath); err == nil && !*demoMode {
		go runner.Watch(ctx, *configPath, 2*time.Second)
	}
	hup := make(chan os.Signal, 1)
	signal.Notify(hup, syscall.SIGHUP) // the usual "reload" signal; never sent on Windows

	exitCode := 0
wait:
	for {
		select {
		case <-ctx.Done():
			log.Println("shutting down: finishing requests in flight (up to 15s)...")
			break wait
		case <-hup:
			if err := runner.Reload(); err != nil {
				log.Printf("config: %v", err)
			}
		case err := <-runner.Errors():
			log.Printf("fatal: %v", err)
			exitCode = 1
			break wait
		}
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := runner.Shutdown(shutdownCtx); err != nil {
		log.Printf("shutdown: %v", err)
	}
	log.Println("bye")
	os.Exit(exitCode)
}

func usage() {
	fmt.Fprint(flag.CommandLine.Output(), `UniLB: a lightweight load balancer with an AI co-pilot you supervise.

Usage:
  unilb [flags] BACKEND...        balance traffic across these backends
  unilb -route HOST=BACKEND ...    one address per app (HOST/PATH=... or /PATH=... too)
  unilb -allow lan ...            only devices on your network may connect
  unilb -show-token               print the dashboard token
  unilb -hash-password            make a password hash for users: in the config
  unilb -https ...                HTTPS too, with certificates from UniLB's own CA
  unilb -demo                     try it with three built-in backends
  unilb -init [BACKEND...]        write a starter config.yaml to edit
  unilb                           start from config.yaml in this folder

A BACKEND is a URL, optionally named: localhost:3000, http://10.0.0.5,
web-2=https://10.0.0.6:8443. Settings not given here come from the
config file if there is one (see config.yaml), then sane defaults.

Flags:
`)
	flag.PrintDefaults()
}

// banner tells a human where everything is, in plain words. With JSON logs
// (containers, log shippers) it's skipped: the startup log line says the same.
func banner(cfg *config.Config, lb *app.App, demoMode bool) {
	proxyURL, adminURL := displayURL(lb.ProxyAddr()), displayURL(lb.AdminAddr())
	lock := ""
	if cfg.Admin.Token != "" {
		lock = "  (token required)"
		if cfg.Admin.TokenMade {
			lock = "  (token: unilb -show-token)"
		}
	}
	ai := "off"
	if cfg.Control.Mode != "off" {
		ai = cfg.Control.Mode + " mode, " + cfg.Control.Advisor + " advisor"
	}
	fmt.Fprintf(os.Stderr, `
  UniLB %s is running

  Proxy       %s
  Dashboard   %s%s
  Backends    %d, %s
  AI          %s
`, fullVersion(), proxyURL, adminURL, lock, backendCount(cfg), strings.ReplaceAll(cfg.Algorithm, "_", " "), ai)
	if addr := lb.HTTPSAddr(); addr != "" {
		note := "your certificate"
		if lb.CA != nil {
			note = "local CA"
		}
		if cfg.HTTPS.Redirects() {
			note += "; http:// visitors are sent here"
		}
		fmt.Fprintf(os.Stderr, "  HTTPS       %s  (%s)\n", strings.Replace(displayURL(addr), "http://", "https://", 1), note)
	}
	if lb.CA != nil {
		fmt.Fprintf(os.Stderr, "  Trust it    on each device, open %s%s once\n", lanURL(lb.ProxyAddr()), certs.TrustPath)
		fmt.Fprintf(os.Stderr, "              fingerprint starts %s\n", lb.CA.ShortFingerprint())
	}
	if len(cfg.Backends) > 0 {
		if note := accessNote(cfg.Allow, cfg.Users); note != "" {
			fmt.Fprintf(os.Stderr, "  Access      %s\n", strings.Trim(note, " ()"))
		}
	}
	for i, r := range cfg.Routes {
		label := "Routes"
		if i > 0 {
			label = ""
		}
		var names []string
		for _, b := range r.Backends {
			names = append(names, b.Name)
		}
		fmt.Fprintf(os.Stderr, "  %-11s %s -> %s%s\n", label, r.Name, strings.Join(names, ", "), accessNote(r.Allow, r.Users))
	}
	if len(cfg.Routes) > 0 && len(cfg.Backends) == 0 {
		fmt.Fprintf(os.Stderr, "  %-11s anything else gets a 404\n", "")
	}
	if demoMode {
		fmt.Fprintln(os.Stderr, "\n  Demo: sending about 12 requests a second. Open the dashboard!")
	}
	fmt.Fprintln(os.Stderr, "\n  Press Ctrl+C to stop.")
	fmt.Fprintln(os.Stderr)
}

// accessNote describes who may use an app, like " (lan only, password)".
func accessNote(allow []string, users map[string]string) string {
	var bits []string
	if list, err := access.ParseAllow(allow); err == nil && list != nil {
		bits = append(bits, list.String()+" only")
	}
	if len(users) > 0 {
		bits = append(bits, "password")
	}
	if len(bits) == 0 {
		return ""
	}
	return " (" + strings.Join(bits, ", ") + ")"
}

// backendCount counts the backends of every route.
func backendCount(cfg *config.Config) int {
	n := len(cfg.Backends)
	for _, r := range cfg.Routes {
		n += len(r.Backends)
	}
	return n
}

// lanURL is the plain-HTTP address other devices can use: the machine's
// network address rather than localhost, when UniLB listens on the network.
func lanURL(addr string) string {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return displayURL(addr)
	}
	if ip := net.ParseIP(host); host == "" || (ip != nil && ip.IsUnspecified()) {
		if lan := lanIP(); lan != "" {
			return "http://" + net.JoinHostPort(lan, port)
		}
	}
	return displayURL(addr)
}

// lanIP is this machine's first private IPv4 address, like 192.168.1.10.
func lanIP() string {
	addrs, _ := net.InterfaceAddrs()
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && n.IP.To4() != nil && n.IP.IsPrivate() {
			return n.IP.String()
		}
	}
	return ""
}

// httpsFlag is -https (on, port 8443) or -https=ADDRESS.
type httpsFlag struct{ addr *string }

func (f httpsFlag) IsBoolFlag() bool { return true }
func (f httpsFlag) String() string {
	if f.addr == nil {
		return ""
	}
	return *f.addr
}
func (f httpsFlag) Set(s string) error {
	switch s {
	case "true":
		*f.addr = ":8443"
	case "false":
		*f.addr = ""
	default:
		if _, _, err := net.SplitHostPort(s); err != nil {
			return fmt.Errorf("want an address like :443 or :8443, got %q", s)
		}
		*f.addr = s
	}
	return nil
}

// displayURL turns a listen address into a link that works in a browser:
// "[::]:8080" listens everywhere, so localhost reaches it.
func displayURL(addr string) string {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return addr
	}
	if ip := net.ParseIP(host); host == "" || (ip != nil && ip.IsUnspecified()) {
		host = "localhost"
	}
	return "http://" + net.JoinHostPort(host, port)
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

// printToken prints the dashboard token alone, so scripts can use it.
func printToken(cfg *config.Config) error {
	token := cfg.Admin.Token
	if token == "" {
		var err error
		if token, err = config.SavedToken(cfg.DataDir); err != nil {
			return err
		}
	}
	switch {
	case token != "":
		fmt.Println(token)
	case config.IsLoopback(cfg.Admin.Listen):
		fmt.Fprintln(os.Stderr, "No token: the dashboard only listens on this computer, so it doesn't need one.")
	default:
		return fmt.Errorf("no token in %s yet: start UniLB first (a service may use another folder: set %s to it)", cfg.DataDir, config.DataDirEnv)
	}
	return nil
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
