package control

import (
	"context"
	"fmt"
	"log"
	"math"
	"sync"
	"time"

	"universal-lb/internal/balancer"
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

const maxHistory = 50

// minStep is the dead zone: scale changes smaller than this are ignored.
const minStep = 10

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
	mu          sync.Mutex
	mode        Mode
	pending     []Pending
	history     []Decision
	nextID      int
	lastRun     time.Time
	lastError   string
	lastChanged map[*balancer.Backend]time.Time
	prevStats   map[*balancer.Backend]balancer.Snapshot
	prevTime    time.Time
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
		nextID:      1,
		lastChanged: make(map[*balancer.Backend]time.Time),
		prevStats:   make(map[*balancer.Backend]balancer.Snapshot),
		prevTime:    time.Now(),
	}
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

// Tick is one round of "look, think, act".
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
	suggestions, err := c.advisor.Advise(thinkCtx, obs)
	cancel()

	// 3. ACT, depending on the mode.
	c.mu.Lock()
	defer c.mu.Unlock()
	c.lastRun = now
	c.lastError = ""
	if err != nil {
		// If the brain fails, we do nothing: traffic keeps flowing with the
		// current settings. The data plane never depends on the brain.
		c.lastError = err.Error()
		log.Printf("control: advisor %s failed: %v", c.advisor.Name(), err)
		return
	}

	c.pending = nil // old suggestions are stale: the situation has changed since
	for _, s := range suggestions {
		b, to, err := c.check(s, now)
		if err != nil {
			log.Printf("control: ignored suggestion for %s: %v", s.Backend, err)
			continue
		}
		switch c.mode {
		case ModeAuto:
			c.apply(b, to, s.Reason, s.Source, "auto", now)
		case ModeSuggest:
			c.pending = append(c.pending, Pending{
				ID: c.nextID, Backend: b.Name, FromScale: b.Scale(), ToScale: to,
				Reason: s.Reason, Advisor: s.Source, CreatedAt: now,
			})
			log.Printf("control: SUGGESTION #%d %s scale %d%% -> %d%% [%s]: %s", c.nextID, b.Name, b.Scale(), to, s.Source, s.Reason)
			c.nextID++
		}
	}
}

// observe builds the Observation. Stats are running totals, so we subtract
// the previous snapshot to get "what happened during this window".
// Must be called with c.mu held.
func (c *Controller) observe(now time.Time) Observation {
	shares := balancer.Shares(c.backends)
	obs := Observation{Time: now, WindowSeconds: now.Sub(c.prevTime).Round(time.Millisecond).Seconds()}
	for _, b := range c.backends {
		snap := b.Stats.Snapshot()
		prev := c.prevStats[b]
		obs.Backends = append(obs.Backends, BackendView{
			Name:         b.Name,
			Healthy:      b.Healthy(),
			Locked:       b.Locked(),
			Weight:       b.Weight(),
			Scale:        b.Scale(),
			SharePercent: shares[b],
			Requests:     snap.Requests - prev.Requests,
			Failures:     snap.Failures - prev.Failures,
			InFlight:     snap.InFlight,
			AvgLatencyMs: snap.AvgLatencyMs,

			PrevAvgLatencyMs: prev.AvgLatencyMs,
		})
		c.prevStats[b] = snap
	}
	c.prevTime = now

	// Do the math for the advisor: how each backend compares with the others,
	// and which way its latency is moving.
	for i := range obs.Backends {
		b := &obs.Backends[i]
		if median, ok := medianLatencyOfOthers(obs.Backends, b.Name, 0); ok && b.AvgLatencyMs > 0 {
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
func (c *Controller) Approve(id int) (Decision, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	for i, p := range c.pending {
		if p.ID != id {
			continue
		}
		now := time.Now()
		b, to, err := c.check(Suggestion{Backend: p.Backend, Scale: p.ToScale, Reason: p.Reason}, now)
		if err != nil {
			return Decision{}, err
		}
		c.apply(b, to, p.Reason, p.Advisor, "approved by human", now)
		c.pending = append(c.pending[:i], c.pending[i+1:]...)
		return c.history[len(c.history)-1], nil
	}
	return Decision{}, fmt.Errorf("no pending suggestion #%d (suggestions expire at the next tick)", id)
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

// Status is what the admin API shows about the control plane.
type Status struct {
	Mode      Mode       `json:"mode"`
	Advisor   string     `json:"advisor"`
	Interval  string     `json:"interval"`
	LastRun   time.Time  `json:"last_run,omitzero"`
	LastError string     `json:"last_error,omitempty"`
	Pending   []Pending  `json:"pending"`
	History   []Decision `json:"history"`
}

// Status returns a copy of the controller's current state.
func (c *Controller) Status() Status {
	c.mu.Lock()
	defer c.mu.Unlock()
	return Status{
		Mode:      c.mode,
		Advisor:   c.advisor.Name(),
		Interval:  c.settings.Interval.String(),
		LastRun:   c.lastRun,
		LastError: c.lastError,
		Pending:   append([]Pending{}, c.pending...),  // copies, so callers can't
		History:   append([]Decision{}, c.history...), // change our data by accident
	}
}
