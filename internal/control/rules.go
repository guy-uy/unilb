package control

import (
	"context"
	"fmt"
	"time"
)

// Rules is a predictable, free advisor made of a few if-statements. It's the
// fallback when the AI is unavailable, and the baseline the AI must beat in
// the evaluation (cmd/advisor-eval).
//
// For each healthy, unlocked backend:
//
//	FAILING:    error_rate >= MaxErrorRate                     -> decrease
//	NO DATA:    too few requests; turned down long enough ago  -> increase (re-test it, "probing")
//	SLOW:       latency_vs_others > SlowRatio, not improving   -> decrease
//	RECOVERED:  latency_vs_others <= RecoverRatio, scale < 100 -> increase
//	otherwise:                                                 -> hold
//
// "Not improving" matters: a backend that was just fixed still has a high
// average for a while (the average moves slowly). If its latency is falling,
// we wait instead of punishing it again.
type Rules struct {
	Thresholds
}

// Name identifies the advisor in the admin API.
func (r Rules) Name() string { return "rules" }

// Advise applies the rules to one observation.
func (r Rules) Advise(_ context.Context, obs Observation) ([]Suggestion, error) {
	var out []Suggestion
	add := func(b BackendView, a Action, reason string, args ...any) {
		out = append(out, Suggestion{Backend: b.Name, Scale: ScaleFor(a, b.Scale), Source: r.Name(), Reason: fmt.Sprintf(reason, args...)})
	}

	for _, b := range obs.Backends {
		if !b.Healthy || b.Locked {
			continue
		}
		switch {
		case b.EnoughData && b.ErrorRate >= r.MaxErrorRate:
			add(b, ActionDecrease, "%.0f%% of its requests failed", b.ErrorRate*100)

		case !b.EnoughData:
			longAgo := b.SecondsSinceChange < 0 || time.Duration(b.SecondsSinceChange)*time.Second >= r.ProbeAfter
			if b.Scale < 100 && longAgo {
				add(b, ActionIncrease, "only %d requests recently: raising it to re-test", b.Requests)
			}

		case b.LatencyVsOthers > r.SlowRatio && b.LatencyTrend != "falling":
			add(b, ActionDecrease, "%.0fms is %s slower than the others", b.AvgLatencyMs, times(b.LatencyVsOthers))

		case b.LatencyVsOthers > 0 && b.LatencyVsOthers <= r.RecoverRatio && b.Scale < 100:
			add(b, ActionIncrease, "%.0fms is back to normal (%.1fx the others)", b.AvgLatencyMs, b.LatencyVsOthers)
		}
	}
	return out, nil
}

// times says how many times slower, the way a person would: "3.4x",
// "42x", and "over 100x" when the others answer in a millisecond or less
// and the exact ratio ("1004.0x") would only be noise.
func times(ratio float64) string {
	switch {
	case ratio > 100:
		return "over 100x"
	case ratio >= 10:
		return fmt.Sprintf("%.0fx", ratio)
	default:
		return fmt.Sprintf("%.1fx", ratio)
	}
}
