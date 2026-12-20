package balancer

import (
	"sync"
	"sync/atomic"
	"time"
)

// Stats are the "eyes" of the load balancer: live numbers about one backend.
// Least-connections reads InFlight, the admin API shows them all, and later
// the AI control plane will read them to decide on weights.
//
// Many requests update these at the same time, so every counter is atomic
// (updated in one unbreakable step, like a deli ticket machine: two people
// can never pull the same number).
type Stats struct {
	inFlight atomic.Int64 // requests being handled right now
	requests atomic.Int64 // total requests sent to this backend
	failures atomic.Int64 // total requests that failed (couldn't reach the backend)

	// Average latency uses two numbers updated together, so it needs a
	// mutex (a lock: one goroutine at a time) instead of atomics.
	mu         sync.Mutex
	avgLatency time.Duration
}

// latencySmoothing is how much one new request moves the average.
// 0.1 means "the new request counts 10%, the past counts 90%".
// So the average follows recent behaviour but one slow request can't spike it.
// (This is called an exponentially weighted moving average, or EWMA.)
const latencySmoothing = 0.1

// Start is called when a request is sent to the backend.
func (s *Stats) Start() {
	s.inFlight.Add(1)
	s.requests.Add(1)
}

// Done is called when the request is finished, successful or not.
func (s *Stats) Done(took time.Duration, failed bool) {
	s.inFlight.Add(-1)
	if failed {
		s.failures.Add(1)
		return // a failed connection says nothing about how fast the backend answers
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.avgLatency == 0 {
		s.avgLatency = took // first measurement: nothing to average with yet
	} else {
		s.avgLatency = time.Duration(float64(s.avgLatency)*(1-latencySmoothing) + float64(took)*latencySmoothing)
	}
}

// Abandon is called instead of Done when a request ended before the backend
// could show anything: the client gave up, or its own request was broken.
// It neither counts as a failure nor feeds the latency average.
func (s *Stats) Abandon() { s.inFlight.Add(-1) }

// InFlight returns how many requests this backend is handling right now.
func (s *Stats) InFlight() int64 { return s.inFlight.Load() }

// Snapshot is a frozen copy of the stats at one moment, safe to pass around.
type Snapshot struct {
	InFlight     int64   `json:"in_flight"`
	Requests     int64   `json:"requests"`
	Failures     int64   `json:"failures"`
	AvgLatencyMs float64 `json:"avg_latency_ms"`
}

// Snapshot returns the current numbers.
func (s *Stats) Snapshot() Snapshot {
	s.mu.Lock()
	avg := s.avgLatency
	s.mu.Unlock()
	return Snapshot{
		InFlight:     s.inFlight.Load(),
		Requests:     s.requests.Load(),
		Failures:     s.failures.Load(),
		AvgLatencyMs: float64(avg.Microseconds()) / 1000,
	}
}
