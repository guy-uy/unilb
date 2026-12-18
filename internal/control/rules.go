package control

import (
	"context"
	"fmt"
	"slices"
)

// Rules is a simple, predictable advisor: a few if-statements about latency.
// It exists so we can test the whole control plane before adding AI, and it
// stays useful afterwards as a free, offline fallback.
//
// The rules, for each healthy, unlocked backend:
//
//	SLOW:      latency > SlowRatio x the other backends' median  -> halve its scale
//	RECOVERED: latency <= RecoverRatio x the median, scale < 100  -> double its scale
//	NO DATA:   too few requests to judge, scale < 100            -> double its scale
//
// Why "NO DATA -> raise it"? Once a backend is turned down it gets little
// traffic, so we'd never learn whether it got better. Giving it more traffic
// to re-test it is called "probing".
type Rules struct {
	MinSamples   int64   // requests needed in a window before we judge a backend
	SlowRatio    float64 // e.g. 3.0 = "3x slower than the others"
	RecoverRatio float64 // e.g. 1.5 = "within 1.5x of the others is normal"
}

// Name identifies the advisor in the admin API.
func (r Rules) Name() string { return "rules" }

// Advise applies the rules to one observation.
func (r Rules) Advise(_ context.Context, obs Observation) ([]Suggestion, error) {
	var out []Suggestion
	for _, b := range obs.Backends {
		if !b.Healthy || b.Locked {
			continue
		}

		if b.Requests < r.MinSamples {
			if b.Scale < 100 {
				out = append(out, Suggestion{b.Name, b.Scale * 2,
					fmt.Sprintf("only %d requests recently, too few to judge: raising it to re-test", b.Requests)})
			}
			continue
		}

		// Compare with the median latency of the OTHER backends that have data.
		// (The median is the middle value, so one extreme backend can't skew it.)
		median, ok := r.othersMedian(obs, b.Name)
		if !ok || b.AvgLatencyMs <= 0 {
			continue // nothing to compare with
		}
		ratio := b.AvgLatencyMs / median

		switch {
		case ratio > r.SlowRatio:
			out = append(out, Suggestion{b.Name, b.Scale / 2,
				fmt.Sprintf("%.0fms is %.1fx slower than the others (%.0fms)", b.AvgLatencyMs, ratio, median)})
		case ratio <= r.RecoverRatio && b.Scale < 100:
			out = append(out, Suggestion{b.Name, b.Scale * 2,
				fmt.Sprintf("%.0fms is back to normal (others: %.0fms)", b.AvgLatencyMs, median)})
		}
	}
	return out, nil
}

func (r Rules) othersMedian(obs Observation, except string) (float64, bool) {
	var lat []float64
	for _, b := range obs.Backends {
		if b.Name != except && b.Healthy && b.Requests >= r.MinSamples && b.AvgLatencyMs > 0 {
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
