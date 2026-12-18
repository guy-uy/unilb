package control

import (
	"context"
	"errors"
	"net/url"
	"testing"
	"time"

	"universal-lb/internal/balancer"
)

// fakeAdvisor returns whatever the test tells it to, and counts calls.
type fakeAdvisor struct {
	suggestions []Suggestion
	err         error
	calls       int
	lastObs     Observation
}

func (f *fakeAdvisor) Name() string { return "fake" }
func (f *fakeAdvisor) Advise(_ context.Context, obs Observation) ([]Suggestion, error) {
	f.calls++
	f.lastObs = obs
	return f.suggestions, f.err
}

func setup(mode Mode, suggestions ...Suggestion) (*Controller, *fakeAdvisor, []*balancer.Backend) {
	var backends []*balancer.Backend
	for _, name := range []string{"a", "b"} {
		u, _ := url.Parse("http://" + name + ".test")
		backends = append(backends, balancer.NewBackend(name, u, 1))
	}
	adv := &fakeAdvisor{suggestions: suggestions}
	c := New(backends, adv, Settings{Mode: mode, Interval: 10 * time.Second, MinScale: 10, Cooldown: 30 * time.Second})
	return c, adv, backends
}

var t0 = time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)

func TestModeOffDoesNothing(t *testing.T) {
	c, adv, backends := setup(ModeOff, Suggestion{Backend: "b", Scale: 50, Reason: "slow"})
	c.Tick(context.Background(), t0)
	if adv.calls != 0 {
		t.Error("advisor was called in off mode")
	}
	if backends[1].Scale() != 100 {
		t.Error("scale changed in off mode")
	}
}

func TestModeAutoApplies(t *testing.T) {
	c, _, backends := setup(ModeAuto, Suggestion{Backend: "b", Scale: 50, Reason: "slow"})
	c.Tick(context.Background(), t0)
	if backends[1].Scale() != 50 {
		t.Errorf("scale = %d, want 50", backends[1].Scale())
	}
	if h := c.Status().History; len(h) != 1 || h[0].By != "auto" {
		t.Errorf("history = %+v", h)
	}
}

func TestModeSuggestWaitsForApproval(t *testing.T) {
	c, _, backends := setup(ModeSuggest, Suggestion{Backend: "b", Scale: 50, Reason: "slow"})
	c.Tick(context.Background(), t0)

	if backends[1].Scale() != 100 {
		t.Fatal("suggest mode changed the scale without approval")
	}
	p := c.Status().Pending
	if len(p) != 1 || p[0].ToScale != 50 {
		t.Fatalf("pending = %+v", p)
	}
	if _, err := c.Approve(p[0].ID); err != nil {
		t.Fatal(err)
	}
	if backends[1].Scale() != 50 {
		t.Errorf("scale = %d after approval, want 50", backends[1].Scale())
	}
	if _, err := c.Approve(p[0].ID); err == nil {
		t.Error("approving the same suggestion twice should fail")
	}
}

func TestGuardrailsLimitStepAndFloor(t *testing.T) {
	// The advisor asks for 1%: guardrails allow at most halving (100 -> 50).
	c, _, backends := setup(ModeAuto, Suggestion{Backend: "b", Scale: 1, Reason: "very slow"})
	c.Tick(context.Background(), t0)
	if backends[1].Scale() != 50 {
		t.Fatalf("scale = %d, want 50 (max halving per step)", backends[1].Scale())
	}
	// Repeated ticks after the cooldown: 50 -> 25 -> 12 -> 10 (floor), never lower.
	for i := 1; i <= 5; i++ {
		c.Tick(context.Background(), t0.Add(time.Duration(i)*time.Minute))
	}
	if backends[1].Scale() != 10 {
		t.Errorf("scale = %d, want the 10%% floor", backends[1].Scale())
	}
}

func TestGuardrailCooldown(t *testing.T) {
	c, _, backends := setup(ModeAuto, Suggestion{Backend: "b", Scale: 1, Reason: "slow"}) // keeps asking to go lower
	c.Tick(context.Background(), t0)                                                      // 100 -> 50
	c.Tick(context.Background(), t0.Add(10*time.Second))                                  // too soon: ignored
	if backends[1].Scale() != 50 {
		t.Errorf("scale = %d, want 50 (cooldown)", backends[1].Scale())
	}
	c.Tick(context.Background(), t0.Add(40*time.Second)) // cooldown over: 50 -> 25
	if backends[1].Scale() != 25 {
		t.Errorf("scale = %d, want 25", backends[1].Scale())
	}
}

func TestGuardrailLocked(t *testing.T) {
	c, _, backends := setup(ModeAuto, Suggestion{Backend: "b", Scale: 50, Reason: "slow"})
	backends[1].SetLocked(true)
	c.Tick(context.Background(), t0)
	if backends[1].Scale() != 100 {
		t.Error("locked backend was changed")
	}
}

func TestAdvisorErrorChangesNothing(t *testing.T) {
	c, adv, backends := setup(ModeAuto, Suggestion{Backend: "b", Scale: 50, Reason: "slow"})
	adv.err = errors.New("AI service unavailable")
	c.Tick(context.Background(), t0)
	if backends[1].Scale() != 100 {
		t.Error("scale changed even though the advisor failed")
	}
	if c.Status().LastError == "" {
		t.Error("error not reported in status")
	}
}

func TestObservationUsesWindow(t *testing.T) {
	c, adv, backends := setup(ModeAuto)
	for range 5 {
		backends[0].Stats.Start()
		backends[0].Stats.Done(time.Millisecond, false)
	}
	c.Tick(context.Background(), t0)
	if got := adv.lastObs.Backends[0].Requests; got != 5 {
		t.Fatalf("first window requests = %d, want 5", got)
	}
	backends[0].Stats.Start()
	backends[0].Stats.Done(time.Millisecond, false)
	c.Tick(context.Background(), t0.Add(10*time.Second))
	if got := adv.lastObs.Backends[0].Requests; got != 1 {
		t.Errorf("second window requests = %d, want 1 (only the new one)", got)
	}
}

func TestObservationDoesTheMath(t *testing.T) {
	c, adv, backends := setup(ModeAuto)
	record := func(b *balancer.Backend, d time.Duration) {
		b.Stats.Start()
		b.Stats.Done(d, false)
	}
	record(backends[0], 50*time.Millisecond)
	record(backends[1], 500*time.Millisecond)
	c.Tick(context.Background(), t0)

	b := adv.lastObs.Backends[1]
	if b.LatencyVsOthers != 10 {
		t.Errorf("latency_vs_others = %v, want 10 (500ms vs 50ms)", b.LatencyVsOthers)
	}
	if b.LatencyTrend != "unknown" {
		t.Errorf("trend = %q on the first tick, want unknown", b.LatencyTrend)
	}

	for range 20 {
		record(backends[1], 50*time.Millisecond) // it recovers
	}
	c.Tick(context.Background(), t0.Add(10*time.Second))
	if got := adv.lastObs.Backends[1].LatencyTrend; got != "falling" {
		t.Errorf("trend = %q, want falling", got)
	}
}

func TestDecisionRecordsAdvisor(t *testing.T) {
	c, _, _ := setup(ModeAuto, Suggestion{Backend: "b", Scale: 50, Reason: "slow", Source: "rules"})
	c.Tick(context.Background(), t0)
	if h := c.Status().History; len(h) != 1 || h[0].Advisor != "rules" {
		t.Errorf("history = %+v, want advisor=rules", h)
	}
}

func TestGuardrailDeadZone(t *testing.T) {
	c, _, backends := setup(ModeAuto, Suggestion{Backend: "b", Scale: 98, Reason: "fiddling"})
	c.Tick(context.Background(), t0)
	if backends[1].Scale() != 100 {
		t.Errorf("scale = %d, want 100 (a 2-point change is in the dead zone)", backends[1].Scale())
	}
}
