package control

import (
	"context"
	"testing"
)

var testRules = Rules{MinSamples: 10, SlowRatio: 3, RecoverRatio: 1.5}

func view(name string, latency float64, scale int, requests int64) BackendView {
	return BackendView{Name: name, Healthy: true, Weight: 1, Scale: scale, Requests: requests, AvgLatencyMs: latency}
}

func advise(t *testing.T, views ...BackendView) []Suggestion {
	t.Helper()
	out, err := testRules.Advise(context.Background(), Observation{Backends: views})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestRulesAllNormal(t *testing.T) {
	if got := advise(t, view("a", 50, 100, 50), view("b", 60, 100, 50), view("c", 55, 100, 50)); len(got) != 0 {
		t.Errorf("got %+v, want no suggestions", got)
	}
}

func TestRulesSlowBackendHalved(t *testing.T) {
	got := advise(t, view("a", 50, 100, 50), view("b", 1000, 100, 50), view("c", 50, 100, 50))
	if len(got) != 1 || got[0].Backend != "b" || got[0].Scale != 50 {
		t.Errorf("got %+v, want b -> 50", got)
	}
}

// With only 2 backends, comparing to "the others" still works.
func TestRulesTwoBackends(t *testing.T) {
	got := advise(t, view("a", 50, 100, 50), view("b", 1000, 100, 50))
	if len(got) != 1 || got[0].Backend != "b" {
		t.Errorf("got %+v, want only b flagged", got)
	}
}

func TestRulesRecovered(t *testing.T) {
	got := advise(t, view("a", 50, 100, 50), view("b", 60, 25, 50))
	if len(got) != 1 || got[0].Backend != "b" || got[0].Scale != 50 {
		t.Errorf("got %+v, want b 25 -> 50", got)
	}
}

func TestRulesProbeWhenNoData(t *testing.T) {
	// b was turned down and got only 2 requests: too few to judge, so raise it to re-test.
	got := advise(t, view("a", 50, 100, 50), view("b", 1000, 20, 2))
	if len(got) != 1 || got[0].Backend != "b" || got[0].Scale != 40 {
		t.Errorf("got %+v, want b 20 -> 40", got)
	}
}

func TestRulesSkipsLockedAndDown(t *testing.T) {
	locked := view("b", 1000, 100, 50)
	locked.Locked = true
	down := view("c", 1000, 100, 50)
	down.Healthy = false
	if got := advise(t, view("a", 50, 100, 50), locked, down); len(got) != 0 {
		t.Errorf("got %+v, want nothing", got)
	}
}
