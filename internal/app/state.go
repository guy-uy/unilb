package app

import (
	"fmt"
	"log"
	"path/filepath"
	"strings"

	"github.com/guy-uy/unilb/internal/control"
	"github.com/guy-uy/unilb/internal/state"
)

// restoreState brings back what you changed on the dashboard before the
// last restart (see the state package for who wins against the file).
func (a *App) restoreState(logIt bool) {
	if a.cfg.Ephemeral {
		return // the demo leaves nothing behind
	}
	a.statePath = filepath.Join(a.cfg.DataDir, state.FileName)
	st, err := state.Load(a.statePath)
	if err != nil {
		log.Printf("WARNING: saved settings: %v", err)
	}
	a.saved = st

	var restored []string
	for _, b := range a.Backends {
		e := st.Backends[b.Name]
		if w, ok := e.Weight.Pick(a.fileWeight[b.Name]); ok {
			a.change(b, func() { b.SetWeight(w) })
			restored = append(restored, fmt.Sprintf("%s weight %d", b.Name, w))
		}
		if locked, ok := e.Locked.Pick(false); ok && locked {
			a.change(b, func() { b.SetLocked(true) })
			restored = append(restored, b.Name+" locked")
		}
	}
	if m, ok := st.Mode.Pick(a.cfg.Control.Mode); ok {
		if mode, err := control.ParseMode(m); err == nil {
			a.Control.SetMode(mode)
			restored = append(restored, "AI mode "+m)
		}
	}
	if p, ok := st.Policy.Pick(a.cfg.Control.Policy); ok {
		a.Control.SetPolicy(p)
		restored = append(restored, "AI policy")
	}
	if len(restored) > 0 && logIt {
		log.Printf("restored your changes from %s: %s (a change to the same setting in the config file wins)",
			a.statePath, strings.Join(restored, ", "))
	}
}

// saveState records the current settings, after a change from the admin
// API. Only what differs from the config file is written.
func (a *App) saveState() {
	if a.statePath == "" {
		return
	}
	a.stateMu.Lock()
	defer a.stateMu.Unlock()

	st := state.State{Backends: map[string]state.Backend{}}
	known := map[string]bool{}
	for _, b := range a.Backends {
		known[b.Name] = true
		e := state.Backend{Weight: state.Keep(b.Weight(), a.fileWeight[b.Name]), Locked: state.Keep(b.Locked(), false)}
		if e.Weight != nil || e.Locked != nil {
			st.Backends[b.Name] = e
		}
	}
	// A backend taken out of the config for now keeps its saved settings
	// for when it comes back.
	for name, e := range a.saved.Backends {
		if !known[name] {
			st.Backends[name] = e
		}
	}
	cs := a.Control.Status()
	st.Mode = state.Keep(string(cs.Mode), a.cfg.Control.Mode)
	st.Policy = state.Keep(cs.Policy, a.cfg.Control.Policy)
	if err := state.Save(a.statePath, st); err != nil {
		log.Printf("WARNING: couldn't save your change, it will be lost on restart: %v", err)
		return
	}
	a.saved = st
}
