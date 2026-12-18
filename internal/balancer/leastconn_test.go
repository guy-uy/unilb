package balancer

import (
	"sync"
	"testing"
	"time"
)

func TestLeastConnectionsPicksLeastBusy(t *testing.T) {
	backends := newTestBackends(3)
	// a is handling 5 requests, b 1, c 3.
	for range 5 {
		backends[0].Stats.Start()
	}
	backends[1].Stats.Start()
	for range 3 {
		backends[2].Stats.Start()
	}

	lc := NewLeastConnections(backends)
	for range 10 {
		if got := lc.Next().Name; got != "b" {
			t.Fatalf("got %s, want b (least busy)", got)
		}
	}
}

func TestLeastConnectionsUsesWeight(t *testing.T) {
	backends := newTestBackends(2)
	backends[0].SetWeight(4)
	for range 4 {
		backends[0].Stats.Start() // 4 in flight / weight 4 = load 1.0
	}
	for range 2 {
		backends[1].Stats.Start() // 2 in flight / weight 1 = load 2.0
	}
	if got := NewLeastConnections(backends).Next().Name; got != "a" {
		t.Errorf("got %s, want a (lower load per unit of weight)", got)
	}
}

func TestLeastConnectionsSpreadsTies(t *testing.T) {
	// All idle: requests should still rotate, not all go to "a".
	if got := pick(NewLeastConnections(newTestBackends(3)), 6); got != "bcabca" {
		t.Errorf("got %s, want an even rotation", got)
	}
}

func TestStats(t *testing.T) {
	var s Stats
	s.Start()
	s.Start()
	if s.InFlight() != 2 {
		t.Fatalf("in flight = %d, want 2", s.InFlight())
	}
	s.Done(100*time.Millisecond, false)
	s.Done(0, true)

	snap := s.Snapshot()
	if snap.InFlight != 0 || snap.Requests != 2 || snap.Failures != 1 {
		t.Errorf("got %+v", snap)
	}
	if snap.AvgLatencyMs != 100 {
		t.Errorf("avg latency = %v ms, want 100 (first sample, failures ignored)", snap.AvgLatencyMs)
	}

	// One slow request moves the average only 10% of the way.
	s.Start()
	s.Done(1100*time.Millisecond, false)
	if got := s.Snapshot().AvgLatencyMs; got != 200 {
		t.Errorf("avg latency = %v ms, want 200", got)
	}
}

func TestStatsConcurrent(t *testing.T) {
	var s Stats
	var wg sync.WaitGroup
	for range 50 {
		wg.Go(func() {
			for range 200 {
				s.Start()
				s.Done(time.Millisecond, false)
			}
		})
	}
	wg.Wait()
	if snap := s.Snapshot(); snap.Requests != 10_000 || snap.InFlight != 0 {
		t.Errorf("got %+v, want 10000 requests and 0 in flight", snap)
	}
}
