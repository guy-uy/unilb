package control

import (
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"time"
)

// This file is the evaluation harness: labeled situations ("scenarios") with
// the decisions a careful human operator would accept. The unit tests use it
// to check the rules, and cmd/advisor-eval uses it to benchmark AI models.
// Measuring before tuning is how you know a change is actually an improvement.

// Scenario is one labeled situation.
type Scenario struct {
	Name      string            `json:"name"`
	Kind      string            `json:"kind"` // "numeric" (decidable from the numbers) or "policy" (needs the policy text)
	Policy    string            `json:"policy,omitempty"`
	LocalTime string            `json:"local_time,omitempty"`
	Backends  []ScenarioBackend `json:"backends"`

	// Expect lists the acceptable actions per backend (default: hold only).
	Expect map[string][]Action `json:"expect"`
	// Avoid lists actions that would be harmful, not just suboptimal.
	Avoid map[string][]Action `json:"avoid,omitempty"`
}

// ScenarioBackend is a compact way to write a backend in a scenario.
type ScenarioBackend struct {
	Name      string  `json:"name"`
	Platform  string  `json:"platform,omitempty"`
	Notes     string  `json:"notes,omitempty"`
	Down      bool    `json:"down,omitempty"`
	Locked    bool    `json:"locked,omitempty"`
	Scale     int     `json:"scale,omitempty"` // default 100
	Requests  int64   `json:"requests"`
	LatencyMs float64 `json:"latency_ms"`
	VsOthers  float64 `json:"vs_others"`
	Trend     string  `json:"trend,omitempty"` // default "stable"
	ErrorRate float64 `json:"error_rate,omitempty"`
	Since     *int    `json:"since,omitempty"` // seconds since last change; default -1 (never)
}

// LoadScenarios reads a scenarios JSON file.
func LoadScenarios(path string) ([]Scenario, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var out []Scenario
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return out, nil
}

// Observation builds the observation an advisor would receive in this scenario.
func (s Scenario) Observation(th Thresholds, now time.Time) Observation {
	obs := Observation{Time: now, LocalTime: s.LocalTime, WindowSeconds: 10, Policy: s.Policy}
	if obs.LocalTime == "" {
		obs.LocalTime = "Tue 14:00"
	}
	for _, b := range s.Backends {
		v := BackendView{
			Name: b.Name, Platform: b.Platform, Notes: b.Notes,
			Healthy: !b.Down, Locked: b.Locked, Weight: 1, Scale: b.Scale,
			Requests: b.Requests, Failures: int64(float64(b.Requests) * b.ErrorRate),
			AvgLatencyMs: b.LatencyMs, PrevAvgLatencyMs: b.LatencyMs,
			LatencyVsOthers: b.VsOthers, LatencyTrend: b.Trend, ErrorRate: b.ErrorRate,
			EnoughData: b.Requests >= th.MinSamples, SecondsSinceChange: -1,
		}
		if v.Scale == 0 {
			v.Scale = 100
		}
		if v.LatencyTrend == "" {
			v.LatencyTrend = "stable"
		}
		if b.Since != nil {
			v.SecondsSinceChange = *b.Since
		}
		obs.Backends = append(obs.Backends, v)
	}
	return obs
}

// Outcome is the score of one backend's decision in one scenario.
type Outcome struct {
	Scenario string   `json:"scenario"`
	Kind     string   `json:"kind"`
	Backend  string   `json:"backend"`
	Got      Action   `json:"got"`
	Want     []Action `json:"want"`
	Correct  bool     `json:"correct"`
	Harmful  bool     `json:"harmful"`
	Vetoed   bool     `json:"vetoed,omitempty"`
	Reason   string   `json:"reason,omitempty"` // the advisor's explanation (holds have none)
}

// Score compares an advisor's suggestions with the labels. A backend with no
// suggestion counts as "hold". With verify=true, suggestions are first passed
// through Verify exactly like in production, and vetoed ones become "hold".
func (s Scenario) Score(obs Observation, suggestions []Suggestion, th Thresholds, verify bool) []Outcome {
	var out []Outcome
	for _, b := range obs.Backends {
		got, vetoed, reason := ActionHold, false, ""
		for _, sg := range suggestions {
			if sg.Backend != b.Name {
				continue
			}
			got, reason = ActionOf(sg, b.Scale), sg.Reason
			if verify && Verify(b, sg, th, obs.Policy != "") != nil {
				got, vetoed = ActionHold, true
			}
			break
		}
		want := s.Expect[b.Name]
		if len(want) == 0 {
			want = []Action{ActionHold}
		}
		out = append(out, Outcome{
			Scenario: s.Name, Kind: s.Kind, Backend: b.Name, Got: got, Want: want,
			Correct: slices.Contains(want, got),
			Harmful: slices.Contains(s.Avoid[b.Name], got),
			Vetoed:  vetoed,
			Reason:  reason,
		})
	}
	return out
}
