package control

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/guy-uy/unilb/internal/balancer"
)

// Mode is how much the control plane is allowed to do on its own.
type Mode string

const (
	ModeOff     Mode = "off"     // do nothing; the advisor isn't even asked (costs nothing)
	ModeSuggest Mode = "suggest" // ask the advisor, show suggestions, wait for a human to approve
	ModeAuto    Mode = "auto"    // ask the advisor and apply its suggestions (within guardrails)
)

// ParseMode turns text into a Mode, rejecting anything unknown.
func ParseMode(s string) (Mode, error) {
	switch m := Mode(s); m {
	case ModeOff, ModeSuggest, ModeAuto:
		return m, nil
	default:
		return "", fmt.Errorf("mode must be off, suggest or auto, got %q", s)
	}
}

// Settings configure the controller.
type Settings struct {
	Mode     Mode
	Interval time.Duration // how often to look and decide

	// Guardrails: limits that apply to EVERY suggestion, whoever made it.
	MinScale int           // never scale a backend below this % (so it still gets some traffic)
	Cooldown time.Duration // after changing a backend, leave it alone this long

	// Thresholds define slow / normal / failing; Verify vetoes advisors that contradict them.
	Thresholds Thresholds

	// Policy is optional plain-English guidance for the AI advisor,
	// e.g. "Prefer the cloud VMs; use home machines only as overflow at night".
	Policy string

	// FeedbackFile, if set, records every suggestion a human approved or
	// rejected (JSON lines). It's the dataset for evaluating or fine-tuning
	// the AI on YOUR judgement later.
	FeedbackFile string
}

// Pending is a suggestion waiting for a human to approve it (suggest mode).
type Pending struct {
	ID        int       `json:"id"`
	Backend   string    `json:"backend"`
	FromScale int       `json:"from_scale"`
	ToScale   int       `json:"to_scale"`
	Reason    string    `json:"reason"`
	Advisor   string    `json:"advisor"` // which brain suggested it
	CreatedAt time.Time `json:"created_at"`

	obs Observation // what the advisor saw, kept for the feedback dataset
}

// Decision is a change that was actually applied, kept for the history log.
type Decision struct {
	Time      time.Time `json:"time"`
	Backend   string    `json:"backend"`
	FromScale int       `json:"from_scale"`
	ToScale   int       `json:"to_scale"`
	Reason    string    `json:"reason"`
	Advisor   string    `json:"advisor"` // which brain suggested it
	By        string    `json:"by"`      // "auto" or "approved by human"
}

// Veto is a suggestion that Verify blocked because it contradicted the data.
type Veto struct {
	Time    time.Time `json:"time"`
	Backend string    `json:"backend"`
	Action  Action    `json:"action"`
	Reason  string    `json:"reason"` // the advisor's reason
	Advisor string    `json:"advisor"`
	Veto    string    `json:"veto"` // why it was blocked
}

const (
	maxHistory = 50
	maxVetoes  = 20
	// minStep is the dead zone: scale changes smaller than this are ignored.
	minStep = 10
	// rejectSnooze: after a human rejects a suggestion, the same suggestion
	// (same backend, same direction) isn't shown again for this long.
	rejectSnooze = 10 * time.Minute
)

func abs(n int) int {
	if n < 0 {
		return -n
	}
	return n
}

// Controller runs the advisor on a timer and applies (or proposes) its suggestions.
type Controller struct {
	backends []*balancer.Backend
	byName   map[string]*balancer.Backend
	advisor  Advisor
	settings Settings

	// Everything below is shared between the timer goroutine and the admin
	// API's goroutines, so it's protected by one mutex (the bathroom key).
	mu            sync.Mutex
	mode          Mode
	policy        string
	pending       []Pending
	history       []Decision
	vetoes        []Veto
	vetoCount     int
	nextID        int
	lastRun       time.Time
	lastError     string
	lastLatencyMs float64
	lastChanged   map[*balancer.Backend]time.Time
	snoozed       map[snoozeKey]time.Time // rejected suggestions -> until when
	prevStats     map[*balancer.Backend]balancer.Snapshot
	prevTime      time.Time
}

// New creates a controller.
func New(backends []*balancer.Backend, advisor Advisor, s Settings) *Controller {
	byName := make(map[string]*balancer.Backend, len(backends))
	for _, b := range backends {
		byName[b.Name] = b
	}
	return &Controller{
		backends:    backends,
		byName:      byName,
		advisor:     advisor,
		settings:    s,
		mode:        s.Mode,
		policy:      s.Policy,
		nextID:      1,
		lastChanged: make(map[*balancer.Backend]time.Time),
		snoozed:     make(map[snoozeKey]time.Time),
		prevStats:   make(map[*balancer.Backend]balancer.Snapshot),
		prevTime:    time.Now(),
	}
}

// Inherit takes over what old remembers about the backends both share
// (after a config reload): when each was last changed (so the cooldown
// holds), snoozed and pending suggestions, the history and the vetoes.
func (c *Controller) Inherit(old *Controller) {
	old.mu.Lock()
	defer old.mu.Unlock()
	c.mu.Lock()
	defer c.mu.Unlock()
	shared := func(name string) (*balancer.Backend, bool) {
		b, ok := c.byName[name]
		return b, ok && old.byName[name] == b
	}
	for name, b := range old.byName {
		if _, ok := shared(name); !ok {
			continue
		}
		if t, ok := old.lastChanged[b]; ok {
			c.lastChanged[b] = t
		}
		if s, ok := old.prevStats[b]; ok {
			c.prevStats[b] = s
		}
	}
	for k, until := range old.snoozed {
		if _, ok := shared(k.backend); ok {
			c.snoozed[k] = until
		}
	}
	for _, p := range old.pending {
		if b, ok := shared(p.Backend); ok && b.Scale() == p.FromScale {
			c.pending = append(c.pending, p)
		}
	}
	c.history = append([]Decision{}, old.history...)
	c.vetoes = append([]Veto{}, old.vetoes...)
	c.vetoCount = old.vetoCount
	c.nextID = max(c.nextID, old.nextID) // suggestion ids stay unique
	c.prevTime = old.prevTime
}

// Run ticks every Interval until ctx is cancelled.
func (c *Controller) Run(ctx context.Context) {
	ticker := time.NewTicker(c.settings.Interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			c.Tick(ctx, now)
		}
	}
}

// Tick is one round of "look, think, check, act".
func (c *Controller) Tick(ctx context.Context, now time.Time) {
	// 1. LOOK: take a snapshot of all backends.
	c.mu.Lock()
	obs := c.observe(now)
	mode := c.mode
	c.mu.Unlock()

	if mode == ModeOff {
		return
	}

	// 2. THINK: ask the advisor. We do NOT hold the lock here: an AI model
	// can take seconds to answer, and the admin API must stay responsive.
	// The timeout makes sure a stuck advisor can't block the next tick.
	thinkCtx, cancel := context.WithTimeout(ctx, c.settings.Interval)
	started := time.Now()
	suggestions, err := c.advisor.Advise(thinkCtx, obs)
	took := time.Since(started)
	cancel()

	c.mu.Lock()
	defer c.mu.Unlock()
	c.lastRun = now
	c.lastError = ""
	c.lastLatencyMs = float64(took.Milliseconds())
	if err != nil {
		// If the brain fails, we do nothing: traffic keeps flowing with the
		// current settings. The data plane never depends on the brain.
		c.lastError = err.Error()
		log.Printf("control: advisor %s failed: %v", c.advisor.Name(), err)
		return
	}

	// Old suggestions are stale: the situation has changed since. But when the
	// advisor repeats the same one, it keeps its ID and age, so a human who is
	// about to click Approve isn't pulled from under their mouse.
	previous := c.pending
	c.pending = nil
	for _, s := range suggestions {
		// 3. CHECK the facts: veto anything that contradicts the numbers.
		if view, ok := viewOf(obs, s.Backend); ok {
			if verr := Verify(view, s, c.settings.Thresholds, c.policy != ""); verr != nil {
				c.recordVeto(Veto{Time: now, Backend: s.Backend, Action: ActionOf(s, view.Scale),
					Reason: s.Reason, Advisor: s.Source, Veto: verr.Error()})
				continue
			}
		}
		// ...and the guardrails: size and frequency limits.
		b, to, err := c.check(s, now)
		if err != nil {
			log.Printf("control: ignored suggestion for %s: %v", s.Backend, err)
			continue
		}

		// 4. ACT, depending on the mode.
		switch c.mode {
		case ModeAuto:
			c.apply(b, to, s.Reason, s.Source, "auto", now)
		case ModeSuggest:
			key := snoozeKey{b.Name, ActionOf(Suggestion{Scale: to}, b.Scale())}
			if until, ok := c.snoozed[key]; ok && now.Before(until) {
				continue // a human said no to this recently
			}
			p := Pending{
				ID: c.nextID, Backend: b.Name, FromScale: b.Scale(), ToScale: to,
				Reason: s.Reason, Advisor: s.Source, CreatedAt: now, obs: obs,
			}
			if i := slices.IndexFunc(previous, func(old Pending) bool {
				return old.Backend == p.Backend && old.FromScale == p.FromScale && old.ToScale == p.ToScale
			}); i >= 0 {
				p.ID, p.CreatedAt = previous[i].ID, previous[i].CreatedAt // same suggestion, fresher data
			} else {
				log.Printf("control: SUGGESTION #%d %s scale %d%% -> %d%% [%s]: %s", p.ID, b.Name, p.FromScale, to, s.Source, s.Reason)
				c.nextID++
			}
			c.pending = append(c.pending, p)
		}
	}
}

func viewOf(obs Observation, name string) (BackendView, bool) {
	for _, b := range obs.Backends {
		if b.Name == name {
			return b, true
		}
	}
	return BackendView{}, false
}

// recordVeto keeps the last few vetoes for the admin API. Must be called with c.mu held.
func (c *Controller) recordVeto(v Veto) {
	c.vetoCount++
	c.vetoes = append(c.vetoes, v)
	if len(c.vetoes) > maxVetoes {
		c.vetoes = c.vetoes[len(c.vetoes)-maxVetoes:]
	}
	log.Printf("control: VETOED %s %s from %s: %s", v.Action, v.Backend, v.Advisor, v.Veto)
}

// observe builds the Observation. Stats are running totals, so we subtract
// the previous snapshot to get "what happened during this window".
// Must be called with c.mu held.
func (c *Controller) observe(now time.Time) Observation {
	shares := balancer.Shares(c.backends)
	obs := Observation{
		Time:          now,
		LocalTime:     now.Local().Format("Mon 15:04"),
		WindowSeconds: now.Sub(c.prevTime).Round(time.Millisecond).Seconds(),
		Policy:        c.policy,
	}
	for _, b := range c.backends {
		snap := b.Stats.Snapshot()
		prev := c.prevStats[b]
		v := BackendView{
			Name:         b.Name,
			Route:        b.Route,
			Platform:     b.Platform,
			Notes:        b.Notes,
			Healthy:      b.Healthy(),
			Locked:       b.Locked(),
			Weight:       b.Weight(),
			Scale:        b.Scale(),
			SharePercent: math.Round(shares[b]*10) / 10,
			Requests:     snap.Requests - prev.Requests,
			Failures:     snap.Failures - prev.Failures,
			InFlight:     snap.InFlight,
			// One decimal, not whole ms: a local backend can answer in 0.3ms,
			// and rounding that to 0 would make it look like "no data".
			AvgLatencyMs:       math.Round(snap.AvgLatencyMs*10) / 10,
			PrevAvgLatencyMs:   math.Round(prev.AvgLatencyMs*10) / 10,
			SecondsSinceChange: -1,
		}
		if v.Requests > 0 {
			v.ErrorRate = math.Round(float64(v.Failures)/float64(v.Requests)*100) / 100
		}
		v.EnoughData = v.Requests >= c.settings.Thresholds.MinSamples
		if last, ok := c.lastChanged[b]; ok {
			v.SecondsSinceChange = int(now.Sub(last).Seconds())
		}
		obs.Backends = append(obs.Backends, v)
		c.prevStats[b] = snap
	}
	c.prevTime = now

	// Do the math for the advisor: how each backend compares with the others,
	// and which way its latency is moving.
	for i := range obs.Backends {
		b := &obs.Backends[i]
		if median, ok := medianLatencyOfOthers(obs.Backends, b.Name, b.Route, 0); ok && b.AvgLatencyMs > 0 {
			b.LatencyVsOthers = math.Round(b.AvgLatencyMs/median*10) / 10
		}
		b.LatencyTrend = trend(b.PrevAvgLatencyMs, b.AvgLatencyMs)
	}

	// The last 5 decisions (copied, so the advisor can't change our history).
	obs.RecentDecisions = append([]Decision{}, c.history[max(0, len(c.history)-5):]...)
	return obs
}

// check applies the guardrails to one suggestion. It returns the backend and
// the (possibly trimmed) scale to use, or an error explaining the refusal.
// Must be called with c.mu held.
func (c *Controller) check(s Suggestion, now time.Time) (*balancer.Backend, int, error) {
	b, ok := c.byName[s.Backend]
	if !ok {
		return nil, 0, fmt.Errorf("no backend named %q", s.Backend)
	}
	if b.Locked() {
		return nil, 0, fmt.Errorf("backend is locked by a human")
	}
	if !b.Healthy() {
		return nil, 0, fmt.Errorf("backend is down; health checks handle that")
	}
	if last, ok := c.lastChanged[b]; ok && now.Sub(last) < c.settings.Cooldown {
		return nil, 0, fmt.Errorf("changed %s ago, cooldown is %s", now.Sub(last).Round(time.Second), c.settings.Cooldown)
	}

	// Trim the change: never more than half or double in one step, and stay
	// within [MinScale, 100]. Small steps mean a wrong decision is a small mistake.
	from := b.Scale()
	to := min(max(s.Scale, from/2, c.settings.MinScale, 1), from*2, 100)
	if to == from {
		return nil, 0, fmt.Errorf("no change after guardrails (%d%%)", from)
	}
	// Dead zone: ignore tiny changes (like 100% -> 98%). They make no real
	// difference to traffic, and constant fiddling makes the system jittery.
	// Thermostats do the same: they don't react to 0.1 degree changes.
	// Small steps that land exactly on a limit (the floor or 100%) are allowed.
	if abs(to-from) < minStep && to != c.settings.MinScale && to != 100 {
		return nil, 0, fmt.Errorf("change %d%% -> %d%% is too small to matter (dead zone is %d points)", from, to, minStep)
	}
	return b, to, nil
}

// apply changes a backend's scale and records it. Must be called with c.mu held.
func (c *Controller) apply(b *balancer.Backend, to int, reason, advisor, by string, now time.Time) {
	from := b.Scale()
	b.SetScale(to)
	c.lastChanged[b] = now
	c.history = append(c.history, Decision{Time: now, Backend: b.Name, FromScale: from, ToScale: to, Reason: reason, Advisor: advisor, By: by})
	if len(c.history) > maxHistory {
		c.history = c.history[len(c.history)-maxHistory:]
	}
	log.Printf("control: %s scale %d%% -> %d%% (%s, %s): %s", b.Name, from, to, by, advisor, reason)
}

// Approve applies a pending suggestion (suggest mode). The guardrails are
// checked AGAIN, because things may have changed since it was suggested.
func (c *Controller) Approve(id int, want Match) (Decision, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	i, p, err := c.findPending(id, want)
	if err != nil {
		return Decision{}, err
	}
	now := time.Now()
	b, to, err := c.check(Suggestion{Backend: p.Backend, Scale: p.ToScale, Reason: p.Reason}, now)
	if err != nil {
		return Decision{}, err
	}
	c.apply(b, to, p.Reason, p.Advisor, "approved by human", now)
	c.pending = append(c.pending[:i], c.pending[i+1:]...)
	c.recordFeedback(p, "approved", now)
	return c.history[len(c.history)-1], nil
}

// Reject discards a pending suggestion and records that a human said no.
func (c *Controller) Reject(id int, want Match) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	i, p, err := c.findPending(id, want)
	if err != nil {
		return err
	}
	c.pending = append(c.pending[:i], c.pending[i+1:]...)
	c.snoozed[snoozeKey{p.Backend, ActionOf(Suggestion{Scale: p.ToScale}, p.FromScale)}] = time.Now().Add(rejectSnooze)
	log.Printf("control: suggestion #%d for %s rejected by human (snoozed for %s)", id, p.Backend, rejectSnooze)
	c.recordFeedback(p, "rejected", time.Now())
	return nil
}

// snoozeKey identifies "the same suggestion" for snoozing: backend + direction.
type snoozeKey struct {
	backend string
	action  Action
}

// Match is what the human saw when they clicked. IDs restart at 1 when the
// load balancer restarts, so "approve #1" from an old dashboard tab could
// hit a DIFFERENT suggestion #1. With a Match, the change only happens if
// the suggestion is still the one that was shown ("optimistic concurrency").
// Empty fields are not checked.
type Match struct {
	Backend string `json:"backend"`
	ToScale int    `json:"to_scale"`
}

func (c *Controller) findPending(id int, want Match) (int, Pending, error) {
	for i, p := range c.pending {
		if p.ID != id {
			continue
		}
		if (want.Backend != "" && want.Backend != p.Backend) || (want.ToScale != 0 && want.ToScale != p.ToScale) {
			return 0, Pending{}, fmt.Errorf("%w: suggestion #%d is now %s -> %d%%, not what you saw", ErrChanged, id, p.Backend, p.ToScale)
		}
		return i, p, nil
	}
	return 0, Pending{}, fmt.Errorf("%w: no pending suggestion #%d (it was applied, rejected, or replaced)", ErrChanged, id)
}

// ErrChanged means the suggestion is gone or no longer what the caller saw.
var ErrChanged = errors.New("suggestion changed")

// FeedbackRecord is one line of the feedback dataset.
type FeedbackRecord struct {
	Time        time.Time   `json:"time"`
	Verdict     string      `json:"verdict"` // "approved" or "rejected"
	Backend     string      `json:"backend"`
	Action      Action      `json:"action"`
	FromScale   int         `json:"from_scale"`
	ToScale     int         `json:"to_scale"`
	Reason      string      `json:"reason"`
	Advisor     string      `json:"advisor"`
	Observation Observation `json:"observation"`
}

// recordFeedback appends a human verdict to the feedback file. Errors are
// logged, never fatal: losing one training example must not break anything.
// Must be called with c.mu held.
func (c *Controller) recordFeedback(p Pending, verdict string, now time.Time) {
	if c.settings.FeedbackFile == "" {
		return
	}
	rec := FeedbackRecord{
		Time: now, Verdict: verdict, Backend: p.Backend,
		Action:    ActionOf(Suggestion{Scale: p.ToScale}, p.FromScale),
		FromScale: p.FromScale, ToScale: p.ToScale, Reason: p.Reason, Advisor: p.Advisor,
		Observation: p.obs,
	}
	line, err := json.Marshal(rec)
	if err != nil {
		log.Printf("control: feedback: %v", err)
		return
	}
	if err := os.MkdirAll(filepath.Dir(c.settings.FeedbackFile), 0o755); err != nil {
		log.Printf("control: feedback: %v", err)
		return
	}
	f, err := os.OpenFile(c.settings.FeedbackFile, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		log.Printf("control: feedback: %v", err)
		return
	}
	defer f.Close()
	if _, err := f.Write(append(line, '\n')); err != nil {
		log.Printf("control: feedback: %v", err)
	}
}

// SetMode switches between off, suggest and auto while running.
func (c *Controller) SetMode(m Mode) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if m != c.mode {
		log.Printf("control: mode %s -> %s", c.mode, m)
	}
	c.mode = m
	c.pending = nil
}

// SetPolicy replaces the plain-English policy given to the AI advisor.
func (c *Controller) SetPolicy(p string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.policy = p
	log.Printf("control: policy updated (%d characters)", len(p))
}

// Status is what the admin API shows about the control plane.
type Status struct {
	Mode          Mode       `json:"mode"`
	Advisor       string     `json:"advisor"`
	Interval      string     `json:"interval"`
	Policy        string     `json:"policy"`
	LastRun       time.Time  `json:"last_run,omitzero"`
	LastError     string     `json:"last_error,omitempty"`
	LastLatencyMs float64    `json:"last_latency_ms"` // how long the advisor took to answer
	Pending       []Pending  `json:"pending"`
	History       []Decision `json:"history"`
	Vetoes        []Veto     `json:"vetoes"`
	VetoCount     int        `json:"veto_count"`
}

// Status returns a copy of the controller's current state.
func (c *Controller) Status() Status {
	c.mu.Lock()
	defer c.mu.Unlock()
	return Status{
		Mode:          c.mode,
		Advisor:       c.advisor.Name(),
		Interval:      c.settings.Interval.String(),
		Policy:        c.policy,
		LastRun:       c.lastRun,
		LastError:     c.lastError,
		LastLatencyMs: c.lastLatencyMs,
		Pending:       append([]Pending{}, c.pending...),  // copies, so callers can't
		History:       append([]Decision{}, c.history...), // change our data by accident
		Vetoes:        append([]Veto{}, c.vetoes...),
		VetoCount:     c.vetoCount,
	}
}
