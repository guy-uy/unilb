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
}

// NewBackend creates a backend that starts out healthy.
// Starting optimistic means the LB can serve traffic the moment it boots;
// the first health check (which runs immediately) corrects this if needed.
func NewBackend(name string, u *url.URL) *Backend {
	b := &Backend{Name: name, URL: u}
	b.healthy.Store(true)
	return b
}

// Healthy reports whether the backend is currently allowed to receive traffic.
func (b *Backend) Healthy() bool { return b.healthy.Load() }

// SetHealthy marks the backend up (true) or down (false).
func (b *Backend) SetHealthy(v bool) { b.healthy.Store(v) }
