// Package control is the control plane: the slow, thinking part of the load
// balancer that runs every few seconds, looks at the stats, and adjusts how
// traffic is split. It never touches individual requests (that's the proxy's job).
//
// It is split in two:
//
//   - An Advisor (the "brain") looks at an Observation and returns Suggestions.
//     Today: simple rules (rules.go). Later: an AI model. Same interface.
//   - The Controller (controller.go) decides what to DO with the suggestions,
//     depending on the mode (off / suggest / auto), and enforces guardrails so
//     a bad suggestion, from rules or from an AI, can never do serious damage.
package control

import (
	"context"
	"slices"
	"time"
)

// Observation is everything the advisor gets to see on one tick.
// Later, this exact struct will be turned into JSON and sent to the AI model.
type Observation struct {
	Time          time.Time     `json:"time"`
	WindowSeconds float64       `json:"window_seconds"` // time since the previous observation
	Backends      []BackendView `json:"backends"`

	// RecentDecisions are the last few changes that were applied, so the
	// advisor knows "I just turned server-2 down" and can avoid flip-flopping.
	RecentDecisions []Decision `json:"recent_decisions"`
}

// BackendView is one backend as the advisor sees it.
type BackendView struct {
	Name         string  `json:"name"`
	Healthy      bool    `json:"healthy"`
	Locked       bool    `json:"locked"`
	Weight       int     `json:"weight"`        // set by the human
	Scale        int     `json:"scale"`         // set by the control plane, 1-100 %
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
	LatencyVsOthers float64 `json:"latency_vs_others"` // 1.0 = same as the others' median, 3.0 = 3x slower
	LatencyTrend    string  `json:"latency_trend"`     // "rising", "falling" or "stable"
}

// Suggestion is one change the advisor proposes.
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

// medianLatencyOfOthers returns the median latency of the healthy backends
// other than `except` that handled at least minRequests in the window.
// (The median is the middle value, so one extreme backend can't skew it.)
func medianLatencyOfOthers(backends []BackendView, except string, minRequests int64) (float64, bool) {
	var lat []float64
	for _, b := range backends {
		if b.Name != except && b.Healthy && b.Requests >= minRequests && b.AvgLatencyMs > 0 {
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
