package health

import (
	"net/url"
	"testing"
	"time"

	"github.com/guy-uy/unilb/internal/balancer"
	"github.com/guy-uy/unilb/internal/config"
)

func TestPassiveFailuresMarkDown(t *testing.T) {
	u, _ := url.Parse("http://unused.test")
	be := balancer.NewBackend("b", u, 1)
	c := NewChecker([]*balancer.Backend{be}, config.HealthCheck{
		Timeout: time.Second, UnhealthyThreshold: 3, HealthyThreshold: 2,
	})

	c.ReportFailure(be)
	c.ReportFailure(be)
	if !be.Healthy() {
		t.Fatal("down after 2 passive failures; threshold is 3")
	}
	c.ReportFailure(be)
	if be.Healthy() {
		t.Fatal("still up after 3 passive failures")
	}
}

// Many request goroutines reporting at once must not corrupt the counters.
func TestPassiveConcurrent(t *testing.T) {
	u, _ := url.Parse("http://unused.test")
	be := balancer.NewBackend("b", u, 1)
	c := NewChecker([]*balancer.Backend{be}, config.HealthCheck{
		Timeout: time.Second, UnhealthyThreshold: 1000, HealthyThreshold: 2,
	})

	done := make(chan struct{})
	for range 10 {
		go func() {
			for range 100 {
				c.ReportFailure(be)
			}
			done <- struct{}{}
		}()
	}
	for range 10 {
		<-done
	}
	if got := c.streaks[be].failures; got != 1000 {
		t.Errorf("failures = %d, want 1000", got)
	}
	if be.Healthy() {
		t.Error("still up after 1000 failures")
	}
}
