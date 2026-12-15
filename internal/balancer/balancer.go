package balancer

import "sync/atomic"

// Balancer is the one thing the proxy knows about: "give me a backend".
// Round robin is one implementation. Weighted, least-connections and the
// AI-tuned versions will be others, and the proxy code will not change.
type Balancer interface {
	// Next returns the backend for the next request,
	// or nil if no backend is healthy.
	Next() *Backend
}

// RoundRobin hands out healthy backends in turn: A, B, C, A, B, C, ...
type RoundRobin struct {
	backends []*Backend

	// counter is shared by every request goroutine. A plain `counter++`
	// is really three steps (read, add, write), and two goroutines can
	// interleave them and lose an update. atomic.Uint64.Add does all
	// three as one indivisible step, so no update is ever lost.
	counter atomic.Uint64
}

// NewRoundRobin creates a round robin balancer over the given backends.
func NewRoundRobin(backends []*Backend) *RoundRobin {
	return &RoundRobin{backends: backends}
}

// Next picks the next healthy backend.
func (rr *RoundRobin) Next() *Backend {
	// Build the list of backends that are up right now.
	// We rotate over THIS list, so traffic stays even when one is down.
	// (If we rotated over all backends and just skipped the down ones,
	// the neighbour of a dead server would get double traffic.)
	healthy := make([]*Backend, 0, len(rr.backends))
	for _, b := range rr.backends {
		if b.Healthy() {
			healthy = append(healthy, b)
		}
	}
	if len(healthy) == 0 {
		return nil
	}

	// Add returns the new value; subtract 1 so the first request gets index 0.
	n := rr.counter.Add(1) - 1
	return healthy[n%uint64(len(healthy))]
}
