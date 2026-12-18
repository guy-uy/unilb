package balancer

import (
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
)

// Balancer is the one thing the proxy knows about: "give me a backend".
// Round robin and weighted round robin are implementations. Least-connections
// and the AI-tuned versions will be others, and the proxy code will not change.
type Balancer interface {
	// Next returns the backend for the next request, or nil if none is available.
	// exclude lists backends to skip: the proxy uses it on a retry so it doesn't
	// pick the backend that just failed.
	Next(exclude ...*Backend) *Backend
}

// New builds the balancer named in the config.
// This is called a "factory": callers ask by name and get back the interface.
func New(algorithm string, backends []*Backend) (Balancer, error) {
	switch algorithm {
	case "round_robin":
		return NewRoundRobin(backends), nil
	case "weighted_round_robin":
		return NewWeightedRoundRobin(backends), nil
	case "least_connections":
		return NewLeastConnections(backends), nil
	default:
		return nil, fmt.Errorf("unknown algorithm %q", algorithm)
	}
}

// available returns the backends that are healthy and not excluded.
func available(backends, exclude []*Backend) []*Backend {
	out := make([]*Backend, 0, len(backends))
	for _, b := range backends {
		if b.Healthy() && !slices.Contains(exclude, b) {
			out = append(out, b)
		}
	}
	return out
}

// ---------------------------------------------------------------------------
// Round robin: A, B, C, A, B, C, ...

// RoundRobin hands out healthy backends in turn and ignores weights.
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

// Next picks the next available backend.
func (rr *RoundRobin) Next(exclude ...*Backend) *Backend {
	// We rotate over the list of backends that are up right now, so traffic
	// stays even when one is down. (If we rotated over all backends and just
	// skipped the down ones, the neighbour of a dead server would get double traffic.)
	candidates := available(rr.backends, exclude)
	if len(candidates) == 0 {
		return nil
	}
	// Add returns the new value; subtract 1 so the first request gets index 0.
	n := rr.counter.Add(1) - 1
	return candidates[n%uint64(len(candidates))]
}

// ---------------------------------------------------------------------------
// Smooth weighted round robin (the algorithm nginx uses).
//
// With weights A=5, B=1, C=1, a naive version sends A A A A A B C: five
// requests in a burst to A. The smooth version spreads them out:
// A A B A C A A. Same 5:1:1 ratio, no bursts.
//
// How it works, on every request:
//  1. Each candidate's "current" score goes up by its weight.
//  2. The candidate with the highest current score wins.
//  3. The winner's score goes down by the total of all weights.
//
// Heavy backends climb faster, so they win more often, and the subtraction
// stops any backend from winning many times in a row.

// WeightedRoundRobin picks backends in proportion to their weights.
type WeightedRoundRobin struct {
	backends []*Backend

	// Here a Mutex is needed instead of an atomic: one pick reads and updates
	// the scores of ALL backends, and that must happen as one step.
	mu      sync.Mutex
	current map[*Backend]int
}

// NewWeightedRoundRobin creates a weighted balancer over the given backends.
func NewWeightedRoundRobin(backends []*Backend) *WeightedRoundRobin {
	return &WeightedRoundRobin{
		backends: backends,
		current:  make(map[*Backend]int, len(backends)),
	}
}

// Next picks the next backend according to the weights.
func (w *WeightedRoundRobin) Next(exclude ...*Backend) *Backend {
	w.mu.Lock()
	defer w.mu.Unlock()

	var best *Backend
	total := 0
	for _, b := range available(w.backends, exclude) {
		weight := b.EffectiveWeight() // weight x scale
		if weight <= 0 {
			continue // weight 0 = draining, gets no new traffic
		}
		w.current[b] += weight
		total += weight
		if best == nil || w.current[b] > w.current[best] {
			best = b
		}
	}
	if best != nil {
		w.current[best] -= total
	}
	return best
}
