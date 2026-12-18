package control

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/guy-uy/unilb/internal/balancer"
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
	// MinSamples 0: these tests send no traffic, but still want suggestions to
	// reach the guardrails, so "no data" must count as enough data here.
	th := Thresholds{MinSamples: 0, SlowRatio: 3, RecoverRatio: 1.5, MaxErrorRate: 0.2, ProbeAfter: time.Minute}
	c := New(backends, adv, Settings{Mode: mode, Interval: 10 * time.Second, MinScale: 10, Cooldown: 30 * time.Second, Thresholds: th})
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
	if _, err := c.Approve(p[0].ID, Match{}); err != nil {
		t.Fatal(err)
	}
	if backends[1].Scale() != 50 {
		t.Errorf("scale = %d after approval, want 50", backends[1].Scale())
	}
	if _, err := c.Approve(p[0].ID, Match{}); err == nil {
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

// An advisor that contradicts the numbers is vetoed, and the veto is visible.
func TestVerifyVetoesContradictions(t *testing.T) {
	c, _, backends := setup(ModeAuto, Suggestion{Backend: "b", Scale: 100, Reason: "looks fine", Source: "ai"})
	backends[1].SetScale(50)
	for range 20 { // b fails half its requests
		backends[1].Stats.Start()
		backends[1].Stats.Done(10*time.Millisecond, true)
		backends[1].Stats.Start()
		backends[1].Stats.Done(10*time.Millisecond, false)
	}
	c.Tick(context.Background(), t0)

	if backends[1].Scale() != 50 {
		t.Errorf("scale = %d, want 50 (raising a failing backend must be vetoed)", backends[1].Scale())
	}
	st := c.Status()
	if st.VetoCount != 1 || len(st.Vetoes) != 1 || st.Vetoes[0].Advisor != "ai" || st.Vetoes[0].Action != ActionIncrease {
		t.Errorf("vetoes = %+v (count %d)", st.Vetoes, st.VetoCount)
	}
}

func TestRejectRecordsFeedback(t *testing.T) {
	c, _, backends := setup(ModeSuggest,
		Suggestion{Backend: "a", Scale: 50, Reason: "first", Source: "ai"},
		Suggestion{Backend: "b", Scale: 50, Reason: "second", Source: "ai"})
	file := filepath.Join(t.TempDir(), "data", "feedback.jsonl")
	c.settings.FeedbackFile = file
	c.Tick(context.Background(), t0)

	p := c.Status().Pending
	if len(p) != 2 {
		t.Fatalf("pending = %+v", p)
	}
	if err := c.Reject(p[0].ID, Match{}); err != nil {
		t.Fatal(err)
	}
	if err := c.Reject(p[0].ID, Match{}); err == nil {
		t.Error("rejecting twice should fail")
	}
	if _, err := c.Approve(p[1].ID, Match{}); err != nil {
		t.Fatal(err)
	}
	if backends[0].Scale() != 100 || backends[1].Scale() != 50 {
		t.Errorf("scales = %d, %d; want 100 (rejected) and 50 (approved)", backends[0].Scale(), backends[1].Scale())
	}

	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != 2 {
		t.Fatalf("feedback file has %d lines, want 2:\n%s", len(lines), data)
	}
	var rec FeedbackRecord
	if err := json.Unmarshal([]byte(lines[0]), &rec); err != nil {
		t.Fatal(err)
	}
	if rec.Verdict != "rejected" || rec.Backend != "a" || rec.Action != ActionDecrease || len(rec.Observation.Backends) != 2 {
		t.Errorf("first record = %+v", rec)
	}
}

func TestObservationSignals(t *testing.T) {
	c, adv, backends := setup(ModeAuto)
	backends[0].Platform, backends[0].Notes = "home", "friend's laptop"
	c.SetPolicy("keep home light")
	for range 10 {
		backends[0].Stats.Start()
		backends[0].Stats.Done(time.Millisecond, true)
	}
	c.Tick(context.Background(), t0)

	obs := adv.lastObs
	a := obs.Backends[0]
	if obs.Policy != "keep home light" || obs.LocalTime == "" {
		t.Errorf("policy = %q, local time = %q", obs.Policy, obs.LocalTime)
	}
	if a.Platform != "home" || a.Notes != "friend's laptop" || a.ErrorRate != 1 || !a.EnoughData || a.SecondsSinceChange != -1 {
		t.Errorf("backend view = %+v", a)
	}
}

// Very fast backends (under 1ms) must still count: rounding their latency
// to 0 would hide that another backend is hundreds of times slower.
func TestObservationSubMillisecond(t *testing.T) {
	c, adv, backends := setup(ModeAuto)
	backends[0].Stats.Start()
	backends[0].Stats.Done(400*time.Microsecond, false)
	backends[1].Stats.Start()
	backends[1].Stats.Done(250*time.Millisecond, false)
	c.Tick(context.Background(), t0)
	if got := adv.lastObs.Backends[1].LatencyVsOthers; got < 100 {
		t.Errorf("latency_vs_others = %v, want about 625 (250ms vs 0.4ms)", got)
	}
}

// A suggestion that is repeated tick after tick keeps its ID, so the human
// approving it isn't racing against the timer.
func TestRepeatedSuggestionKeepsID(t *testing.T) {
	c, adv, _ := setup(ModeSuggest, Suggestion{Backend: "b", Scale: 50, Reason: "slow"})
	c.Tick(context.Background(), t0)
	first := c.Status().Pending[0]
	c.Tick(context.Background(), t0.Add(10*time.Second))
	again := c.Status().Pending[0]
	if again.ID != first.ID || !again.CreatedAt.Equal(first.CreatedAt) {
		t.Errorf("repeated suggestion got a new identity: %+v then %+v", first, again)
	}
	adv.suggestions = []Suggestion{{Backend: "a", Scale: 50, Reason: "a is slow now"}}
	c.Tick(context.Background(), t0.Add(20*time.Second))
	if p := c.Status().Pending[0]; p.ID == first.ID {
		t.Error("a different suggestion should get a new ID")
	}
	if _, err := c.Approve(first.ID, Match{}); err == nil {
		t.Error("the replaced suggestion should be gone")
	}
}

// After a human rejects a suggestion, the advisor repeating it is ignored for a while.
func TestRejectSnoozes(t *testing.T) {
	c, _, _ := setup(ModeSuggest, Suggestion{Backend: "b", Scale: 50, Reason: "slow"})
	c.Tick(context.Background(), t0)
	if err := c.Reject(c.Status().Pending[0].ID, Match{}); err != nil {
		t.Fatal(err)
	}
	c.Tick(context.Background(), time.Now().Add(time.Minute))
	if p := c.Status().Pending; len(p) != 0 {
		t.Errorf("rejected suggestion came back right away: %+v", p)
	}
	c.Tick(context.Background(), time.Now().Add(rejectSnooze+time.Minute))
	if p := c.Status().Pending; len(p) != 1 {
		t.Errorf("after the snooze the suggestion should be allowed again, got %+v", p)
	}
}

// An old dashboard tab must not approve a different suggestion that got the
// same ID (IDs restart when the load balancer restarts).
func TestApproveChecksWhatWasShown(t *testing.T) {
	c, _, _ := setup(ModeSuggest, Suggestion{Backend: "b", Scale: 50, Reason: "slow"})
	c.Tick(context.Background(), t0)
	p := c.Status().Pending[0]
	if _, err := c.Approve(p.ID, Match{Backend: "someone-else", ToScale: p.ToScale}); !errors.Is(err, ErrChanged) {
		t.Errorf("wrong backend: err = %v, want ErrChanged", err)
	}
	if err := c.Reject(p.ID, Match{Backend: p.Backend, ToScale: p.ToScale + 1}); !errors.Is(err, ErrChanged) {
		t.Errorf("wrong scale: err = %v, want ErrChanged", err)
	}
	if _, err := c.Approve(p.ID, Match{Backend: p.Backend, ToScale: p.ToScale}); err != nil {
		t.Errorf("matching approve: %v", err)
	}
}
