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
	Backends    []Backend   `yaml:"backends"`
	HealthCheck HealthCheck `yaml:"health_check"`
}

// Backend is one server behind the load balancer.
type Backend struct {
	Name string `yaml:"name"`
	URL  string `yaml:"url"`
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
	}
	if c.HealthCheck.Timeout >= c.HealthCheck.Interval {
		return errors.New("health_check.timeout must be shorter than health_check.interval")
	}
	return nil
}
