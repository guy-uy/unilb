package config

import (
	"bytes"
	"errors"
	"fmt"
	"net/url"
	"os"

	"gopkg.in/yaml.v3"
)

// starterTemplate is the config file `unilb -init` writes: only the settings
// people actually change, each with one line of explanation. The full list
// lives in config.yaml in the repository.
const starterTemplate = `# UniLB configuration. Start UniLB in this folder with:  unilb
# Every option, explained: https://github.com/guy-uy/unilb/blob/main/config.yaml

# Where visitors connect. ":8080" = port 8080 on every network interface.
listen: ":8080"

# How to share traffic: round_robin, weighted_round_robin or least_connections.
algorithm: round_robin

# The servers that do the work. weight = share of traffic (default 1, 0 = drain).
%s
# UniLB asks each backend for this page every few seconds. 2xx or 3xx = up.
health_check:
  path: /
  interval: 5s

# The dashboard. 127.0.0.1 = only this computer can open it.
# To open it from other devices, listen on ":9090" and set a token first:
#   UNILB_ADMIN_TOKEN=<a long random value>
admin:
  listen: "127.0.0.1:9090"

# The co-pilot that suggests weight changes.
control:
  mode: suggest   # off | suggest (you approve each change) | auto
  advisor: rules  # rules (built in) | ollama (a local AI model, see docs/ai-advisor.md)

log:
  access: false   # true = one line per request
`

// exampleBackends are used when `unilb -init` is given no backends.
var exampleBackends = []Backend{{Name: "app-1", URL: "http://localhost:3000"}}

// Starter returns a ready-to-edit config file for these backends.
func Starter(backends []Backend) []byte {
	if len(backends) == 0 {
		backends = exampleBackends
	}
	// Marshal the list with the YAML library, so any name or URL comes out
	// correctly quoted.
	type entry struct {
		Name   string `yaml:"name"`
		URL    string `yaml:"url"`
		Weight *int   `yaml:"weight,omitempty"`
	}
	list := make([]entry, 0, len(backends))
	for _, b := range backends {
		name := b.Name
		if name == "" {
			name = hostOf(b.URL)
		}
		list = append(list, entry{Name: name, URL: b.URL, Weight: b.Weight})
	}
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	_ = enc.Encode(map[string]any{"backends": list}) // can't fail: plain strings and ints
	return fmt.Appendf(nil, starterTemplate, buf.String())
}

// hostOf returns "10.0.0.5:3000" for "http://10.0.0.5:3000", the default name.
func hostOf(raw string) string {
	if u, err := url.Parse(raw); err == nil && u.Host != "" {
		return u.Host
	}
	return raw
}

// WriteStarter writes Starter(backends) to path, but never over an existing file.
func WriteStarter(path string, backends []Backend) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if errors.Is(err, os.ErrExist) {
		return fmt.Errorf("%s already exists: not overwriting it (delete it, or use -config to pick another name)", path)
	}
	if err != nil {
		return err
	}
	if _, err := f.Write(Starter(backends)); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}
