package app

import (
	"bytes"
	"log"
	"net"
	"net/http"
	"strings"

	"github.com/guy-uy/unilb/internal/certs"
	"github.com/guy-uy/unilb/internal/config"
)

// setupHTTPS adds HTTPS next to the plain one. Both serve the
// same apps; the plain one sends visitors on to HTTPS (unless redirect is
// off) and hands out the local CA's certificate.
func (a *App) setupHTTPS(apps http.Handler) error {
	h := a.cfg.HTTPS
	var mgr *certs.Manager
	if h.CertFile != "" {
		var err error
		if mgr, err = certs.NewFiles(h.CertFile, h.KeyFile); err != nil {
			return err
		}
	} else {
		ca, created, err := certs.LoadOrCreate(a.cfg.DataDir)
		if err != nil {
			return err
		}
		a.CA = ca
		if created {
			log.Printf("https: made a local certificate authority in %s (install %s on your devices; keep %s private)",
				a.cfg.DataDir, certs.CertFile, certs.KeyFile)
		}
		names, anyName := signableNames(a.cfg)
		mgr = certs.NewLocal(ca, names, anyName)
	}

	a.httpsSide = &side{handler: apps, tls: mgr.TLSConfig()}
	plain := apps
	if h.Redirects() {
		plain = redirectToHTTPS(a.httpsPortNumber)
	}
	if a.CA != nil {
		plain = a.CA.Trust(plain)
	}
	a.proxySide.handler = plain
	return nil
}

// signableNames lists the names the local CA may sign: every route's hosts
// and https.hosts. When some requests can reach any name (the catch-all,
// or a route without a host), any home name may be signed too.
func signableNames(cfg *config.Config) (names []string, anyHomeName bool) {
	names = append(names, cfg.HTTPS.Hosts...)
	anyHomeName = len(cfg.Backends) > 0
	for _, r := range cfg.Routes {
		names = append(names, r.Host...)
		if len(r.Host) == 0 {
			anyHomeName = true
		}
	}
	return names, anyHomeName
}

// redirectToHTTPS sends every request to the same address on HTTPS.
// 307 keeps the method (a POST stays a POST) and isn't cached for good, so
// turning HTTPS off again later just works.
func redirectToHTTPS(port func() string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host := r.Host
		if h, _, err := net.SplitHostPort(host); err == nil {
			host = h
		}
		host = strings.Trim(host, "[]")
		if host == "" {
			http.Error(w, "this address only works over HTTPS", http.StatusBadRequest)
			return
		}
		if p := port(); p != "443" {
			host = net.JoinHostPort(host, p)
		} else if strings.Contains(host, ":") {
			host = "[" + host + "]" // an IPv6 address
		}
		http.Redirect(w, r, "https://"+host+r.URL.RequestURI(), http.StatusTemporaryRedirect)
	})
}

// httpsPortNumber is the port HTTPS really listens on (known after Start).
func (a *App) httpsPortNumber() string {
	addr := a.cfg.HTTPS.Listen
	if a.httpsPort != nil {
		addr = a.HTTPSAddr()
	}
	_, port, _ := net.SplitHostPort(addr)
	return port
}

// HTTPSAddr is where HTTPS listens, or "" when it's off.
func (a *App) HTTPSAddr() string {
	if a.httpsPort == nil {
		return ""
	}
	return a.httpsPort.ln.Addr().String()
}

// quietHandshakes drops "TLS handshake error" lines: every device that
// doesn't trust the CA yet, and every scanner, would print one. Other
// server errors still reach the log.
type quietHandshakes struct{}

func (quietHandshakes) Write(p []byte) (int, error) {
	if !bytes.Contains(p, []byte("TLS handshake error")) {
		log.Print(strings.TrimSpace(string(p)))
	}
	return len(p), nil
}

// warnPlainPasswords points out passwords that would cross the network
// unencrypted.
func warnPlainPasswords(cfg *config.Config) {
	if cfg.HTTPS.Enabled() {
		return
	}
	var apps []string
	if len(cfg.Users) > 0 && len(cfg.Backends) > 0 {
		apps = append(apps, "the default backends")
	}
	for _, r := range cfg.Routes {
		if len(r.Users) > 0 {
			apps = append(apps, r.Name)
		}
	}
	if len(apps) > 0 {
		log.Printf("WARNING: %s ask for a password over plain HTTP, which others on the network can read. Turn on HTTPS: -https, or https.listen in the config",
			strings.Join(apps, ", "))
	}
}
