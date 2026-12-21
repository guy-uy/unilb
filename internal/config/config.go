// Package config reads the load balancer's settings from a YAML file.
package config

import (
	"cmp"
	"errors"
	"fmt"
	"math"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/guy-uy/unilb/internal/access"
	"gopkg.in/yaml.v3"
)

// Config is the whole config file, turned into a Go struct.
// The `yaml:"..."` tags tell the YAML library which key maps to which field.
type Config struct {
	Listen    string    `yaml:"listen"`
	Algorithm string    `yaml:"algorithm"`
	Backends  []Backend `yaml:"backends"`
	Routes    []Route   `yaml:"routes"`

	// Allow and Users protect the backends above, and every route that
	// doesn't set its own (see Route).
	Allow []string          `yaml:"allow"`
	Users map[string]string `yaml:"users"`

	HealthCheck HealthCheck `yaml:"health_check"`
	Proxy       Proxy       `yaml:"proxy"`
	HTTPS       HTTPS       `yaml:"https"`
	Admin       Admin       `yaml:"admin"`
	Control     Control     `yaml:"control"`
	Log         Log         `yaml:"log"`

	// DataDir is where UniLB keeps files it makes, like the local CA.
	// Default: UNILB_DATA_DIR, else "unilb" in your user config folder.
	DataDir string `yaml:"data_dir"`

	// Ephemeral (the demo) writes nothing to the data folder.
	Ephemeral bool `yaml:"-"`
}

// HTTPS serves the apps over https:// as well.
type HTTPS struct {
	// Listen turns HTTPS on at this address, like ":8443" or ":443".
	Listen string `yaml:"listen"`
	// Redirect sends http:// visitors to https:// (default true).
	Redirect *bool `yaml:"redirect"`
	// CertFile and KeyFile are your own certificate (PEM files), read again
	// when they change. Without them, UniLB's local CA signs certificates.
	CertFile string `yaml:"cert_file"`
	KeyFile  string `yaml:"key_file"`
	// Hosts are more names the local CA may sign, besides the routes' hosts.
	Hosts []string `yaml:"hosts"`
}

// Enabled reports whether HTTPS is on.
func (h HTTPS) Enabled() bool { return h.Listen != "" }

// Redirects reports whether http:// visitors are sent to https://.
func (h HTTPS) Redirects() bool { return h.Enabled() && (h.Redirect == nil || *h.Redirect) }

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
	// files that get committed or copied around). If the admin port is
	// reachable from other machines and no token is set, UniLB makes one and
	// keeps it in data_dir (see it with: unilb -show-token).
	Token string `yaml:"token"`

	// TokenMade is true when Token is the one UniLB made.
	TokenMade bool `yaml:"-"`

	// Insecure allows an admin API reachable from other machines WITHOUT a
	// token. Only for trusted, isolated networks.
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

	// DataDirEnv sets data_dir; containers and services point it at a volume.
	DataDirEnv = "UNILB_DATA_DIR"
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

// Route sends the requests that match it to its own group of backends:
// one address per app. Requests that match no route go to the top-level
// backends, if there are any.
type Route struct {
	// Name labels the route on the dashboard. Default: its host and path.
	Name string `yaml:"name"`
	// Host is the name visitors type, like photos.home.lan. "*.home.lan"
	// matches every name under home.lan. A list matches any of them.
	// Empty = any name.
	Host HostList `yaml:"host"`
	// Path is a prefix, like /api: it matches /api and /api/..., not /apix.
	// Case is ignored (/API matches too), so a password on a path holds on
	// servers that ignore case. Empty = every path.
	Path string `yaml:"path"`
	// StripPrefix removes Path before forwarding: /api/users -> /users.
	// For apps that don't know they live under a prefix.
	StripPrefix bool `yaml:"strip_prefix"`
	// HealthPath is the page health checks ask these backends for.
	// Default: health_check.path.
	HealthPath string `yaml:"health_path"`
	// Algorithm for this route. Default: the top-level algorithm.
	Algorithm string    `yaml:"algorithm"`
	Backends  []Backend `yaml:"backends"`

	// Allow lists who may connect: "lan" (devices on your network),
	// "localhost", "any", addresses and networks like 100.64.0.0/10.
	// Default: the top-level allow (no list = anyone).
	Allow []string `yaml:"allow"`
	// Users must log in with a password. Values are hashes made by
	// unilb -hash-password. Default: the top-level users; {} = none.
	Users map[string]string `yaml:"users"`
}

// HostList is one host name or a list of them. In YAML both work:
//
//	host: photos.home.lan
//	host: [photos.home.lan, photos.lan]
type HostList []string

// UnmarshalYAML accepts a single name as well as a list.
func (h *HostList) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind == yaml.ScalarNode {
		*h = HostList{n.Value}
		return nil
	}
	var list []string
	if err := n.Decode(&list); err != nil {
		return fmt.Errorf("line %d: host must be a name or a list of names", n.Line)
	}
	*h = list
	return nil
}

// ParseRoute reads the -route flag: "HOST[/PATH]=BACKENDS" or "/PATH=BACKENDS",
// where BACKENDS is a comma-separated list like on the command line:
//
//	photos.home.lan=192.168.1.20:2283
//	example.com/api=api-1=10.0.0.5:8080,api-2=10.0.0.6:8080
func ParseRoute(s string) (Route, error) {
	match, backends, ok := strings.Cut(s, "=")
	if !ok || strings.TrimSpace(match) == "" || strings.TrimSpace(backends) == "" {
		return Route{}, fmt.Errorf("-route %q: write it as HOST=BACKEND, HOST/PATH=BACKEND or /PATH=BACKEND", s)
	}
	var r Route
	match = strings.TrimSpace(match)
	if host, path, found := strings.Cut(match, "/"); found {
		r.Path = "/" + path
		match = host
	}
	if match != "" {
		r.Host = HostList{match}
	}
	r.Backends = ParseBackends(backends)
	return r, nil
}

// allBackends lists every backend: the top-level ones, then each route's.
func (c *Config) allBackends() []*Backend {
	var out []*Backend
	for i := range c.Backends {
		out = append(out, &c.Backends[i])
	}
	for i := range c.Routes {
		for j := range c.Routes[i].Backends {
			out = append(out, &c.Routes[i].Backends[j])
		}
	}
	return out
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
	Allow      []string // -allow lan
	HTTPS      string   // -https: the HTTPS address
	Backends   []Backend
	Routes     []Route
	Listen     string
	HealthPath string
	AccessLog  bool
	// ReadOnly skips making an admin token: for commands that only look at
	// the settings, like -healthcheck.
	ReadOnly bool
}

// Load reads the file at path, fills in defaults, and checks the result.
func Load(path string) (*Config, error) { return LoadWith(path, Overrides{}) }

// LoadWith is Load plus command-line overrides.
func LoadWith(path string, o Overrides) (*Config, error) {
	backendsEnv := os.Getenv(BackendsEnv)
	quick := len(o.Backends) > 0 || len(o.Routes) > 0 || backendsEnv != "" // backends given without a file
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
	if len(o.Backends) > 0 || len(o.Routes) > 0 {
		// Backends or routes on the command line replace the file's: that
		// way "unilb -route ..." never mixes in a forgotten list.
		cfg.Backends, cfg.Routes = o.Backends, o.Routes
	}
	if o.Listen != "" {
		cfg.Listen = o.Listen
	}
	if len(o.Allow) > 0 {
		cfg.Allow = o.Allow
	}
	if o.HTTPS != "" {
		cfg.HTTPS.Listen = o.HTTPS
	}
	if d := os.Getenv(DataDirEnv); d != "" {
		cfg.DataDir = d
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
	// Secure by default: an admin API other machines can reach always has a
	// token, even if nobody set one.
	if cfg.needsToken() && !o.ReadOnly {
		token, err := ensureToken(cfg.DataDir)
		if err != nil {
			return nil, fmt.Errorf("admin.listen %q is reachable from other machines, so it needs a token, "+
				"and one couldn't be saved in %s (%w): make that folder writable or set %s",
				cfg.Admin.Listen, cfg.DataDir, err, TokenEnv)
		}
		cfg.Admin.Token, cfg.Admin.TokenMade = token, true
	}
	return &cfg, nil
}

// minToken is the shortest admin token accepted.
const minToken = 16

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
	if c.HTTPS.Listen == "" && c.HTTPS.CertFile != "" {
		c.HTTPS.Listen = ":8443" // giving a certificate means "use HTTPS"
	}
	for i, h := range c.HTTPS.Hosts {
		c.HTTPS.Hosts[i] = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(h)), ".")
	}
	if c.DataDir == "" {
		c.DataDir = "unilb-data" // next to where UniLB runs, if there's no user folder
		if dir, err := os.UserConfigDir(); err == nil {
			c.DataDir = filepath.Join(dir, "unilb")
		}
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
	c.nameBackends()
	for i := range c.Routes {
		r := &c.Routes[i]
		for j, h := range r.Host {
			r.Host[j] = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(h)), ".")
		}
		// "/api/" and "/api" mean the same prefix; "/" means every path.
		r.Path = strings.TrimRight(strings.TrimSpace(r.Path), "/")
		if r.Name == "" {
			r.Name = strings.Join(r.Host, ",") + r.Path
		}
		if r.Algorithm == "" {
			r.Algorithm = c.Algorithm
		}
		if r.HealthPath == "" {
			r.HealthPath = c.HealthCheck.Path
		}
		// A route without its own rules gets the top-level ones. "allow: [any]"
		// or "users: {}" opt a route out.
		if r.Allow == nil {
			r.Allow = c.Allow
		}
		if r.Users == nil {
			r.Users = c.Users
		}
	}
}

// validate catches mistakes early, at startup, instead of at the first request.
// nameBackends names the backends that have no name after their host:port,
// which reads better on the dashboard than the full URL. Two routes may use
// the same server (its /api and its home page, say): the second one is then
// called "10.0.0.5:3000-2". The same URL twice in one group is a mistake:
// it keeps its name, and validate reports it.
func (c *Config) nameBackends() {
	taken := map[string]bool{}
	for _, b := range c.allBackends() {
		taken[b.Name] = true
	}
	groups := [][]Backend{c.Backends}
	for _, r := range c.Routes {
		groups = append(groups, r.Backends)
	}
	for _, group := range groups {
		urls := map[string]bool{}
		for i := range group {
			b := &group[i]
			if b.Name == "" {
				base := hostOf(b.URL)
				b.Name = base
				for n := 2; taken[b.Name] && !urls[b.URL]; n++ {
					b.Name = fmt.Sprintf("%s-%d", base, n)
				}
				taken[b.Name] = true
			}
			urls[b.URL] = true
		}
	}
}

func (c *Config) validate() error {
	if len(c.Backends) == 0 && len(c.Routes) == 0 {
		return fmt.Errorf("at least one backend is required: list them under backends: or set %s", BackendsEnv)
	}
	if err := c.validateRoutes(); err != nil {
		return err
	}
	if _, err := access.NewPolicy("", c.Allow, c.Users); err != nil {
		return err
	}
	if err := c.validateHTTPS(); err != nil {
		return err
	}
	seen := map[string]bool{}
	for _, b := range c.allBackends() {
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
	if c.Admin.Token != "" && len(c.Admin.Token) < minToken {
		return fmt.Errorf("the admin token must be at least %d characters (set %s to a long random value)", minToken, TokenEnv)
	}
	switch c.Log.Format {
	case "text", "json":
	default:
		return fmt.Errorf("log.format must be text or json, got %q", c.Log.Format)
	}
	return nil
}

// validateRoutes checks every route: something to match, valid hosts and
// paths, no two routes matching the same thing, and backends to send to.
func (c *Config) validateRoutes() error {
	seen := map[string]bool{}
	names := map[string]bool{}
	for _, r := range c.Routes {
		where := fmt.Sprintf("route %q", r.Name)
		if len(r.Host) == 0 && r.Path == "" {
			return fmt.Errorf("%s: give it a host or a path (backends for everything else go under the top-level backends:)", where)
		}
		if len(r.Backends) == 0 {
			return fmt.Errorf("%s: list at least one backend under it", where)
		}
		if names[r.Name] {
			return fmt.Errorf("two routes are named %q: names must be unique", r.Name)
		}
		names[r.Name] = true
		for _, h := range r.Host {
			if err := validRouteHost(h); err != nil {
				return fmt.Errorf("%s: %w", where, err)
			}
		}
		if r.Path != "" && (!strings.HasPrefix(r.Path, "/") || strings.ContainsAny(r.Path, "?#") || slices.Contains(strings.Split(r.Path, "/"), "..")) {
			return fmt.Errorf("%s: path must look like /api, got %q", where, r.Path)
		}
		// Requests are compared after decoding and with "//" merged, so these
		// would never match, and the route's password would protect nothing.
		if strings.Contains(r.Path, "//") {
			return fmt.Errorf("%s: path %q has a double slash: write it with single ones", where, r.Path)
		}
		if strings.Contains(r.Path, "%") {
			return fmt.Errorf("%s: path %q: write the plain character instead of a %%-code (a space for %%20)", where, r.Path)
		}
		if !strings.HasPrefix(r.HealthPath, "/") {
			return fmt.Errorf("%s: health_path must start with /", where)
		}
		if _, err := access.NewPolicy(r.Name, r.Allow, r.Users); err != nil {
			return fmt.Errorf("%s: %w", where, err)
		}
		switch r.Algorithm {
		case "round_robin", "weighted_round_robin", "least_connections":
		default:
			return fmt.Errorf("%s: algorithm must be round_robin, weighted_round_robin or least_connections, got %q", where, r.Algorithm)
		}
		hosts := r.Host
		if len(hosts) == 0 {
			hosts = HostList{""}
		}
		for _, h := range hosts {
			key := h + r.Path
			if seen[key] {
				return fmt.Errorf("%s: another route already matches %s%s", where, cmp.Or(h, "any host"), r.Path)
			}
			seen[key] = true
		}
	}
	return nil
}

func (c *Config) validateHTTPS() error {
	h := c.HTTPS
	if !h.Enabled() {
		if h.CertFile != "" || h.KeyFile != "" || len(h.Hosts) > 0 {
			return errors.New("https: set https.listen (like \":8443\") to turn HTTPS on")
		}
		return nil
	}
	_, port, err := net.SplitHostPort(h.Listen)
	if err != nil {
		return fmt.Errorf("https.listen must look like \":8443\" or \"0.0.0.0:443\", got %q", h.Listen)
	}
	if h.Listen == c.Listen && port != "0" { // port 0 = any free port: no clash
		return fmt.Errorf("https.listen and listen are both %q: HTTPS needs its own port", h.Listen)
	}
	if (h.CertFile == "") != (h.KeyFile == "") {
		return errors.New("https: give both cert_file and key_file, or neither (then UniLB's local CA makes certificates)")
	}
	for _, name := range h.Hosts {
		if err := validRouteHost(name); err != nil {
			return fmt.Errorf("https.hosts: %w", err)
		}
	}
	return nil
}

// validRouteHost accepts names like photos.home.lan and *.home.lan.
func validRouteHost(h string) error {
	name := strings.TrimPrefix(h, "*.")
	switch {
	case name == "" || strings.ContainsAny(name, "*/:@ "):
		return fmt.Errorf("host must be a name like photos.home.lan or *.home.lan (no port, no scheme), got %q", h)
	case strings.HasPrefix(name, ".") || strings.Contains(name, ".."):
		return fmt.Errorf("host %q has an empty part", h)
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
