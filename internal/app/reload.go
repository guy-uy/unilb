package app

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"sync"
	"time"

	"github.com/guy-uy/unilb/internal/config"
)

// Runner keeps one App serving and swaps in a new one when the config
// changes, without closing the ports:
//
//  1. read and check the new config (a mistake keeps the old one running);
//  2. build a new App from it, taking over the backends that didn't change;
//  3. start it on the same ports: new connections go to it;
//  4. retire the old App in the background: it finishes the requests it
//     has (up to 30 s), then stops. Open WebSockets keep going.
type Runner struct {
	ctx  context.Context
	load func() (*config.Config, error)

	mu      sync.Mutex
	cur     *App
	closed  bool
	retired sync.WaitGroup
}

// NewRunner manages first. load reads the config again, with the same
// command-line overrides as at startup.
func NewRunner(ctx context.Context, first *App, load func() (*config.Config, error)) *Runner {
	r := &Runner{ctx: ctx, load: load, cur: first}
	reload := r.Reload
	first.reloader.Store(&reload)
	return r
}

// App is the App serving right now.
func (r *Runner) App() *App {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.cur
}

// Errors reports a server that stopped on its own (all Apps share it).
func (r *Runner) Errors() <-chan error { return r.App().Errors() }

// Reload reads the config again and applies it.
func (r *Runner) Reload() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return errors.New("shutting down")
	}
	cfg, err := r.load()
	if err != nil {
		return fmt.Errorf("config not reloaded, the running one stays: %w", err)
	}
	old := r.cur
	next, err := build(cfg, old.version, old)
	if err == nil {
		err = next.start(r.ctx, old)
	}
	if err != nil {
		return fmt.Errorf("config not reloaded, the running one stays: %w", err)
	}
	r.cur = next
	// From now on every new connection goes to next. (old.Shutdown, below,
	// runs in the background: until then old could still take some.)
	for _, v := range old.views {
		v.retire()
	}
	next.commit() // weights and locks of the backends it took over
	next.Control.Inherit(old.Control)
	// The old health checks and AI loop stop now: the new App runs its own,
	// and two AI loops must not adjust the same backends. Its servers drain.
	old.cancel()
	r.retired.Add(1)
	go func() {
		defer r.retired.Done()
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_ = old.Shutdown(ctx) // its ports belong to next now: they stay open
	}()
	kept := 0
	for _, b := range next.Backends {
		if old.sameBackend(b) == b {
			kept++
		}
	}
	log.Printf("config reloaded: %s (%d unchanged, with their health and stats), %s",
		count(len(next.Backends), "backend"), kept, count(len(cfg.Routes), "route"))
	return nil
}

// count writes "1 backend", "2 backends".
func count(n int, noun string) string {
	if n == 1 {
		return "1 " + noun
	}
	return fmt.Sprintf("%d %ss", n, noun)
}

// Shutdown stops the current App and waits for retired ones.
func (r *Runner) Shutdown(ctx context.Context) error {
	r.mu.Lock()
	r.closed = true
	cur := r.cur
	r.mu.Unlock()
	err := cur.Shutdown(ctx)
	done := make(chan struct{})
	go func() { r.retired.Wait(); close(done) }()
	select {
	case <-done:
	case <-ctx.Done():
	}
	return err
}

// Watch reloads when the file at path changes, checking every interval.
// A change is applied once the file stops changing between two checks:
// editors often save in several steps, and half a file must not be read.
func (r *Runner) Watch(ctx context.Context, path string, every time.Duration) {
	stamp := func() string {
		st, err := os.Stat(path)
		if err != nil {
			return "missing"
		}
		return fmt.Sprintf("%d/%d", st.Size(), st.ModTime().UnixNano())
	}
	applied, seen := stamp(), ""
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		now := stamp()
		switch {
		case now == applied:
			seen = ""
		case now != seen:
			seen = now // changed: wait one more check for it to settle
		default:
			applied, seen = now, ""
			log.Printf("config: %s changed, reloading", path)
			if err := r.Reload(); err != nil {
				log.Printf("config: %v", err)
			}
		}
	}
}
