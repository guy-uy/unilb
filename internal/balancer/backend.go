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

	// healthy is read by every request (many goroutines at once) and written
	// by the health checker. atomic.Bool makes those reads and writes safe
	// without a lock: each one is a single, indivisible CPU operation.
	healthy atomic.Bool

	// weight is this backend's share of traffic relative to the others.
	// It's atomic because later the control plane (the AI) will change it
	// while requests are being served. 0 means "drain": send no new traffic.
	weight atomic.Int64

	// Stats holds live numbers about this backend (see stats.go).
	Stats Stats
}

// NewBackend creates a backend that starts out healthy.
// Starting optimistic means the LB can serve traffic the moment it boots;
// the first health check (which runs immediately) corrects this if needed.
func NewBackend(name string, u *url.URL, weight int) *Backend {
	b := &Backend{Name: name, URL: u}
	b.healthy.Store(true)
	b.weight.Store(int64(weight))
	return b
}

// Healthy reports whether the backend is currently allowed to receive traffic.
func (b *Backend) Healthy() bool { return b.healthy.Load() }

// SetHealthy marks the backend up (true) or down (false).
func (b *Backend) SetHealthy(v bool) { b.healthy.Store(v) }

// Weight returns the backend's current weight.
func (b *Backend) Weight() int { return int(b.weight.Load()) }

// SetWeight changes the backend's weight while the LB is running.
func (b *Backend) SetWeight(w int) { b.weight.Store(int64(w)) }
