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
	"time"
)

// Observation is everything the advisor gets to see on one tick.
// Later, this exact struct will be turned into JSON and sent to the AI model.
type Observation struct {
	Time     time.Time     `json:"time"`
	Window   time.Duration `json:"window"` // time since the previous observation
	Backends []BackendView `json:"backends"`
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
}

// Suggestion is one change the advisor proposes.
type Suggestion struct {
	Backend string `json:"backend"`
	Scale   int    `json:"scale"`  // the new scale it wants, in %
	Reason  string `json:"reason"` // plain-English explanation, shown to the human
}

// Advisor is the "brain". Anything with these two methods can be plugged in.
type Advisor interface {
	Name() string
	Advise(ctx context.Context, obs Observation) ([]Suggestion, error)
}
