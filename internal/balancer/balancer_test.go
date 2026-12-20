package balancer

import (
	"net/url"
	"sync"
	"testing"
	"time"
)

// newTestBackends makes n backends named a, b, c, ...
func newTestBackends(n int) []*Backend {
	var out []*Backend
	for i := range n {
		name := string(rune('a' + i))
		u, _ := url.Parse("http://" + name + ".test")
		out = append(out, NewBackend(name, u, 1))
	}
	return out
}

func TestRoundRobinRotates(t *testing.T) {
	rr := NewRoundRobin(newTestBackends(3))

	want := []string{"a", "b", "c", "a", "b", "c"}
	for i, w := range want {
		if got := rr.Next().Name; got != w {
			t.Fatalf("request %d: got %s, want %s", i, got, w)
		}
	}
}

func TestRoundRobinSkipsUnhealthyEvenly(t *testing.T) {
	backends := newTestBackends(3)
	backends[1].SetHealthy(false) // "b" is down
	rr := NewRoundRobin(backends)

	counts := map[string]int{}
	for range 1000 {
		counts[rr.Next().Name]++
	}
	if counts["b"] != 0 {
		t.Errorf("unhealthy backend got %d requests", counts["b"])
	}
	if counts["a"] != 500 || counts["c"] != 500 {
		t.Errorf("uneven split: %v (want 500/500)", counts)
	}
}

func TestRoundRobinAllDown(t *testing.T) {
	backends := newTestBackends(2)
	for _, b := range backends {
		b.SetHealthy(false)
	}
	if got := NewRoundRobin(backends).Next(); got != nil {
		t.Errorf("got %s, want nil when every backend is down", got.Name)
	}
}

// 100 goroutines x 1000 requests at the same time. Because the counter is
// atomic, no update is lost and each backend gets exactly a third.
func TestRoundRobinConcurrent(t *testing.T) {
	rr := NewRoundRobin(newTestBackends(3))

	var mu sync.Mutex
	counts := map[string]int{}
	var wg sync.WaitGroup
	for range 100 {
		wg.Go(func() {
			local := map[string]int{}
			for range 1000 {
				local[rr.Next().Name]++
			}
			mu.Lock()
			for k, v := range local {
				counts[k] += v
			}
			mu.Unlock()
		})
	}
	wg.Wait()

	total := counts["a"] + counts["b"] + counts["c"]
	if total != 100_000 {
		t.Fatalf("total %d, want 100000", total)
	}
	for _, name := range []string{"a", "b", "c"} {
		if diff := counts[name] - 33_333; diff < 0 || diff > 1 {
			t.Errorf("%s got %d, want 33333 or 33334", name, counts[name])
		}
	}
}

func TestLatencyHistogram(t *testing.T) {
	var s Stats
	for _, d := range []time.Duration{3 * time.Millisecond, 5 * time.Millisecond, 30 * time.Millisecond, 20 * time.Second} {
		s.Start()
		s.Done(d, false)
	}
	s.Start()
	s.Done(0, true) // failures aren't answers: not in the histogram
	h := s.Latency()
	// Buckets: 0.005 0.01 0.025 0.05 ... 10. 3 ms and 5 ms are <= 5 ms.
	if h.Cumulative[0] != 2 || h.Cumulative[2] != 2 || h.Cumulative[3] != 3 || h.Cumulative[len(h.Cumulative)-1] != 3 || h.Count != 4 {
		t.Errorf("histogram = %+v", h)
	}
	if h.Sum < 20.037 || h.Sum > 20.039 {
		t.Errorf("sum = %v s, want 20.038", h.Sum)
	}
}
