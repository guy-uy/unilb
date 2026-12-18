// Package admin is the load balancer's control panel: a small HTTP API on a
// separate port to look at live stats and change weights while running.
//
// This is the "manual control" half of the project: whatever the AI does
// later, a human can always see what's happening and override it here.
//
//	GET  /backends                      -> list every backend with its stats
//	PUT  /backends/{name}/weight        -> change a weight, body: {"weight": 2}
package admin

import (
	"encoding/json"
	"log"
	"net/http"

	"universal-lb/internal/balancer"
)

// BackendInfo is what the API shows for one backend.
type BackendInfo struct {
	Name    string            `json:"name"`
	URL     string            `json:"url"`
	Healthy bool              `json:"healthy"`
	Weight  int               `json:"weight"`
	Stats   balancer.Snapshot `json:"stats"`
}

// NewHandler returns the admin API as an http.Handler.
func NewHandler(backends []*balancer.Backend) http.Handler {
	byName := make(map[string]*balancer.Backend, len(backends))
	for _, b := range backends {
		byName[b.Name] = b
	}

	mux := http.NewServeMux()

	// "GET /backends" means: only GET requests to exactly /backends.
	mux.HandleFunc("GET /backends", func(w http.ResponseWriter, r *http.Request) {
		out := make([]BackendInfo, 0, len(backends))
		for _, b := range backends {
			out = append(out, BackendInfo{
				Name:    b.Name,
				URL:     b.URL.String(),
				Healthy: b.Healthy(),
				Weight:  b.Weight(),
				Stats:   b.Stats.Snapshot(),
			})
		}
		writeJSON(w, http.StatusOK, out)
	})

	// {name} is a wildcard: /backends/server-2/weight gives name = "server-2".
	mux.HandleFunc("PUT /backends/{name}/weight", func(w http.ResponseWriter, r *http.Request) {
		b, ok := byName[r.PathValue("name")]
		if !ok {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "no backend with that name"})
			return
		}

		var body struct {
			Weight *int `json:"weight"` // pointer again: so we can tell "missing" from 0
		}
		// Limit the body to 1 KB: an admin API should never need more,
		// and it stops someone sending a huge body to eat our memory.
		r.Body = http.MaxBytesReader(w, r.Body, 1024)
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Weight == nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": `send JSON like {"weight": 2}`})
			return
		}
		if *body.Weight < 0 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "weight can't be negative"})
			return
		}

		old := b.Weight()
		b.SetWeight(*body.Weight)
		log.Printf("admin: %s weight %d -> %d", b.Name, old, *body.Weight)
		writeJSON(w, http.StatusOK, map[string]int{"old_weight": old, "weight": *body.Weight})
	})

	return mux
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ") // pretty-print: this API is read by humans too
	enc.Encode(v)
}
