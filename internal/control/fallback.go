package control

import (
	"context"
	"log"
)

// WithFallback combines two advisors: ask Primary first, and if it fails
// (Ollama not running, model too slow, nonsense answer...), ask Fallback.
//
// It is itself an Advisor, so the controller doesn't know or care that
// there are two brains inside. Building bigger pieces out of small ones
// that share an interface is called "composition".
type WithFallback struct {
	Primary  Advisor
	Fallback Advisor
}

// Name shows both, e.g. "ollama:llama3.2 (low effort), fallback: rules".
func (w WithFallback) Name() string {
	return w.Primary.Name() + ", fallback: " + w.Fallback.Name()
}

// Advise tries the primary advisor, then the fallback.
func (w WithFallback) Advise(ctx context.Context, obs Observation) ([]Suggestion, error) {
	out, err := w.Primary.Advise(ctx, obs)
	if err == nil {
		return out, nil
	}
	log.Printf("control: %s failed (%v), using %s", w.Primary.Name(), err, w.Fallback.Name())

	// Each suggestion's Source already says which advisor made it,
	// so the history will show "rules" for these.
	return w.Fallback.Advise(ctx, obs)
}
