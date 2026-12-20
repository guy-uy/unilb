// Package control is the control plane: the slow, thinking part of the load
// balancer that runs every few seconds, looks at the stats, and adjusts how
// traffic is split. It never touches individual requests (that's the proxy's job).
//
// The pipeline on every tick:
//
//		observe -> Advisor proposes -> Verify (facts) -> guardrails (limits) -> mode (off/suggest/auto)
//
//	  - An Advisor (the "brain") looks at an Observation and proposes Suggestions.
//	    Rules (rules.go) or a local AI model (ollama.go), same interface.
//	  - Verify (this file) vetoes proposals that contradict hard evidence, e.g.
//	    "give more traffic to the backend that is 20x slower". The AI decides the
//	    grey areas; it is never allowed to argue with the numbers.
//	  - The Controller (controller.go) applies guardrails (limits on size and
//	    frequency of changes) and the mode, so even a verified suggestion can
//	    only make small, reversible changes.
package control

import (
	"context"
	"fmt"
	"slices"
	"time"
)

// Observation is everything the advisor gets to see on one tick.
// It is sent as JSON to the AI model, so field names are written for a reader.
type Observation struct {
	Time          time.Time     `json:"time"`
	LocalTime     string        `json:"local_time"`     // e.g. "Thu 23:40", for time-based policies
	WindowSeconds float64       `json:"window_seconds"` // time since the previous observation
	Policy        string        `json:"policy,omitempty"`
	Backends      []BackendView `json:"backends"`

	// RecentDecisions are the last few changes that were applied, so the
	// advisor knows "I just turned server-2 down" and can avoid flip-flopping.
	RecentDecisions []Decision `json:"recent_decisions"`
}

// BackendView is one backend as the advisor sees it.
type BackendView struct {
	Name     string `json:"name"`
	Route    string `json:"route,omitempty"`    // the app it serves; backends are only compared within a route
	Platform string `json:"platform,omitempty"` // e.g. "cloud", "vm", "lan", "home" (from config)
	Notes    string `json:"notes,omitempty"`    // free text from the operator, e.g. "friend's laptop"
	Healthy  bool   `json:"healthy"`
	Locked   bool   `json:"locked"`
	Weight   int    `json:"weight"` // set by the human
	Scale    int    `json:"scale"`  // set by the control plane, 1-100 %

	SharePercent float64 `json:"share_percent"` // % of traffic it's getting now
	Requests     int64   `json:"requests"`      // requests during this window
	Failures     int64   `json:"failures"`      // failed requests during this window
	InFlight     int64   `json:"in_flight"`
	AvgLatencyMs float64 `json:"avg_latency_ms"`

	// PrevAvgLatencyMs is the average at the previous observation. Comparing
	// the two shows the TREND: 1000 -> 155 means "getting better fast",
	// even though 155 alone looks slow.
	PrevAvgLatencyMs float64 `json:"prev_avg_latency_ms"`

	// Pre-computed for the advisor. Small AI models are bad at arithmetic,
	// so we do the math and let the model do the judging.
	LatencyVsOthers    float64 `json:"latency_vs_others"`    // 1.0 = same as the others' median, 3.0 = 3x slower
	LatencyTrend       string  `json:"latency_trend"`        // "rising", "falling", "stable" or "unknown"
	ErrorRate          float64 `json:"error_rate"`           // failures / requests in the window, 0-1
	EnoughData         bool    `json:"enough_data"`          // requests >= the minimum needed to judge
	SecondsSinceChange int     `json:"seconds_since_change"` // since the control plane last changed it; -1 = never
}

// Suggestion is one change an advisor proposes.
type Suggestion struct {
	Backend string `json:"backend"`
	Scale   int    `json:"scale"`  // the new scale it wants, in %
	Reason  string `json:"reason"` // plain-English explanation, shown to the human

	// Source is which advisor made it ("rules", "ollama:llama3.2 ..."). It's
	// set by our code, never parsed from the AI's answer (json:"-"), so the
	// model can't claim a suggestion came from someone else.
	Source string `json:"-"`
}

// Advisor is the "brain". Anything with these two methods can be plugged in.
type Advisor interface {
	Name() string
	Advise(ctx context.Context, obs Observation) ([]Suggestion, error)
}

// Action is the direction of a change. Advisors that are AI models choose
// one of these three words instead of inventing numbers: a small, fixed menu
// is far more reliable for small models, and our code turns it into a scale.
type Action string

const (
	ActionDecrease Action = "decrease"
	ActionIncrease Action = "increase"
	ActionHold     Action = "hold"
)

// ScaleFor turns an action into a new scale: one step = halve or double.
func ScaleFor(a Action, current int) int {
	switch a {
	case ActionDecrease:
		return current / 2
	case ActionIncrease:
		return min(current*2, 100)
	default:
		return current
	}
}

// ActionOf tells which direction a suggestion goes.
func ActionOf(s Suggestion, current int) Action {
	switch {
	case s.Scale < current:
		return ActionDecrease
	case s.Scale > current:
		return ActionIncrease
	default:
		return ActionHold
	}
}

// Thresholds are the numbers that define "slow", "normal", "failing" and
// "enough data". The rules use them to decide; Verify uses the same numbers
// to veto any advisor that contradicts them.
type Thresholds struct {
	MinSamples   int64         // requests needed in a window before judging a backend
	SlowRatio    float64       // latency_vs_others above this = slow (e.g. 3)
	RecoverRatio float64       // latency_vs_others at or below this = normal (e.g. 1.5)
	MaxErrorRate float64       // error_rate at or above this = failing (e.g. 0.2)
	ProbeAfter   time.Duration // re-test a turned-down backend with little data after this long
}

// Verify checks one suggestion against the facts. It returns an error (the
// veto reason) when the suggestion goes against hard evidence. In between
// the hard limits, the advisor's judgement stands.
//
// policySet relaxes one rule: when the operator wrote a policy (e.g. "keep
// home machines light at night"), the advisor may turn down a backend that
// is performing fine, because the policy can be a reason the numbers can't show.
func Verify(b BackendView, s Suggestion, th Thresholds, policySet bool) error {
	failing := b.EnoughData && b.ErrorRate >= th.MaxErrorRate
	normal := b.EnoughData && b.LatencyVsOthers > 0 && b.LatencyVsOthers <= th.RecoverRatio && b.ErrorRate < th.MaxErrorRate/2

	switch ActionOf(s, b.Scale) {
	case ActionIncrease:
		if failing {
			return fmt.Errorf("won't raise %s: %.0f%% of its requests are failing", b.Name, b.ErrorRate*100)
		}
		// Only raise a backend that has proven it's back to normal. A slow one
		// that is improving ("falling") waits until it's actually normal: raising
		// it too early just sends users back to a slow machine.
		if b.EnoughData && b.LatencyVsOthers > th.RecoverRatio {
			return fmt.Errorf("won't raise %s: it is still %.1fx slower than the others (raise at %.1fx or less)", b.Name, b.LatencyVsOthers, th.RecoverRatio)
		}
		if !b.EnoughData {
			recent := b.SecondsSinceChange >= 0 && time.Duration(b.SecondsSinceChange)*time.Second < th.ProbeAfter
			if recent {
				return fmt.Errorf("won't raise %s yet: too little data, and it was changed %ds ago (re-test after %s)", b.Name, b.SecondsSinceChange, th.ProbeAfter)
			}
		}
	case ActionDecrease:
		if policySet {
			return nil // an operator policy may justify it; guardrails still limit the size
		}
		if normal {
			return fmt.Errorf("won't lower %s: it is performing normally (%.1fx the others, %.0f%% errors)", b.Name, b.LatencyVsOthers, b.ErrorRate*100)
		}
		if !b.EnoughData {
			return fmt.Errorf("won't lower %s: only %d requests, not enough evidence", b.Name, b.Requests)
		}
	}
	return nil
}

// medianLatencyOfOthers returns the median latency of the healthy backends
// other than `except` that handled at least minRequests in the window.
// (The median is the middle value, so one extreme backend can't skew it.)
func medianLatencyOfOthers(backends []BackendView, except, route string, minRequests int64) (float64, bool) {
	var lat []float64
	for _, b := range backends {
		if b.Name != except && b.Route == route && b.Healthy && b.Requests >= minRequests && b.AvgLatencyMs > 0 {
			lat = append(lat, b.AvgLatencyMs)
		}
	}
	if len(lat) == 0 {
		return 0, false
	}
	slices.Sort(lat)
	mid := len(lat) / 2
	if len(lat)%2 == 0 {
		return (lat[mid-1] + lat[mid]) / 2, true
	}
	return lat[mid], true
}

// trend describes how latency moved since the previous observation.
func trend(prev, now float64) string {
	switch {
	case prev <= 0 || now <= 0:
		return "unknown"
	case now > prev*1.1:
		return "rising"
	case now < prev*0.9:
		return "falling"
	default:
		return "stable"
	}
}
