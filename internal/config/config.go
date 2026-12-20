// Package config reads the load balancer's settings from a YAML file.
package config

import (
	"errors"
	"fmt"
	"math"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Config is the whole config file, turned into a Go struct.
// The `yaml:"..."` tags tell the YAML library which key maps to which field.
type Config struct {
	Listen      string      `yaml:"listen"`
	Algorithm   string      `yaml:"algorithm"`
	Backends    []Backend   `yaml:"backends"`
	HealthCheck HealthCheck `yaml:"health_check"`
	Proxy       Proxy       `yaml:"proxy"`
	Admin       Admin       `yaml:"admin"`
	Control     Control     `yaml:"control"`
	Log         Log         `yaml:"log"`
}

// Log controls how log lines look.
type Log struct {
	// Format: "text" (readable, for a terminal) or "json" (one JSON object per
	// line, for log collectors like Docker, Loki or CloudWatch).
	Format string `yaml:"format"`

	// Access logs one line per request (client, method, host, path, status,
	// size, time, backend). Off by default: busy sites write a lot of lines.
	Access bool `yaml:"access"`
}

// Control configures the control plane (the part that tunes traffic on its own).
type Control struct {
	Mode     string        `yaml:"mode"`      // off | suggest | auto
	Interval time.Duration `yaml:"interval"`  // how often it looks and decides
	MinScale int           `yaml:"min_scale"` // lowest % it may turn a backend down to
	Cooldown time.Duration `yaml:"cooldown"`  // wait this long before changing the same backend again
	Advisor  string        `yaml:"advisor"`   // rules | ollama
	Rules    Rules         `yaml:"rules"`
	Ollama   Ollama        `yaml:"ollama"`

	// Policy is optional plain-English guidance for the AI advisor.
	Policy string `yaml:"policy"`
	// FeedbackFile records human approvals/rejections (JSON lines); "" = off.
	FeedbackFile string `yaml:"feedback_file"`
}

// Ollama configures the local AI advisor.
type Ollama struct {
	URL      string        `yaml:"url"`
	Model    string        `yaml:"model"`
	Effort   string        `yaml:"effort"`   // low | medium | high
	Timeout  time.Duration `yaml:"timeout"`  // max wait for one answer; must be shorter than control.interval
	Fallback string        `yaml:"fallback"` // rules | none: what to use when the model fails
}

// Rules tunes the rule-based advisor.
type Rules struct {
	MinSamples   int64         `yaml:"min_samples"`    // requests needed before judging a backend
	SlowRatio    float64       `yaml:"slow_ratio"`     // "slow" = this many times slower than the others
	RecoverRatio float64       `yaml:"recover_ratio"`  // "normal" = within this many times the others
	MaxErrorRate float64       `yaml:"max_error_rate"` // "failing" = at least this share of requests failed
	ProbeAfter   time.Duration `yaml:"probe_after"`    // re-test a turned-down backend after this long
}

// Admin is the control panel API: see live stats and change weights
// without restarting. It's on its own port so it can be kept private.
type Admin struct {
	// Listen defaults to 127.0.0.1:9090. 127.0.0.1 ("localhost") means only
	// programs on this same machine can reach it, not the internet.
	Listen string `yaml:"listen"`

	// Token protects the admin API: requests must send
	// "Authorization: Bearer <token>". Don't write it in this file: set the
	// UNILB_ADMIN_TOKEN environment variable instead (secrets don't belong in
	// files that get committed or copied around).
	Token string `yaml:"token"`

	// Insecure allows an admin API reachable from other machines WITHOUT a
	// token. Only for trusted, isolated networks; the default refuses.
	Insecure bool `yaml:"insecure"`

	// AllowedHosts are extra names the dashboard may be opened by when it has
	// no token, e.g. "unilb.example.com". Without a token, a page on another
	// site could otherwise reach it by pointing its own name at this machine
	// ("DNS rebinding"). Always allowed: IP addresses, localhost, the
	// machine's own name, and home-network names (*.local, *.lan, *.home,
	// *.home.arpa, *.internal), which no outsider can register.
	AllowedHosts []string `yaml:"allowed_hosts"`
}

// Environment variables that override the file. Containers and CD pipelines
// pass settings this way (the "twelve-factor app" style), so one image works
// everywhere without editing files inside it.
const (
	// TokenEnv sets the admin token.
	TokenEnv = "UNILB_ADMIN_TOKEN"
	// BackendsEnv replaces the backend list: comma-separated URLs, each
	// optionally named, e.g. "web-1=http://10.0.0.5:80,http://10.0.0.6:80".
	BackendsEnv = "UNILB_BACKENDS"
)

// Backend is one server behind the load balancer.
type Backend struct {
	Name string `yaml:"name"`
	URL  string `yaml:"url"`

	// Weight is a pointer so we can tell "not set" (nil, so we use 1) apart
	// from "set to 0" (drain this backend). With a plain int, both would be 0.
	Weight *int `yaml:"weight"`

	// Platform and Notes help the AI advisor understand the machine,
	// e.g. platform: home, notes: "friend's laptop, often off at night".
	Platform string `yaml:"platform"`
	Notes    string `yaml:"notes"`
}

// WeightOrDefault returns the configured weight, or 1 if none was set.
func (b Backend) WeightOrDefault() int {
	if b.Weight == nil {
		return 1
	}
	return *b.Weight
}

// Proxy controls how requests are forwarded.
type Proxy struct {
	// MaxAttempts is how many backends one request may try in total.
	// 1 means no retries. Only safe requests are ever retried (see the proxy package).
	MaxAttempts int `yaml:"max_attempts"`

	// ConnectTimeout is how long to wait when opening a connection to a backend.
	// Keep it short: a machine that's switched off often doesn't refuse the
	// connection, it just never answers, and we want to move on fast.
	ConnectTimeout time.Duration `yaml:"connect_timeout"`

	// ResponseTimeout is how long a backend may take to START answering
	// (default 2m). A frozen backend can't hold a visitor forever; long
	// downloads and live streams aren't affected once they've started.
	// A negative value (-1s) means no limit.
	ResponseTimeout time.Duration `yaml:"response_timeout"`

	// ClientTimeout is how long a client may stall while uploading, or while
	// refusing to read the answer (default 60s, like nginx). It's measured
	// between two pieces of data, so big files at a normal speed are fine.
	// A negative value (-1s) means no limit.
	ClientTimeout time.Duration `yaml:"client_timeout"`

	// MaxBodySize is the largest upload accepted, e.g. "100MB" or "2GB".
	// Off by default: photo and file apps at home upload big files, and
	// UniLB streams uploads instead of holding them in memory.
	MaxBodySize ByteSize `yaml:"max_body_size"`
}

// HealthCheck controls how often and how strictly backends are checked.
type HealthCheck struct {
	Path               string        `yaml:"path"`
	Interval           time.Duration `yaml:"interval"`
	Timeout            time.Duration `yaml:"timeout"`
	UnhealthyThreshold int           `yaml:"unhealthy_threshold"` // failures in a row before marking DOWN
	HealthyThreshold   int           `yaml:"healthy_threshold"`   // successes in a row before marking UP again
}

// Overrides come from the command line. They win over the environment,
// which wins over the file:
//
//	unilb http://10.0.0.5:3000 http://10.0.0.6:3000   (Backends)
//	unilb -listen :80 ...                              (Listen)
type Overrides struct {
	Backends   []Backend
	Listen     string
	HealthPath string
	AccessLog  bool
}

// Load reads the file at path, fills in defaults, and checks the result.
func Load(path string) (*Config, error) { return LoadWith(path, Overrides{}) }

// LoadWith is Load plus command-line overrides.
func LoadWith(path string, o Overrides) (*Config, error) {
	backendsEnv := os.Getenv(BackendsEnv)
	quick := len(o.Backends) > 0 || backendsEnv != "" // backends given without a file
	data, err := os.ReadFile(path)
	switch {
	case errors.Is(err, os.ErrNotExist) && quick:
		data = nil // no file is fine: backends + defaults is a complete config
	case err != nil:
		return nil, fmt.Errorf("reading config: %w", err)
	}

	var cfg Config
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("parsing config: %w", err)
	}

	// The environment wins over the file.
	if t := os.Getenv(TokenEnv); t != "" {
		cfg.Admin.Token = t
	}
	if backendsEnv != "" {
		cfg.Backends = ParseBackends(backendsEnv)
	}
	if len(o.Backends) > 0 {
		cfg.Backends = o.Backends
	}
	if o.Listen != "" {
		cfg.Listen = o.Listen
	}
	if o.AccessLog {
		cfg.Log.Access = true
	}
	switch {
	case o.HealthPath != "":
		cfg.HealthCheck.Path = o.HealthPath
	case quick && cfg.HealthCheck.Path == "":
		// Backends given on the fly are usually plain apps with no /health
		// endpoint: ask for the home page instead (2xx and 3xx are healthy).
		cfg.HealthCheck.Path = "/"
	}
	cfg.applyDefaults()
	if err := cfg.validate(); err != nil {
		return nil, fmt.Errorf("invalid config: %w", err)
	}
	return &cfg, nil
}

// ParseBackends reads the UNILB_BACKENDS format: "name=url" or just "url",
// separated by commas. "http://" is assumed when the scheme is left out, so
// "localhost:3000" works too.
func ParseBackends(list string) []Backend {
	var out []Backend
	for item := range strings.SplitSeq(list, ",") {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		name, u, named := strings.Cut(item, "=")
		if !named {
			name, u = "", item
		}
		u = strings.TrimSpace(u)
		if u != "" && !strings.Contains(u, "://") {
			u = "http://" + u
		}
		out = append(out, Backend{Name: strings.TrimSpace(name), URL: u})
	}
	return out
}

// applyDefaults fills in anything the user left out, so a minimal config still works.
func (c *Config) applyDefaults() {
	if c.Listen == "" {
		c.Listen = ":8080"
	}
	ctl := &c.Control
	if ctl.Mode == "" {
		ctl.Mode = "suggest" // safe default: a human approves every change
	}
	if ctl.Interval == 0 {
		ctl.Interval = 10 * time.Second
	}
	if ctl.MinScale == 0 {
		ctl.MinScale = 10
	}
	if ctl.Cooldown == 0 {
		ctl.Cooldown = 30 * time.Second
	}
	if ctl.Advisor == "" {
		ctl.Advisor = "rules" // works everywhere, no install needed
	}
	if ctl.Ollama.URL == "" {
		ctl.Ollama.URL = "http://127.0.0.1:11434"
	}
	if ctl.Ollama.Model == "" {
		ctl.Ollama.Model = "gemma4:e4b-it-qat" // best in our benchmark: docs/ai-advisor.md
	}
	if ctl.Ollama.Effort == "" {
		ctl.Ollama.Effort = "low"
	}
	if ctl.Ollama.Timeout == 0 {
		ctl.Ollama.Timeout = ctl.Interval * 2 / 3
	}
	if ctl.Ollama.Fallback == "" {
		ctl.Ollama.Fallback = "rules"
	}
	if ctl.Rules.MinSamples == 0 {
		ctl.Rules.MinSamples = 10
	}
	if ctl.Rules.SlowRatio == 0 {
		ctl.Rules.SlowRatio = 3
	}
	if ctl.Rules.RecoverRatio == 0 {
		ctl.Rules.RecoverRatio = 1.5
	}
	if ctl.Rules.MaxErrorRate == 0 {
		ctl.Rules.MaxErrorRate = 0.2
	}
	if ctl.Rules.ProbeAfter == 0 {
		ctl.Rules.ProbeAfter = 60 * time.Second
	}
	if c.Admin.Listen == "" {
		c.Admin.Listen = "127.0.0.1:9090"
	}
	if c.Algorithm == "" {
		c.Algorithm = "round_robin"
	}
	if c.Log.Format == "" {
		c.Log.Format = "text"
	}
	if c.Proxy.MaxAttempts == 0 {
		c.Proxy.MaxAttempts = 3
	}
	if c.Proxy.ConnectTimeout == 0 {
		c.Proxy.ConnectTimeout = 2 * time.Second
	}
	if c.Proxy.ResponseTimeout == 0 {
		c.Proxy.ResponseTimeout = 2 * time.Minute
	}
	if c.Proxy.ClientTimeout == 0 {
		c.Proxy.ClientTimeout = 60 * time.Second
	}
	hc := &c.HealthCheck
	if hc.Path == "" {
		hc.Path = "/health"
	}
	if hc.Interval == 0 {
		hc.Interval = 5 * time.Second
	}
	if hc.Timeout == 0 {
		hc.Timeout = 2 * time.Second
	}
	if hc.UnhealthyThreshold == 0 {
		hc.UnhealthyThreshold = 3
	}
	if hc.HealthyThreshold == 0 {
		hc.HealthyThreshold = 2
	}
	for i := range c.Backends {
		if c.Backends[i].Name == "" {
			// "10.0.0.5:3000" reads better on the dashboard than the full URL.
			c.Backends[i].Name = c.Backends[i].URL
			if u, err := url.Parse(c.Backends[i].URL); err == nil && u.Host != "" {
				c.Backends[i].Name = u.Host
			}
		}
	}
}

// validate catches mistakes early, at startup, instead of at the first request.
func (c *Config) validate() error {
	if len(c.Backends) == 0 {
		return fmt.Errorf("at least one backend is required: list them under backends: or set %s", BackendsEnv)
	}
	seen := map[string]bool{}
	for _, b := range c.Backends {
		if seen[b.Name] {
			return fmt.Errorf("two backends are named %q: names must be unique", b.Name)
		}
		seen[b.Name] = true
		u, err := url.Parse(b.URL)
		if err != nil || u.Scheme == "" || u.Host == "" {
			return fmt.Errorf("backend %q: url must look like http://host:port", b.Name)
		}
		if b.WeightOrDefault() < 0 {
			return fmt.Errorf("backend %q: weight can't be negative", b.Name)
		}
	}
	switch c.Algorithm {
	case "round_robin", "weighted_round_robin", "least_connections":
	default:
		return fmt.Errorf("algorithm must be round_robin, weighted_round_robin or least_connections, got %q", c.Algorithm)
	}
	if c.Proxy.MaxAttempts < 1 {
		return errors.New("proxy.max_attempts must be at least 1")
	}
	if c.Proxy.ConnectTimeout < 0 {
		return errors.New("proxy.connect_timeout can't be negative")
	}
	ctl := c.Control
	switch ctl.Mode {
	case "off", "suggest", "auto":
	default:
		return fmt.Errorf("control.mode must be off, suggest or auto, got %q", ctl.Mode)
	}
	if ctl.MinScale < 1 || ctl.MinScale > 100 {
		return errors.New("control.min_scale must be between 1 and 100")
	}
	if ctl.Rules.RecoverRatio < 1 || ctl.Rules.SlowRatio <= ctl.Rules.RecoverRatio {
		return errors.New("control.rules: need 1 <= recover_ratio < slow_ratio")
	}
	if ctl.Rules.MaxErrorRate <= 0 || ctl.Rules.MaxErrorRate > 1 {
		return errors.New("control.rules.max_error_rate must be between 0 and 1")
	}
	switch ctl.Advisor {
	case "rules":
	case "ollama":
		switch ctl.Ollama.Effort {
		case "low", "medium", "high":
		default:
			return fmt.Errorf("control.ollama.effort must be low, medium or high, got %q", ctl.Ollama.Effort)
		}
		switch ctl.Ollama.Fallback {
		case "rules", "none":
		default:
			return fmt.Errorf("control.ollama.fallback must be rules or none, got %q", ctl.Ollama.Fallback)
		}
		// The model must answer before the next tick, with time left for the fallback.
		if ctl.Ollama.Timeout >= ctl.Interval {
			return errors.New("control.ollama.timeout must be shorter than control.interval")
		}
	default:
		return fmt.Errorf("control.advisor must be rules or ollama, got %q", ctl.Advisor)
	}
	if c.HealthCheck.Timeout >= c.HealthCheck.Interval {
		return errors.New("health_check.timeout must be shorter than health_check.interval")
	}
	for name, addr := range map[string]string{"listen": c.Listen, "admin.listen": c.Admin.Listen} {
		if _, _, err := net.SplitHostPort(addr); err != nil {
			return fmt.Errorf("%s must look like host:port or :port, got %q", name, addr)
		}
	}
	if c.Listen == c.Admin.Listen && !strings.HasSuffix(c.Listen, ":0") { // ":0" = any free port
		return errors.New("listen and admin.listen must be different addresses")
	}
	if c.Admin.Token != "" && len(c.Admin.Token) < 16 {
		return fmt.Errorf("the admin token must be at least 16 characters (set %s to a long random value)", TokenEnv)
	}
	// Secure by default: an admin API other machines can reach must have a token.
	if !IsLoopback(c.Admin.Listen) && c.Admin.Token == "" && !c.Admin.Insecure {
		return fmt.Errorf("admin.listen %q is reachable from other machines: set %s, "+
			"or admin.insecure: true if this network is fully trusted", c.Admin.Listen, TokenEnv)
	}
	switch c.Log.Format {
	case "text", "json":
	default:
		return fmt.Errorf("log.format must be text or json, got %q", c.Log.Format)
	}
	return nil
}

// IsLoopback reports whether addr (host:port) only accepts connections from
// this machine. ":9090" or "0.0.0.0:9090" mean "every network interface".
func IsLoopback(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// ByteSize is an amount of data written the human way: "512KB", "100MB",
// "2GB", or a plain number of bytes. 1 KB = 1024 bytes, as in nginx.
type ByteSize int64

// UnmarshalYAML lets the config file say max_body_size: 100MB.
func (b *ByteSize) UnmarshalYAML(n *yaml.Node) error {
	v, err := ParseByteSize(n.Value)
	if err != nil {
		return fmt.Errorf("line %d: %w", n.Line, err)
	}
	*b = v
	return nil
}

// ParseByteSize reads "100MB", "1.5GB", "4096" (bytes) or "0" (no limit).
func ParseByteSize(s string) (ByteSize, error) {
	s = strings.ToUpper(strings.TrimSpace(s))
	units := []struct {
		suffix string
		size   float64
	}{{"TB", 1 << 40}, {"GB", 1 << 30}, {"MB", 1 << 20}, {"KB", 1 << 10}, {"B", 1}}
	mult := 1.0
	for _, u := range units {
		if rest, ok := strings.CutSuffix(s, u.suffix); ok {
			s, mult = strings.TrimSpace(rest), u.size
			break
		}
	}
	n, err := strconv.ParseFloat(s, 64)
	if err != nil || n < 0 || math.IsInf(n, 0) || math.IsNaN(n) {
		return 0, fmt.Errorf("size must look like 100MB, 2GB or a number of bytes, got %q", s)
	}
	return ByteSize(n * mult), nil
}
