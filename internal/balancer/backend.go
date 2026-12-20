// Package balancer decides which backend gets each request.
package balancer

import (
	"net/url"
	"sync/atomic"
)

// Backend is one server the load balancer can send requests to.
type Backend struct {
	Name string
	URL  *url.URL

	// Platform and Notes describe the machine for the AI advisor, e.g.
	// Platform "home", Notes "friend's laptop, often off at night".
	// Set once at startup, never changed, so no atomics needed.
	Platform string
	Notes    string

	// Route is the name of the route this backend serves ("" = the
	// catch-all). Shares and comparisons are made within a route: a photo
	// server is never compared with a NAS. HealthPath is the page health
	// checks ask for ("" = the global one). Both are set once at startup.
	Route      string
	HealthPath string

	// healthy is read by every request (many goroutines at once) and written
	// by the health checker. atomic.Bool makes those reads and writes safe
	// without a lock: each one is a single, indivisible CPU operation.
	healthy atomic.Bool

	// weight is this backend's share of traffic relative to the others.
	// It's atomic because later the control plane (the AI) will change it
	// while requests are being served. 0 means "drain": send no new traffic.
	weight atomic.Int64

	// Two knobs control traffic, owned by two different "people":
	//
	//   weight - set by the HUMAN (config file or admin API).
	//   scale  - set by the CONTROL PLANE (rules now, AI later), in percent, 1-100.
	//
	// The traffic actually used is weight x scale. Because scale can never go
	// above 100%, the control plane can only turn a backend DOWN from what the
	// human set, never give it more than the human allowed. That's a safety rule.
	scale atomic.Int64

	// locked = "hands off": the control plane may not touch this backend.
	locked atomic.Bool

	// Stats holds live numbers about this backend (see stats.go).
	Stats Stats
}

// NewBackend creates a backend that starts out healthy, at 100% scale, unlocked.
// Starting optimistic means the LB can serve traffic the moment it boots;
// the first health check (which runs immediately) corrects this if needed.
func NewBackend(name string, u *url.URL, weight int) *Backend {
	b := &Backend{Name: name, URL: u}
	b.healthy.Store(true)
	b.weight.Store(int64(weight))
	b.scale.Store(100)
	return b
}

// Scale returns the control plane's adjustment, in percent (1-100).
func (b *Backend) Scale() int { return int(b.scale.Load()) }

// SetScale changes the control plane's adjustment. Values are kept in 1-100.
func (b *Backend) SetScale(pct int) { b.scale.Store(int64(min(max(pct, 1), 100))) }

// EffectiveWeight is what the algorithms actually use: weight x scale.
func (b *Backend) EffectiveWeight() int { return b.Weight() * b.Scale() }

// Shares returns the percentage of its route's traffic each healthy backend
// should get right now, based on effective weights. Unhealthy backends get 0.
// With one route (the usual case) that's simply its share of all traffic.
func Shares(backends []*Backend) map[*Backend]float64 {
	total := map[string]int{} // per route
	for _, b := range backends {
		if b.Healthy() {
			total[b.Route] += b.EffectiveWeight()
		}
	}
	out := make(map[*Backend]float64, len(backends))
	for _, b := range backends {
		if t := total[b.Route]; b.Healthy() && t > 0 {
			out[b] = 100 * float64(b.EffectiveWeight()) / float64(t)
		} else {
			out[b] = 0
		}
	}
	return out
}

// Locked reports whether the control plane must leave this backend alone.
func (b *Backend) Locked() bool { return b.locked.Load() }

// SetLocked locks or unlocks the backend.
func (b *Backend) SetLocked(v bool) { b.locked.Store(v) }

// Healthy reports whether the backend is currently allowed to receive traffic.
func (b *Backend) Healthy() bool { return b.healthy.Load() }

// SetHealthy marks the backend up (true) or down (false).
func (b *Backend) SetHealthy(v bool) { b.healthy.Store(v) }

// Weight returns the backend's current weight.
func (b *Backend) Weight() int { return int(b.weight.Load()) }

// SetWeight changes the backend's weight while the LB is running.
func (b *Backend) SetWeight(w int) { b.weight.Store(int64(w)) }
