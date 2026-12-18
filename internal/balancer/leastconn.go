package balancer

import "sync/atomic"

// LeastConnections sends each request to the backend that is least busy
// right now, like picking the shortest line at the supermarket.
//
// Weights still count: a backend with weight 2 is treated as having two
// cashiers, so 4 requests in flight on it are like 2 on a weight-1 backend.
//
// This shines when requests take very different amounts of time (a quick
// page vs a big report). Round robin would keep sending work to a server
// that is stuck on slow requests; least-connections notices its line is long.
type LeastConnections struct {
	backends []*Backend

	// When several backends are equally free (e.g. all at 0 when traffic is
	// low), we rotate the starting point so the first backend doesn't get
	// every single request.
	counter atomic.Uint64
}

// NewLeastConnections creates a least-connections balancer.
func NewLeastConnections(backends []*Backend) *LeastConnections {
	return &LeastConnections{backends: backends}
}

// Next picks the backend with the lowest in-flight requests per unit of weight.
func (lc *LeastConnections) Next(exclude ...*Backend) *Backend {
	candidates := available(lc.backends, exclude)
	if len(candidates) == 0 {
		return nil
	}
	start := int(lc.counter.Add(1) % uint64(len(candidates)))

	var best *Backend
	var bestLoad float64
	for i := range candidates {
		b := candidates[(start+i)%len(candidates)]
		weight := b.EffectiveWeight() // weight x scale
		if weight <= 0 {
			continue // draining
		}
		load := float64(b.Stats.InFlight()) / float64(weight)
		if best == nil || load < bestLoad {
			best, bestLoad = b, load
		}
	}
	return best
}
