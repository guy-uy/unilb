// Package config reads the load balancer's settings from a YAML file.
package config

import (
	"errors"
	"fmt"
	"net/url"
	"os"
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
}

// Admin is the control panel API: see live stats and change weights
// without restarting. It's on its own port so it can be kept private.
type Admin struct {
	// Listen defaults to 127.0.0.1:9090. 127.0.0.1 ("localhost") means only
	// programs on this same machine can reach it, not the internet.
	Listen string `yaml:"listen"`
}

// Backend is one server behind the load balancer.
type Backend struct {
	Name string `yaml:"name"`
	URL  string `yaml:"url"`

	// Weight is a pointer so we can tell "not set" (nil, so we use 1) apart
	// from "set to 0" (drain this backend). With a plain int, both would be 0.
	Weight *int `yaml:"weight"`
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
}

// HealthCheck controls how often and how strictly backends are checked.
type HealthCheck struct {
	Path               string        `yaml:"path"`
	Interval           time.Duration `yaml:"interval"`
	Timeout            time.Duration `yaml:"timeout"`
	UnhealthyThreshold int           `yaml:"unhealthy_threshold"` // failures in a row before marking DOWN
	HealthyThreshold   int           `yaml:"healthy_threshold"`   // successes in a row before marking UP again
}

// Load reads the file at path, fills in defaults, and checks the result.
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading config: %w", err)
	}

	var cfg Config
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("parsing config: %w", err)
	}

	cfg.applyDefaults()
	if err := cfg.validate(); err != nil {
		return nil, fmt.Errorf("invalid config: %w", err)
	}
	return &cfg, nil
}

// applyDefaults fills in anything the user left out, so a minimal config still works.
func (c *Config) applyDefaults() {
	if c.Listen == "" {
		c.Listen = ":8080"
	}
	if c.Admin.Listen == "" {
		c.Admin.Listen = "127.0.0.1:9090"
	}
	if c.Algorithm == "" {
		c.Algorithm = "round_robin"
	}
	if c.Proxy.MaxAttempts == 0 {
		c.Proxy.MaxAttempts = 3
	}
	if c.Proxy.ConnectTimeout == 0 {
		c.Proxy.ConnectTimeout = 2 * time.Second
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
			c.Backends[i].Name = c.Backends[i].URL
		}
	}
}

// validate catches mistakes early, at startup, instead of at the first request.
func (c *Config) validate() error {
	if len(c.Backends) == 0 {
		return errors.New("at least one backend is required")
	}
	for _, b := range c.Backends {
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
	if c.HealthCheck.Timeout >= c.HealthCheck.Interval {
		return errors.New("health_check.timeout must be shorter than health_check.interval")
	}
	return nil
}
