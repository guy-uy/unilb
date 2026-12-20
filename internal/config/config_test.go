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
		"duplicate names":     minimal + "  - name: a\n    url: http://localhost:9002\n",
		"bad listen":          minimal + "listen: \"8080\"\n",
		"same ports":          minimal + "listen: \"127.0.0.1:9090\"\n",
		"open admin no token": minimal + "admin:\n  listen: \":9090\"\n",
		"short token":         minimal + "admin:\n  token: \"short\"\n",
		"bad log format":      minimal + "log:\n  format: xml\n",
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

func TestAdminExposure(t *testing.T) {
	open := minimal + "admin:\n  listen: \"0.0.0.0:9090\"\n"
	t.Setenv(TokenEnv, "a-long-enough-random-token")
	cfg, err := Load(write(t, open))
	if err != nil {
		t.Fatalf("open admin with a token from the environment should be allowed: %v", err)
	}
	if cfg.Admin.Token != "a-long-enough-random-token" {
		t.Errorf("token = %q, want the one from %s", cfg.Admin.Token, TokenEnv)
	}
	t.Setenv(TokenEnv, "")
	if _, err := Load(write(t, open+"  insecure: true\n")); err != nil {
		t.Errorf("explicit insecure opt-out should be allowed: %v", err)
	}
}

func TestIsLoopback(t *testing.T) {
	for addr, want := range map[string]bool{
		"127.0.0.1:9090": true, "localhost:9090": true, "[::1]:9090": true,
		":9090": false, "0.0.0.0:9090": false, "192.168.1.5:9090": false,
	} {
		if got := IsLoopback(addr); got != want {
			t.Errorf("IsLoopback(%q) = %v, want %v", addr, got, want)
		}
	}
}

func TestBackendsFromEnvironment(t *testing.T) {
	t.Setenv(BackendsEnv, " web-1=http://10.0.0.5:80 , http://10.0.0.6:80,,")
	cfg, err := Load(filepath.Join(t.TempDir(), "missing.yaml")) // no file at all
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Backends) != 2 || cfg.Backends[0].Name != "web-1" || cfg.Backends[1].Name != "10.0.0.6:80" {
		t.Errorf("backends = %+v", cfg.Backends)
	}
	// The variable replaces the file's list.
	cfg, err = Load(write(t, minimal))
	if err != nil || len(cfg.Backends) != 2 {
		t.Errorf("env should replace the file's backends: %v %+v", err, cfg)
	}
	t.Setenv(BackendsEnv, "web-1=not a url")
	if _, err := Load(write(t, minimal)); err == nil {
		t.Error("a bad URL from the environment must be rejected like one from the file")
	}
	t.Setenv(BackendsEnv, "")
	if _, err := Load(filepath.Join(t.TempDir(), "missing.yaml")); err == nil {
		t.Error("no file and no UNILB_BACKENDS must be an error")
	}
}

// "unilb localhost:3000 api=10.0.0.6:8080": no file, schemes and names
// filled in, and the health check asks for "/" because plain apps rarely
// have a /health endpoint.
func TestCommandLineOverrides(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing.yaml")
	o := Overrides{Backends: ParseBackends("localhost:3000,api=10.0.0.6:8080"), Listen: ":8000"}
	cfg, err := LoadWith(missing, o)
	if err != nil {
		t.Fatal(err)
	}
	b := cfg.Backends
	if len(b) != 2 || b[0].Name != "localhost:3000" || b[0].URL != "http://localhost:3000" || b[1].Name != "api" || b[1].URL != "http://10.0.0.6:8080" {
		t.Errorf("backends = %+v", b)
	}
	if cfg.Listen != ":8000" || cfg.HealthCheck.Path != "/" {
		t.Errorf("listen = %q, health path = %q", cfg.Listen, cfg.HealthCheck.Path)
	}

	// The command line beats the file; a health path set in the file is kept.
	path := write(t, minimal+"health_check:\n  path: /healthz\n")
	cfg, err = LoadWith(path, o)
	if err != nil || len(cfg.Backends) != 2 || cfg.HealthCheck.Path != "/healthz" {
		t.Errorf("file + overrides: %v %+v", err, cfg)
	}
	cfg, err = LoadWith(path, Overrides{Backends: o.Backends, HealthPath: "/ping"})
	if err != nil || cfg.HealthCheck.Path != "/ping" {
		t.Errorf("-health should win: %v %+v", err, cfg)
	}

	if cfg, err := LoadWith(missing, Overrides{Backends: o.Backends, AccessLog: true}); err != nil || !cfg.Log.Access {
		t.Errorf("-access-log should turn the access log on: %v", err)
	}

	// Without backends from anywhere, a missing file is still an error.
	if _, err := LoadWith(missing, Overrides{Listen: ":8000"}); err == nil {
		t.Error("missing file and no backends must fail")
	}
}

func TestProxyLimits(t *testing.T) {
	cfg, err := Load(write(t, minimal))
	if err != nil {
		t.Fatal(err)
	}
	p := cfg.Proxy
	if p.ResponseTimeout != 2*time.Minute || p.ClientTimeout != time.Minute || p.MaxBodySize != 0 || cfg.Log.Access {
		t.Errorf("defaults: %+v, access log %v", p, cfg.Log.Access)
	}

	cfg, err = Load(write(t, minimal+"proxy:\n  max_body_size: 100MB\n  response_timeout: -1s\nlog:\n  access: true\n"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Proxy.MaxBodySize != 100<<20 || cfg.Proxy.ResponseTimeout >= 0 || !cfg.Log.Access {
		t.Errorf("got %+v, access %v", cfg.Proxy, cfg.Log.Access)
	}
	if _, err := Load(write(t, minimal+"proxy:\n  max_body_size: lots\n")); err == nil {
		t.Error("max_body_size: lots should be refused")
	}
}

func TestParseByteSize(t *testing.T) {
	for in, want := range map[string]ByteSize{
		"0": 0, "4096": 4096, "512KB": 512 << 10, "100MB": 100 << 20, "100 mb": 100 << 20,
		"1.5GB": 3 << 29, "2GB": 2 << 30, "1TB": 1 << 40, "10B": 10,
	} {
		if got, err := ParseByteSize(in); err != nil || got != want {
			t.Errorf("%q = %d, %v; want %d", in, got, err, want)
		}
	}
	for _, bad := range []string{"", "MB", "-1MB", "ten", "1XB", "NaN"} {
		if _, err := ParseByteSize(bad); err == nil {
			t.Errorf("%q should be refused", bad)
		}
	}
}

// unilb -init: the file it writes must load as-is, keep the backends given,
// and never overwrite an existing file.
func TestStarter(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := WriteStarter(path, ParseBackends(`localhost:3000,api=10.0.0.6:8080,"odd: name"=10.0.0.7`)); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("starter config doesn't load: %v", err)
	}
	b := cfg.Backends
	if len(b) != 3 || b[0].Name != "localhost:3000" || b[1].Name != "api" || b[1].URL != "http://10.0.0.6:8080" || b[2].Name != `"odd: name"` {
		t.Errorf("backends = %+v", b)
	}
	if cfg.HealthCheck.Path != "/" || cfg.Control.Advisor != "rules" {
		t.Errorf("health path %q, advisor %q", cfg.HealthCheck.Path, cfg.Control.Advisor)
	}
	if err := WriteStarter(path, nil); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Errorf("overwrote an existing file: %v", err)
	}

	// No backends given: an example to edit, still a valid file.
	path = filepath.Join(t.TempDir(), "config.yaml")
	if err := WriteStarter(path, nil); err != nil {
		t.Fatal(err)
	}
	if cfg, err := Load(path); err != nil || cfg.Backends[0].URL != "http://localhost:3000" {
		t.Errorf("example starter: %v", err)
	}
}
