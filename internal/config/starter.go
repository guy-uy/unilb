package config

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"net/url"
	"os"
	"slices"
	"strconv"

	"gopkg.in/yaml.v3"
)

// starterTemplate is the config file `unilb -init` writes: only the settings
// people actually change, each with one line of explanation. The full list
// lives in config.yaml in the repository.
const starterTemplate = `# UniLB configuration. Start UniLB in this folder with:  unilb
# Every option, explained: https://github.com/guy-uy/unilb/blob/main/config.yaml
# While UniLB runs, saving this file applies it within seconds.

# Where visitors connect. ":8080" = port 8080 on every network interface.
listen: %s

# How to share traffic: round_robin, weighted_round_robin or least_connections.
algorithm: round_robin

# The servers that do the work. weight = share of traffic (default 1, 0 = drain).
%s
# One address per app: requests for a name (or a path) go to its own
# backends. Point the names at this machine first, in your router's DNS or
# your hosts file. Names ending in .localhost work on this computer at once.
%s
# Who may use the apps. lan = devices on your network. To add a password,
# run  unilb -hash-password  and paste the result under users:.
%s# users:
#   yourname: pbkdf2-sha256$600000$...

# HTTPS for every app, with certificates from UniLB's own little authority.
# Then open http://<this machine>:8080/unilb-ca on each device once, to
# trust it. Your own certificate files work too (see docs/https.md).
%s
# UniLB asks each backend for this page every few seconds. 2xx or 3xx = up.
health_check:
  path: %s
  interval: 5s

# The dashboard. 127.0.0.1 = only this computer can open it.
# To open it from other devices, change it to ":9090". It then asks for a
# token, which UniLB makes for you: see it with  unilb -show-token
admin:
  listen: "127.0.0.1:9090"

# The co-pilot that suggests weight changes.
control:
  mode: suggest   # off | suggest (you approve each change) | auto
  advisor: rules  # rules (built in) | ollama (a local AI model, see docs/ai-advisor.md)

log:
  access: %t   # true = one line per request
`

// exampleBackends are used when `unilb -init` is given no backends.
var exampleBackends = []Backend{{Name: "app-1", URL: "http://localhost:3000"}}

// exampleRoutes is shown, commented out, when -init is given no routes.
const exampleRoutes = `# routes:
#   - host: photos.home.lan
#     backends:
#       - url: http://192.168.1.20:2283
#   - host: nas.home.lan
#     health_path: /       # the page health checks ask this app for
#     backends:
#       - url: http://192.168.1.21:5000
`

// Starter returns a ready-to-edit config file that does what these
// command-line settings do.
func Starter(o Overrides) []byte {
	backends, routes, allow := o.Backends, o.Routes, o.Allow
	if len(backends) == 0 && len(routes) == 0 {
		backends = exampleBackends
	}
	// The same names as without a file. On copies: o belongs to the caller.
	named := Config{Backends: slices.Clone(backends), Routes: slices.Clone(routes)}
	for i := range named.Routes {
		named.Routes[i].Backends = slices.Clone(named.Routes[i].Backends)
	}
	named.nameBackends()
	backends, routes = named.Backends, named.Routes
	// Marshal the list with the YAML library, so any name or URL comes out
	// correctly quoted.
	type entry struct {
		Name   string `yaml:"name"`
		URL    string `yaml:"url"`
		Weight *int   `yaml:"weight,omitempty"`
	}
	entries := func(backends []Backend) []entry {
		list := make([]entry, 0, len(backends))
		for _, b := range backends {
			list = append(list, entry{Name: b.Name, URL: b.URL, Weight: b.Weight})
		}
		return list
	}
	type route struct {
		Host     HostList `yaml:"host,omitempty,flow"`
		Path     string   `yaml:"path,omitempty"`
		Backends []entry  `yaml:"backends"`
	}
	backendBlock := "backends: []  # none: a request that matches no route gets a 404\n"
	if len(backends) > 0 {
		backendBlock = toYAML(map[string]any{"backends": entries(backends)})
	}
	routeBlock := exampleRoutes
	if len(routes) > 0 {
		list := make([]route, len(routes))
		for i, r := range routes {
			list[i] = route{Host: r.Host, Path: r.Path, Backends: entries(r.Backends)}
		}
		routeBlock = toYAML(map[string]any{"routes": list})
	}
	allowBlock := "# allow: [lan]\n"
	if len(allow) > 0 {
		allowBlock = toYAML(map[string]any{"allow": yamlFlow(allow)})
	}
	httpsBlock := "# https:\n#   listen: \":8443\"\n"
	if o.HTTPS != "" {
		httpsBlock = toYAML(map[string]any{"https": map[string]string{"listen": o.HTTPS}})
	}
	return fmt.Appendf(nil, starterTemplate, strconv.Quote(cmp.Or(o.Listen, ":8080")), backendBlock, routeBlock, allowBlock, httpsBlock,
		strconv.Quote(cmp.Or(o.HealthPath, "/")), o.AccessLog)
}

// yamlFlow writes a list on one line: [lan, 10.0.0.0/8].
type yamlFlow []string

func (f yamlFlow) MarshalYAML() (any, error) {
	n := &yaml.Node{Kind: yaml.SequenceNode, Style: yaml.FlowStyle}
	for _, s := range f {
		n.Content = append(n.Content, &yaml.Node{Kind: yaml.ScalarNode, Value: s})
	}
	return n, nil
}

// toYAML marshals v with 2-space indents, so names and URLs come out
// correctly quoted, whatever they contain.
func toYAML(v any) string {
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	_ = enc.Encode(v) // can't fail: plain strings and ints
	return buf.String()
}

// hostOf returns "10.0.0.5:3000" for "http://10.0.0.5:3000", the default name.
func hostOf(raw string) string {
	if u, err := url.Parse(raw); err == nil && u.Host != "" {
		return u.Host
	}
	return raw
}

// WriteStarter writes Starter(backends) to path, but never over an existing file.
func WriteStarter(path string, o Overrides) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if errors.Is(err, os.ErrExist) {
		return fmt.Errorf("%s already exists: not overwriting it (delete it, or use -config to pick another name)", path)
	}
	if err != nil {
		return err
	}
	if _, err := f.Write(Starter(o)); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}
