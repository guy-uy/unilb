// Package admin is the load balancer's control panel: a small HTTP API on a
// separate port to look at live stats and change settings while running.
//
// This is the "manual control" half of the project: whatever the control
// plane (and later the AI) does, a human can always see it and override it here.
//
//	GET  /backends                         -> every backend with its stats
//	PUT  /backends/{name}/weight           -> change a weight    {"weight": 2}
//	PUT  /backends/{name}/lock             -> lock / unlock      {"locked": true}
//	GET  /control                          -> mode, pending suggestions, history
//	PUT  /control/mode                     -> change the mode    {"mode": "auto"}
//	PUT  /control/policy                   -> AI policy text     {"policy": "..."}
//	POST /control/suggestions/{id}/approve -> apply a pending suggestion
//	POST /control/suggestions/{id}/reject  -> discard a pending suggestion
//	GET  /                                 -> the web dashboard
//	GET  /healthz                          -> 200 while the process runs (liveness)
//	GET  /readyz                           -> 200 if at least one backend can take traffic (readiness)
//
// When a token is configured, every endpoint except the dashboard's static
// files and the two health checks needs "Authorization: Bearer <token>".
package admin

import (
	"crypto/sha256"
	"crypto/subtle"
	"embed"
	"encoding/json"
	"io/fs"
	"log"
	"net/http"
	"strconv"
	"strings"

	"github.com/guy-uy/unilb/internal/balancer"
	"github.com/guy-uy/unilb/internal/control"
)

// BackendInfo is what the API shows for one backend.
type BackendInfo struct {
	Name         string            `json:"name"`
	URL          string            `json:"url"`
	Platform     string            `json:"platform,omitempty"`
	Notes        string            `json:"notes,omitempty"`
	Healthy      bool              `json:"healthy"`
	Locked       bool              `json:"locked"`
	Weight       int               `json:"weight"`        // set by you
	Scale        int               `json:"scale"`         // set by the control plane, %
	SharePercent float64           `json:"share_percent"` // % of traffic it gets right now
	Stats        balancer.Snapshot `json:"stats"`
}

// uiFiles is the web dashboard. go:embed copies these files INTO the
// compiled binary, so the load balancer is still a single file to deploy.
//
//go:embed ui
var uiFiles embed.FS

// Options configure the admin API.
type Options struct {
	Version string // shown by /healthz
	Token   string // "" = no authentication (only safe on localhost)
}

// NewHandler returns the admin API as an http.Handler.
func NewHandler(backends []*balancer.Backend, ctrl *control.Controller, opts Options) http.Handler {
	byName := make(map[string]*balancer.Backend, len(backends))
	for _, b := range backends {
		byName[b.Name] = b
	}
	// findBackend reads {name} from the URL; on failure it answers 404 itself.
	findBackend := func(w http.ResponseWriter, r *http.Request) (*balancer.Backend, bool) {
		b, ok := byName[r.PathValue("name")]
		if !ok {
			writeError(w, http.StatusNotFound, "no backend with that name")
		}
		return b, ok
	}

	mux := http.NewServeMux()

	// "GET /backends" means: only GET requests to exactly /backends.
	mux.HandleFunc("GET /backends", func(w http.ResponseWriter, r *http.Request) {
		shares := balancer.Shares(backends)
		out := make([]BackendInfo, 0, len(backends))
		for _, b := range backends {
			out = append(out, BackendInfo{
				Name:         b.Name,
				URL:          b.URL.String(),
				Platform:     b.Platform,
				Notes:        b.Notes,
				Healthy:      b.Healthy(),
				Locked:       b.Locked(),
				Weight:       b.Weight(),
				Scale:        b.Scale(),
				SharePercent: shares[b],
				Stats:        b.Stats.Snapshot(),
			})
		}
		writeJSON(w, http.StatusOK, out)
	})

	// {name} is a wildcard: /backends/server-2/weight gives name = "server-2".
	mux.HandleFunc("PUT /backends/{name}/weight", func(w http.ResponseWriter, r *http.Request) {
		b, ok := findBackend(w, r)
		if !ok {
			return
		}
		var body struct {
			Weight *int `json:"weight"` // pointer: so we can tell "missing" from 0
		}
		if !readJSON(w, r, &body) || body.Weight == nil {
			writeError(w, http.StatusBadRequest, `send JSON like {"weight": 2}`)
			return
		}
		if *body.Weight < 0 {
			writeError(w, http.StatusBadRequest, "weight can't be negative")
			return
		}
		old := b.Weight()
		b.SetWeight(*body.Weight)
		log.Printf("admin: %s weight %d -> %d", b.Name, old, *body.Weight)
		writeJSON(w, http.StatusOK, map[string]int{"old_weight": old, "weight": *body.Weight})
	})

	// Locking = "control plane, hands off this one". It also resets the scale
	// to 100%, so a locked backend gets exactly the weight you chose.
	mux.HandleFunc("PUT /backends/{name}/lock", func(w http.ResponseWriter, r *http.Request) {
		b, ok := findBackend(w, r)
		if !ok {
			return
		}
		var body struct {
			Locked *bool `json:"locked"`
		}
		if !readJSON(w, r, &body) || body.Locked == nil {
			writeError(w, http.StatusBadRequest, `send JSON like {"locked": true}`)
			return
		}
		b.SetLocked(*body.Locked)
		if *body.Locked {
			b.SetScale(100)
		}
		log.Printf("admin: %s locked=%v", b.Name, *body.Locked)
		writeJSON(w, http.StatusOK, map[string]any{"name": b.Name, "locked": b.Locked(), "scale": b.Scale()})
	})

	mux.HandleFunc("GET /control", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, ctrl.Status())
	})

	mux.HandleFunc("PUT /control/mode", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Mode string `json:"mode"`
		}
		if !readJSON(w, r, &body) {
			writeError(w, http.StatusBadRequest, `send JSON like {"mode": "auto"}`)
			return
		}
		mode, err := control.ParseMode(body.Mode)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		ctrl.SetMode(mode)
		writeJSON(w, http.StatusOK, map[string]control.Mode{"mode": mode})
	})

	mux.HandleFunc("POST /control/suggestions/{id}/approve", func(w http.ResponseWriter, r *http.Request) {
		id, err := strconv.Atoi(r.PathValue("id"))
		if err != nil {
			writeError(w, http.StatusBadRequest, "id must be a number")
			return
		}
		var want control.Match
		if !readOptionalJSON(w, r, &want) {
			return
		}
		d, err := ctrl.Approve(id, want)
		if err != nil {
			writeError(w, http.StatusConflict, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, d)
	})
	mux.HandleFunc("POST /control/suggestions/{id}/reject", func(w http.ResponseWriter, r *http.Request) {
		id, err := strconv.Atoi(r.PathValue("id"))
		if err != nil {
			writeError(w, http.StatusBadRequest, "id must be a number")
			return
		}
		var want control.Match
		if !readOptionalJSON(w, r, &want) {
			return
		}
		if err := ctrl.Reject(id, want); err != nil {
			writeError(w, http.StatusConflict, err.Error())
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("PUT /control/policy", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Policy *string `json:"policy"`
		}
		if !readJSON(w, r, &body) || body.Policy == nil {
			writeError(w, http.StatusBadRequest, `body must be {"policy": "..."}`)
			return
		}
		if len(*body.Policy) > maxPolicy {
			writeError(w, http.StatusBadRequest, "policy is too long (max 2000 characters): keep it short and specific")
			return
		}
		ctrl.SetPolicy(*body.Policy)
		writeJSON(w, http.StatusOK, map[string]string{"policy": *body.Policy})
	})

	// Liveness: "is the process alive?" If this fails, restart the container.
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok", "version": opts.Version})
	})
	// Readiness: "can it serve traffic right now?" If this fails, stop sending
	// users here (but don't restart: it may just be waiting for backends).
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		healthy := 0
		for _, b := range backends {
			if b.Healthy() && b.EffectiveWeight() > 0 {
				healthy++
			}
		}
		status := http.StatusOK
		if healthy == 0 {
			status = http.StatusServiceUnavailable
		}
		writeJSON(w, status, map[string]int{"healthy_backends": healthy, "backends": len(backends)})
	})

	ui, _ := fs.Sub(uiFiles, "ui") // serve ui/index.html as "/", not "/ui/"
	mux.Handle("GET /", http.FileServerFS(ui))

	// CrossOriginProtection blocks "cross-site request forgery" (CSRF): a
	// malicious website you visit can't make YOUR browser click Approve or
	// change weights here. Browsers label every request with where it comes
	// from (Sec-Fetch-Site / Origin headers); changes from other sites are refused.
	return securityHeaders(requireToken(opts.Token, http.NewCrossOriginProtection().Handler(mux)))
}

// publicPaths never need the token: the dashboard's own files (so the login
// screen can load) and the health checks (Docker and Kubernetes call them).
var publicPaths = map[string]bool{
	"/": true, "/index.html": true, "/app.js": true, "/style.css": true,
	"/theme.js": true, "/favicon.svg": true,
	"/healthz": true, "/readyz": true,
}

// requireToken lets a request through only if it carries the right token.
func requireToken(token string, next http.Handler) http.Handler {
	if token == "" {
		return next
	}
	// Compare hashes in constant time: a normal == stops at the first wrong
	// character, and an attacker could measure that to guess the token
	// one character at a time (a "timing attack").
	want := sha256.Sum256([]byte(token))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if publicPaths[r.URL.Path] && (r.Method == http.MethodGet || r.Method == http.MethodHead) {
			next.ServeHTTP(w, r)
			return
		}
		got, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		sum := sha256.Sum256([]byte(got))
		if !ok || subtle.ConstantTimeCompare(sum[:], want[:]) != 1 {
			w.Header().Set("WWW-Authenticate", `Bearer realm="unilb"`)
			writeError(w, http.StatusUnauthorized, "missing or wrong admin token")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// securityHeaders tells browsers to be strict with this page: only load
// scripts from here (no injected scripts), never sniff file types, and never
// show the dashboard inside another site's frame (that's "clickjacking").
func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", "default-src 'self'; style-src 'self' 'unsafe-inline'; frame-ancestors 'none'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		next.ServeHTTP(w, r)
	})
}

// maxPolicy limits the policy text: a long policy slows the model down and
// small models follow short, specific instructions better anyway.
const maxPolicy = 2000

// readJSON decodes a small JSON body into v. It reports false if the body is invalid.
// readOptionalJSON is readJSON for endpoints where the body may be empty.
func readOptionalJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	if r.ContentLength == 0 {
		return true
	}
	return readJSON(w, r, v)
}

func readJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	// Limit the body to 4 KB: an admin API never needs more, and it stops
	// someone sending a huge body to eat our memory.
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	return json.NewDecoder(r.Body).Decode(v) == nil
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ") // pretty-print: this API is read by humans too
	enc.Encode(v)
}
