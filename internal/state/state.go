// Package state remembers what you change while UniLB runs (weights,
// locks, the AI's mode and policy), so a restart doesn't undo it.
//
// Who wins, the dashboard or the config file? Each saved value also notes
// what the config file said when you made the change. On the next start:
//
//   - the file still says the same: you haven't touched it, so your change
//     from the dashboard comes back;
//   - the file says something else: you edited it on purpose since, so
//     the file wins.
//
// The AI's own adjustments (the scale) are not saved: they come from
// measurements, which start over after a restart.
package state

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// FileName is the state file inside the data folder.
const FileName = "state.json"

// Saved is a value changed at runtime, with the config file's value at the
// time of the change.
type Saved[T comparable] struct {
	Value T `json:"value"`
	File  T `json:"file"`
}

// Keep returns v as a Saved, or nil when it equals what the file says:
// then there is nothing to remember.
func Keep[T comparable](v, file T) *Saved[T] {
	if v == file {
		return nil
	}
	return &Saved[T]{Value: v, File: file}
}

// Pick returns the value to use, given what the config file says now.
func (s *Saved[T]) Pick(file T) (v T, restored bool) {
	if s != nil && s.File == file {
		return s.Value, true
	}
	return file, false
}

// Backend is what is remembered about one backend, by name.
type Backend struct {
	Weight *Saved[int]  `json:"weight,omitempty"`
	Locked *Saved[bool] `json:"locked,omitempty"`
}

// State is the whole file.
type State struct {
	Backends map[string]Backend `json:"backends,omitempty"`
	Mode     *Saved[string]     `json:"mode,omitempty"`
	Policy   *Saved[string]     `json:"policy,omitempty"`
}

// Load reads the state file. A missing file is an empty state.
func Load(path string) (State, error) {
	var s State
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return s, err
	}
	if err := json.Unmarshal(data, &s); err != nil {
		return State{}, fmt.Errorf("%s is damaged (%w): starting from the config file", path, err)
	}
	return s, nil
}

// Save writes the state file. It writes a new file and then renames it
// over the old one, so a crash or power cut mid-write never leaves half a
// file: there is always either the old state or the new one.
func Save(path string, s State) error {
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".state-*.json")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name()) // a no-op once renamed
	if _, err := tmp.Write(append(data, '\n')); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil { // on disk before the rename, not just in a cache
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
