package control

import (
	"context"
	"strings"
	"testing"
	"time"
)

var testThresholds = Thresholds{MinSamples: 10, SlowRatio: 3, RecoverRatio: 1.5, MaxErrorRate: 0.2, ProbeAfter: time.Minute}

func loadScenarios(t *testing.T) []Scenario {
	t.Helper()
	sc, err := LoadScenarios("testdata/scenarios.json")
	if err != nil {
		t.Fatal(err)
	}
	if len(sc) < 25 {
		t.Fatalf("only %d scenarios", len(sc))
	}
	return sc
}

// The rules must get every numeric scenario right. (Policy scenarios need
// language understanding: that's what the AI advisor is for.)
func TestRulesPassNumericScenarios(t *testing.T) {
	rules := Rules{Thresholds: testThresholds}
	for _, sc := range loadScenarios(t) {
		if sc.Kind != "numeric" {
			continue
		}
		obs := sc.Observation(testThresholds, t0)
		got, err := rules.Advise(context.Background(), obs)
		if err != nil {
			t.Fatal(err)
		}
		for _, o := range sc.Score(obs, got, testThresholds, false) {
			if !o.Correct || o.Harmful {
				t.Errorf("%s / %s: got %s, want one of %v", sc.Name, o.Backend, o.Got, o.Want)
			}
		}
	}
}

// The verifier and the rules use the same thresholds, so the verifier must
// never veto the rules. Otherwise the fallback could be silently blocked.
func TestVerifyNeverVetoesRules(t *testing.T) {
	rules := Rules{Thresholds: testThresholds}
	for _, sc := range loadScenarios(t) {
		obs := sc.Observation(testThresholds, t0)
		got, _ := rules.Advise(context.Background(), obs)
		for _, s := range got {
			v, _ := viewOf(obs, s.Backend)
			if err := Verify(v, s, testThresholds, obs.Policy != ""); err != nil {
				t.Errorf("%s: verifier vetoed the rules: %v", sc.Name, err)
			}
		}
	}
}

// The labels must be consistent with the verifier: an action we call
// "correct" must never be one the verifier blocks.
func TestLabelsAgreeWithVerify(t *testing.T) {
	for _, sc := range loadScenarios(t) {
		obs := sc.Observation(testThresholds, t0)
		for _, b := range obs.Backends {
			for _, a := range sc.Expect[b.Name] {
				if a == ActionHold {
					continue
				}
				s := Suggestion{Backend: b.Name, Scale: ScaleFor(a, b.Scale)}
				if s.Scale == b.Scale {
					continue // e.g. "increase" at 100%: nothing to verify
				}
				if err := Verify(b, s, testThresholds, obs.Policy != ""); err != nil {
					t.Errorf("%s: label %s for %s is vetoed: %v", sc.Name, a, b.Name, err)
				}
			}
		}
	}
}

func TestVerify(t *testing.T) {
	base := BackendView{Name: "x", Healthy: true, Scale: 50, Requests: 100, EnoughData: true, LatencyVsOthers: 1, LatencyTrend: "stable", SecondsSinceChange: -1}
	up := Suggestion{Backend: "x", Scale: 100}
	down := Suggestion{Backend: "x", Scale: 25}

	tests := []struct {
		name   string
		change func(*BackendView)
		s      Suggestion
		policy bool
		vetoed string // part of the veto message, "" = allowed
	}{
		{"raise a normal backend", nil, up, false, ""},
		{"raise a failing backend", func(b *BackendView) { b.ErrorRate = 0.5 }, up, false, "failing"},
		{"raise a slow backend", func(b *BackendView) { b.LatencyVsOthers = 6 }, up, false, "slower"},
		{"raise a slow but recovering backend", func(b *BackendView) { b.LatencyVsOthers = 6; b.LatencyTrend = "falling" }, up, false, "slower"},
		{"raise a bit-slower backend", func(b *BackendView) { b.LatencyVsOthers = 2 }, up, false, "still 2.0x"},
		{"raise a bit-slower backend, policy set", func(b *BackendView) { b.LatencyVsOthers = 2 }, up, true, "still 2.0x"},
		{"raise with no data, never changed", func(b *BackendView) { b.EnoughData = false }, up, false, ""},
		{"raise with no data, just changed", func(b *BackendView) { b.EnoughData = false; b.SecondsSinceChange = 10 }, up, false, "too little data"},
		{"lower a normal backend", nil, down, false, "normally"},
		{"lower a normal backend, policy set", nil, down, true, ""},
		{"lower a slow backend", func(b *BackendView) { b.LatencyVsOthers = 6 }, down, false, ""},
		{"lower with no data", func(b *BackendView) { b.EnoughData = false }, down, false, "not enough evidence"},
		{"lower a backend with some errors", func(b *BackendView) { b.ErrorRate = 0.12 }, down, false, ""},
	}
	for _, tt := range tests {
		b := base
		if tt.change != nil {
			tt.change(&b)
		}
		err := Verify(b, tt.s, testThresholds, tt.policy)
		switch {
		case tt.vetoed == "" && err != nil:
			t.Errorf("%s: unexpected veto: %v", tt.name, err)
		case tt.vetoed != "" && (err == nil || !strings.Contains(err.Error(), tt.vetoed)):
			t.Errorf("%s: err = %v, want a veto mentioning %q", tt.name, err, tt.vetoed)
		}
	}
}

func TestScaleFor(t *testing.T) {
	cases := []struct {
		a        Action
		from, to int
	}{
		{ActionDecrease, 100, 50}, {ActionDecrease, 25, 12},
		{ActionIncrease, 25, 50}, {ActionIncrease, 80, 100}, {ActionIncrease, 100, 100},
		{ActionHold, 40, 40},
	}
	for _, c := range cases {
		if got := ScaleFor(c.a, c.from); got != c.to {
			t.Errorf("ScaleFor(%s, %d) = %d, want %d", c.a, c.from, got, c.to)
		}
	}
}

func TestTimes(t *testing.T) {
	for ratio, want := range map[float64]string{3.44: "3.4x", 42.4: "42x", 1004: "over 100x"} {
		if got := times(ratio); got != want {
			t.Errorf("times(%v) = %q, want %q", ratio, got, want)
		}
	}
}

// Backends are compared with the others of their own route only: a photo
// server isn't "slow" because the NAS next to it answers faster.
func TestLatencyComparedWithinRoute(t *testing.T) {
	views := []BackendView{
		{Name: "photos-1", Route: "photos", Healthy: true, AvgLatencyMs: 100},
		{Name: "photos-2", Route: "photos", Healthy: true, AvgLatencyMs: 120},
		{Name: "nas", Route: "nas", Healthy: true, AvgLatencyMs: 2},
	}
	if m, ok := medianLatencyOfOthers(views, "photos-2", "photos", 0); !ok || m != 100 {
		t.Errorf("median for photos-2 = %v, %v; want 100 (photos-1 only)", m, ok)
	}
	if _, ok := medianLatencyOfOthers(views, "nas", "nas", 0); ok {
		t.Error("nas has no peers: there's nothing to compare it with")
	}
}
