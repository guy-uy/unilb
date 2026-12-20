// Package health decides whether each backend is up or down, using two signals:
//
//   - Active checks: every few seconds we call each backend's health URL.
//   - Passive checks: the proxy reports real requests that failed (ReportFailure).
//
// Both feed the same failure streak, so a crashed backend is removed after
// a few failed real requests, without waiting for the next health check.
package health

import (
	"context"
	"io"
	"log"
	"net/http"
	"sync"
	"time"

	"github.com/guy-uy/unilb/internal/balancer"
	"github.com/guy-uy/unilb/internal/config"
)

// Checker periodically probes every backend.
type Checker struct {
	backends []*balancer.Backend
	cfg      config.HealthCheck
	client   *http.Client

	// streaks remembers how many checks in a row passed or failed, per backend.
	// The map itself is built once and never changed, so reading it from many
	// goroutines is safe. The streak values inside it are not: see streak.mu.
	streaks map[*balancer.Backend]*streak
}

// streak is updated by the health checker AND by any request goroutine that
// reports a failure, so it needs a lock. We use a Mutex instead of atomics
// because we update two fields together and then decide on a state change;
// that whole sequence must happen as one step.
type streak struct {
	mu        sync.Mutex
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
		client: &http.Client{
			Timeout:   cfg.Timeout,
			Transport: directTransport(),
			// Don't follow redirects: "/" redirecting to a login page means
			// the app is up, and the login page may live on another host.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		streaks: streaks,
	}
}

// directTransport is Go's default transport without the HTTP_PROXY setting:
// health checks must reach the backends themselves, never a proxy in between.
func directTransport() *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.Proxy = nil
	return t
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

// checkOne probes one backend and records the result.
func (c *Checker) checkOne(ctx context.Context, b *balancer.Backend) {
	if c.probe(ctx, b) {
		c.recordSuccess(b)
	} else {
		c.recordFailure(b, "health check")
	}
}

// ReportFailure is the passive check: the proxy calls it when a real request
// to b failed (connection refused, timeout...). It counts toward the same
// failure streak as active checks.
//
// Only successful ACTIVE checks reset the streak, so passive failures add up
// between two health checks. Under heavy traffic, that means a dead backend
// is removed within milliseconds instead of seconds.
func (c *Checker) ReportFailure(b *balancer.Backend) {
	c.recordFailure(b, "live traffic")
}

func (c *Checker) recordSuccess(b *balancer.Backend) {
	s := c.streaks[b]
	s.mu.Lock()
	defer s.mu.Unlock() // defer runs when the function returns, so we never forget to unlock

	s.failures = 0
	s.successes++
	if !b.Healthy() && s.successes >= c.cfg.HealthyThreshold {
		b.SetHealthy(true)
		log.Printf("health: %s is UP (passed %d checks in a row)", b.Name, s.successes)
	}
}

func (c *Checker) recordFailure(b *balancer.Backend, source string) {
	s := c.streaks[b]
	s.mu.Lock()
	defer s.mu.Unlock()

	s.successes = 0
	s.failures++
	if b.Healthy() && s.failures >= c.cfg.UnhealthyThreshold {
		b.SetHealthy(false)
		log.Printf("health: %s is DOWN (%d failures in a row, last from %s)", b.Name, s.failures, source)
	}
}

// probe sends one GET to the backend's health path.
// A 2xx or 3xx answer within the timeout counts as healthy (the same rule
// as HAProxy and Traefik): a redirect still proves the app is running.
func (c *Checker) probe(ctx context.Context, b *balancer.Backend) bool {
	path := c.cfg.Path
	if b.HealthPath != "" {
		path = b.HealthPath // this backend's route has its own health page
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, b.URL.JoinPath(path).String(), nil)
	if err != nil {
		return false
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return false // connection refused, timeout, etc.
	}
	// Read and close the body so the connection can be reused for the next check.
	_, _ = io.Copy(io.Discard, resp.Body) // errors don't matter: we only want the connection back
	resp.Body.Close()

	return resp.StatusCode >= 200 && resp.StatusCode < 400
}
