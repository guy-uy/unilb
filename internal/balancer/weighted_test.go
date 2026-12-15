package balancer

import (
	"strings"
	"testing"
)

func pick(b Balancer, n int, exclude ...*Backend) string {
	var names []string
	for range n {
		if be := b.Next(exclude...); be != nil {
			names = append(names, be.Name)
		} else {
			names = append(names, "-")
		}
	}
	return strings.Join(names, "")
}

func TestWeightedIsSmooth(t *testing.T) {
	backends := newTestBackends(3)
	backends[0].SetWeight(5)

	// 5:1:1, spread out instead of "aaaaabc".
	if got := pick(NewWeightedRoundRobin(backends), 7); got != "aabacaa" {
		t.Errorf("got %s, want aabacaa", got)
	}
}

func TestWeightedRatio(t *testing.T) {
	backends := newTestBackends(2)
	backends[0].SetWeight(3)
	w := NewWeightedRoundRobin(backends)

	counts := map[string]int{}
	for range 4000 {
		counts[w.Next().Name]++
	}
	if counts["a"] != 3000 || counts["b"] != 1000 {
		t.Errorf("got %v, want a=3000 b=1000", counts)
	}
}

func TestWeightZeroDrains(t *testing.T) {
	backends := newTestBackends(2)
	backends[1].SetWeight(0)
	if got := pick(NewWeightedRoundRobin(backends), 4); got != "aaaa" {
		t.Errorf("got %s, want aaaa", got)
	}
}

func TestWeightChangesLive(t *testing.T) {
	backends := newTestBackends(2)
	w := NewWeightedRoundRobin(backends)
	if got := pick(w, 4); got != "abab" {
		t.Fatalf("before: got %s, want abab", got)
	}
	backends[1].SetWeight(0) // what the AI control plane will do later
	if got := pick(w, 4); got != "aaaa" {
		t.Errorf("after: got %s, want aaaa", got)
	}
}

func TestExclude(t *testing.T) {
	backends := newTestBackends(3)
	for _, b := range []Balancer{NewRoundRobin(backends), NewWeightedRoundRobin(backends)} {
		if got := pick(b, 4, backends[0]); strings.Contains(got, "a") {
			t.Errorf("%T: excluded backend picked: %s", b, got)
		}
		if got := b.Next(backends...); got != nil {
			t.Errorf("%T: everything excluded, got %s", b, got.Name)
		}
	}
}

func TestFactory(t *testing.T) {
	if _, err := New("round_robin", nil); err != nil {
		t.Error(err)
	}
	if _, err := New("weighted_round_robin", nil); err != nil {
		t.Error(err)
	}
	if _, err := New("magic", nil); err == nil {
		t.Error("expected error for unknown algorithm")
	}
}
