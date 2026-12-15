// Package health runs active health checks: every few seconds it calls each
// backend's health URL and marks the backend up or down.
package health

import (
	"context"
	"io"
	"log"
	"net/http"
	"sync"
	"time"

	"universal-lb/internal/balancer"
	"universal-lb/internal/config"
)

// Checker periodically probes every backend.
type Checker struct {
	backends []*balancer.Backend
	cfg      config.HealthCheck
	client   *http.Client

	// streaks remembers how many checks in a row passed or failed, per backend.
	// The map itself is built once and never changed, and each goroutine only
	// touches its own backend's streak, so no lock is needed.
	streaks map[*balancer.Backend]*streak
}

type streak struct {
	successes int
	failures  int
}

// NewChecker creates a checker for the given backends.
func NewChecker(backends []*balancer.Backend, cfg config.HealthCheck) *Checker {
	streaks := make(map[*balancer.Backend]*streak, len(backends))
	for _, b := range backends {
		streaks[b] = &streak{}
	}
	return &Checker{
		backends: backends,
		cfg:      cfg,
		client:   &http.Client{Timeout: cfg.Timeout},
		streaks:  streaks,
	}
}

// Run checks all backends right away, then again every interval,
// until ctx is cancelled (when the program shuts down).
func (c *Checker) Run(ctx context.Context) {
	c.CheckAll(ctx)

	ticker := time.NewTicker(c.cfg.Interval)
	defer ticker.Stop()

	for {
		// select waits for whichever happens first.
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			c.CheckAll(ctx)
		}
	}
}

// CheckAll probes every backend at the same time and waits for all of them.
// Checking in parallel means one slow backend can't delay the others' checks.
func (c *Checker) CheckAll(ctx context.Context) {
	var wg sync.WaitGroup
	for _, b := range c.backends {
		wg.Go(func() { c.checkOne(ctx, b) })
	}
	wg.Wait()
}

// checkOne probes one backend and applies the thresholds.
func (c *Checker) checkOne(ctx context.Context, b *balancer.Backend) {
	ok := c.probe(ctx, b)
	s := c.streaks[b]

	if ok {
		s.failures = 0
		s.successes++
		if !b.Healthy() && s.successes >= c.cfg.HealthyThreshold {
			b.SetHealthy(true)
			log.Printf("health: %s is UP (passed %d checks in a row)", b.Name, s.successes)
		}
		return
	}

	s.successes = 0
	s.failures++
	if b.Healthy() && s.failures >= c.cfg.UnhealthyThreshold {
		b.SetHealthy(false)
		log.Printf("health: %s is DOWN (failed %d checks in a row)", b.Name, s.failures)
	}
}

// probe sends one GET to the backend's health path.
// Any 2xx answer within the timeout counts as healthy.
func (c *Checker) probe(ctx context.Context, b *balancer.Backend) bool {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, b.URL.JoinPath(c.cfg.Path).String(), nil)
	if err != nil {
		return false
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return false // connection refused, timeout, etc.
	}
	// Read and close the body so the connection can be reused for the next check.
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()

	return resp.StatusCode >= 200 && resp.StatusCode < 300
}
