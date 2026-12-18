package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func write(t *testing.T, yaml string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(p, []byte(yaml), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

const minimal = `
backends:
  - name: a
    url: http://localhost:9001
    platform: home
    notes: "friend's laptop"
`

func TestDefaults(t *testing.T) {
	cfg, err := Load(write(t, minimal))
	if err != nil {
		t.Fatal(err)
	}
	c := cfg.Control
	if c.Mode != "suggest" || c.Advisor != "rules" || c.Interval != 10*time.Second {
		t.Errorf("control defaults = %+v", c)
	}
	if c.Rules.MaxErrorRate != 0.2 || c.Rules.ProbeAfter != time.Minute || c.Rules.MinSamples != 10 {
		t.Errorf("rules defaults = %+v", c.Rules)
	}
	if cfg.Admin.Listen != "127.0.0.1:9090" {
		t.Errorf("admin should default to localhost only, got %q", cfg.Admin.Listen)
	}
	b := cfg.Backends[0]
	if b.WeightOrDefault() != 1 || b.Platform != "home" || b.Notes != "friend's laptop" {
		t.Errorf("backend = %+v", b)
	}
}

func TestShippedConfigIsValid(t *testing.T) {
	if _, err := Load("../../config.yaml"); err != nil {
		t.Fatalf("config.yaml in the repo is invalid: %v", err)
	}
}

func TestValidation(t *testing.T) {
	cases := map[string]string{
		"no backends":         `listen: ":8080"`,
		"bad algorithm":       minimal + "algorithm: random\n",
		"bad mode":            minimal + "control:\n  mode: yolo\n",
		"bad error rate":      minimal + "control:\n  rules:\n    max_error_rate: 1.5\n",
		"ratios backwards":    minimal + "control:\n  rules:\n    slow_ratio: 1.2\n    recover_ratio: 2\n",
		"timeout >= interval": minimal + "control:\n  advisor: ollama\n  interval: 5s\n  ollama:\n    timeout: 10s\n",
	}
	for name, yaml := range cases {
		if _, err := Load(write(t, yaml)); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
	if _, err := Load(write(t, "backends: [")); err == nil || !strings.Contains(err.Error(), "yaml") {
		t.Errorf("broken YAML: err = %v", err)
	}
}
