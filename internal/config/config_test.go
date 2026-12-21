package config

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/guy-uy/unilb/internal/access"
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

// An exposed admin port without a token gets one made by UniLB: the same
// one on every start, in a file only the owner can read.
func TestMadeToken(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "data")
	t.Setenv(TokenEnv, "")
	t.Setenv(DataDirEnv, dir)
	open := write(t, minimal+"admin:\n  listen: \":9090\"\n")

	cfg, err := LoadWith(open, Overrides{ReadOnly: true})
	if err != nil || cfg.Admin.Token != "" {
		t.Fatalf("read-only load: token %q, err %v", cfg.Admin.Token, err)
	}
	if _, err := os.Stat(dir); err == nil {
		t.Error("a read-only load must not write anything")
	}

	first, err := Load(open)
	if err != nil {
		t.Fatal(err)
	}
	if len(first.Admin.Token) != 48 || !first.Admin.TokenMade {
		t.Errorf("token = %q, made = %v", first.Admin.Token, first.Admin.TokenMade)
	}
	second, err := Load(open)
	if err != nil || second.Admin.Token != first.Admin.Token {
		t.Errorf("the token changed between starts: %v", err)
	}
	path := filepath.Join(dir, TokenFile)
	if st, err := os.Stat(path); err != nil || (runtime.GOOS != "windows" && st.Mode().Perm() != 0o600) {
		t.Errorf("token file: %v, err %v, want mode 0600", st, err)
	}

	// Yours wins, and only this machine needs none.
	t.Setenv(TokenEnv, "a-long-enough-random-token")
	if cfg, err := Load(open); err != nil || cfg.Admin.TokenMade || cfg.Admin.Token != "a-long-enough-random-token" {
		t.Errorf("the token from the environment must win: %+v, %v", cfg.Admin, err)
	}
	t.Setenv(TokenEnv, "")
	if cfg, err := Load(write(t, minimal)); err != nil || cfg.Admin.Token != "" {
		t.Errorf("a loopback dashboard needs no token: %+v, %v", cfg.Admin, err)
	}

	// A damaged file must not become an empty or weak token.
	if err := os.WriteFile(path, []byte("short"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(open); err == nil || !strings.Contains(err.Error(), "damaged") {
		t.Errorf("damaged token file: err = %v", err)
	}
	// Nowhere to save it: refuse to start, never run without one.
	t.Setenv(DataDirEnv, filepath.Join(path, "not-a-folder"))
	if _, err := Load(open); err == nil {
		t.Error("an unwritable data folder must be an error")
	}
}

// Paths are matched after decoding: these could never match, so a password
// on them would protect nothing.
func TestDeadRoutePaths(t *testing.T) {
	for _, path := range []string{"/a//b", "/my%20app", "/%61dmin"} {
		_, err := Load(write(t, "routes:\n  - path: \""+path+"\"\n    backends: [{url: \"http://a:1\"}]\n"))
		if err == nil {
			t.Errorf("path %q can never match: want an error", path)
		}
	}
	if _, err := Load(write(t, "routes:\n  - path: \"/my app\"\n    backends: [{url: \"http://a:1\"}]\n")); err != nil {
		t.Errorf("a space is fine: %v", err)
	}
}

// One server behind two routes needs no made-up names.
func TestSameServerInTwoRoutes(t *testing.T) {
	cfg, err := Load(write(t, `routes:
  - path: /api
    backends: [{url: "http://nas:80"}]
  - host: nas.home.lan
    backends: [{url: "http://nas:80"}, {name: "nas:80-2", url: "http://other:80"}]
  - host: files.home.lan
    backends: [{url: "http://nas:80"}]
`))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, b := range cfg.allBackends() {
		names = append(names, b.Name)
	}
	if got, want := strings.Join(names, " "), "nas:80 nas:80-3 nas:80-2 nas:80-4"; got != want {
		t.Errorf("names = %q, want %q", got, want)
	}
	// The same URL twice in one group is a typo, not two servers.
	if _, err := LoadWith("none.yaml", Overrides{Backends: ParseBackends("nas:80,nas:80")}); err == nil {
		t.Error("the same backend twice: want an error")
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
	if err := WriteStarter(path, Overrides{Backends: ParseBackends(`localhost:3000,api=10.0.0.6:8080,"odd: name"=10.0.0.7`)}); err != nil {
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
	if err := WriteStarter(path, Overrides{}); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Errorf("overwrote an existing file: %v", err)
	}

	// No backends given: an example to edit, still a valid file.
	path = filepath.Join(t.TempDir(), "config.yaml")
	if err := WriteStarter(path, Overrides{}); err != nil {
		t.Fatal(err)
	}
	if cfg, err := Load(path); err != nil || cfg.Backends[0].URL != "http://localhost:3000" {
		t.Errorf("example starter: %v", err)
	}
}

func TestRoutes(t *testing.T) {
	cfg, err := Load(write(t, minimal+`
health_check: {path: /health}
routes:
  - host: Photos.Home.Lan.
    backends:
      - url: http://10.0.0.5:2283
  - host: [nas.home.lan, nas.lan]
    path: /files/
    strip_prefix: true
    health_path: /status
    algorithm: least_connections
    backends:
      - {name: nas, url: http://10.0.0.6:5000, weight: 2}
`))
	if err != nil {
		t.Fatal(err)
	}
	photos, nas := cfg.Routes[0], cfg.Routes[1]
	if photos.Name != "photos.home.lan" || photos.Host[0] != "photos.home.lan" || photos.Algorithm != "round_robin" ||
		photos.HealthPath != "/health" || photos.Backends[0].Name != "10.0.0.5:2283" {
		t.Errorf("photos route = %+v", photos)
	}
	if nas.Name != "nas.home.lan,nas.lan/files" || nas.Path != "/files" || !nas.StripPrefix || nas.HealthPath != "/status" ||
		nas.Algorithm != "least_connections" || nas.Backends[0].WeightOrDefault() != 2 {
		t.Errorf("nas route = %+v", nas)
	}

	// Routes alone are a complete config: no top-level backends needed.
	if _, err := Load(write(t, "routes:\n  - {host: a.lan, backends: [{url: http://10.0.0.5}]}\n")); err != nil {
		t.Errorf("routes without top-level backends: %v", err)
	}
}

func TestRouteValidation(t *testing.T) {
	backend := "\n    backends: [{url: http://10.0.0.9}]"
	for name, routes := range map[string]string{
		"nothing to match":   "  - name: x" + backend,
		"no backends":        "  - host: a.lan",
		"port in host":       "  - host: a.lan:8080" + backend,
		"scheme in host":     "  - host: http://a.lan" + backend,
		"wildcard inside":    "  - host: a.*.lan" + backend,
		"empty label":        "  - host: a..lan" + backend,
		"path without slash": "  - path: api" + backend,
		"dot dot in path":    "  - path: /a/../b" + backend,
		"same match twice":   "  - host: a.lan" + backend + "\n  - host: A.lan." + backend,
		"same name twice":    "  - {name: x, host: a.lan}" + backend + "\n  - {name: x, host: b.lan}" + backend,
		"same backend name":  "  - host: a.lan\n    backends: [{name: a, url: http://10.0.0.9}]",
		"bad algorithm":      "  - host: a.lan\n    algorithm: random" + backend,
		"bad health path":    "  - host: a.lan\n    health_path: status" + backend,
	} {
		if _, err := Load(write(t, minimal+"routes:\n"+routes+"\n")); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestParseRoute(t *testing.T) {
	for in, want := range map[string]string{
		"photos.lan=10.0.0.5:2283":                  "[photos.lan]||http://10.0.0.5:2283",
		"example.com/api=a=10.0.0.5,b=10.0.0.6":     "[example.com]|/api|http://10.0.0.5,http://10.0.0.6",
		"/api/v2=https://10.0.0.7:8443":             "[]|/api/v2|https://10.0.0.7:8443",
		" photos.lan = 10.0.0.5:2283,10.0.0.6:2283": "[photos.lan]||http://10.0.0.5:2283,http://10.0.0.6:2283",
	} {
		r, err := ParseRoute(in)
		var urls []string
		for _, b := range r.Backends {
			urls = append(urls, b.URL)
		}
		if got := fmt.Sprintf("%v|%s|%s", []string(r.Host), r.Path, strings.Join(urls, ",")); err != nil || got != want {
			t.Errorf("%q = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, bad := range []string{"photos.lan", "=10.0.0.5", "photos.lan=", ""} {
		if _, err := ParseRoute(bad); err == nil {
			t.Errorf("%q: accepted", bad)
		}
	}

	// -route replaces the file's routes AND backends; no file needed.
	r, _ := ParseRoute("photos.lan=10.0.0.5:2283")
	cfg, err := LoadWith(write(t, minimal), Overrides{Routes: []Route{r}})
	// Given on the command line, like backends: health checks ask for "/".
	if err != nil || len(cfg.Backends) != 0 || len(cfg.Routes) != 1 || cfg.Routes[0].HealthPath != "/" {
		t.Errorf("file + -route: %v %+v", err, cfg)
	}
	cfg, err = LoadWith(filepath.Join(t.TempDir(), "missing.yaml"), Overrides{Routes: []Route{r}})
	if err != nil || cfg.Routes[0].HealthPath != "/" {
		t.Errorf("-route without a file: %v", err)
	}
}

func TestStarterWithRoutes(t *testing.T) {
	r, _ := ParseRoute("photos.lan=10.0.0.5:2283")
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := WriteStarter(path, Overrides{Routes: []Route{r}, Allow: []string{"lan", "100.64.0.0/10"}, HTTPS: ":8443"}); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil || len(cfg.Backends) != 0 || cfg.Routes[0].Host[0] != "photos.lan" || cfg.Routes[0].Backends[0].URL != "http://10.0.0.5:2283" ||
		len(cfg.Allow) != 2 || cfg.Routes[0].Allow[1] != "100.64.0.0/10" || cfg.HTTPS.Listen != ":8443" {
		t.Errorf("starter with routes: %v %+v", err, cfg)
	}
}

func TestAccessRules(t *testing.T) {
	hash, err := access.HashPassword("pw")
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(write(t, minimal+fmt.Sprintf(`
allow: [lan]
users: {guy: "%s"}
routes:
  - host: a.lan
    backends: [{url: http://10.0.0.5}]
  - host: public.lan
    allow: [any]
    users: {}
    backends: [{url: http://10.0.0.6}]
  - host: vpn.lan
    allow: [lan, 100.64.0.0/10]
    backends: [{url: http://10.0.0.7}]
`, hash)))
	if err != nil {
		t.Fatal(err)
	}
	inherits, public, vpn := cfg.Routes[0], cfg.Routes[1], cfg.Routes[2]
	if len(inherits.Allow) != 1 || inherits.Users["guy"] == "" {
		t.Errorf("a route without rules should get the top-level ones: %+v", inherits)
	}
	if public.Allow[0] != "any" || len(public.Users) != 0 {
		t.Errorf(`"allow: [any]" and "users: {}" should opt out: %+v`, public)
	}
	if len(vpn.Allow) != 2 || vpn.Users["guy"] == "" {
		t.Errorf("its own allow, the top-level users: %+v", vpn)
	}

	for name, yaml := range map[string]string{
		"bad allow":           "allow: [everyone]\n",
		"plain password":      "users: {guy: hunter2}\n",
		"bad allow in route":  "routes:\n  - {host: a.lan, allow: [10.0.0.0/99], backends: [{url: http://10.0.0.5}]}\n",
		"plain pw in a route": "routes:\n  - {host: a.lan, users: {guy: hunter2}, backends: [{url: http://10.0.0.5}]}\n",
	} {
		if _, err := Load(write(t, minimal+yaml)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}

	// -allow on the command line replaces the file's.
	cfg, err = LoadWith(write(t, minimal+"allow: [10.0.0.0/8]\n"), Overrides{Allow: []string{"localhost"}})
	if err != nil || len(cfg.Allow) != 1 || cfg.Allow[0] != "localhost" {
		t.Errorf("-allow: %v %v", err, cfg.Allow)
	}
}

func TestHTTPSConfig(t *testing.T) {
	cfg, err := Load(write(t, minimal+"https: {listen: \":8443\", hosts: [NAS.Lan.]}\n"))
	if err != nil || !cfg.HTTPS.Enabled() || !cfg.HTTPS.Redirects() || cfg.HTTPS.Hosts[0] != "nas.lan" || cfg.DataDir == "" {
		t.Errorf("https on: %v %+v data_dir=%q", err, cfg.HTTPS, cfg.DataDir)
	}
	cfg, _ = Load(write(t, minimal+"https: {cert_file: a.pem, key_file: b.pem}\n"))
	if cfg.HTTPS.Listen != ":8443" {
		t.Errorf("certificate files without listen should turn HTTPS on at :8443, got %q", cfg.HTTPS.Listen)
	}
	cfg, _ = Load(write(t, minimal+"https: {listen: \":443\", redirect: false}\n"))
	if cfg.HTTPS.Redirects() {
		t.Error("redirect: false was ignored")
	}

	t.Setenv(DataDirEnv, "/srv/unilb")
	cfg, err = LoadWith(write(t, minimal+"data_dir: /elsewhere\n"), Overrides{HTTPS: ":9443"})
	if err != nil || cfg.DataDir != "/srv/unilb" || cfg.HTTPS.Listen != ":9443" {
		t.Errorf("UNILB_DATA_DIR and -https: %v %q %q", err, cfg.DataDir, cfg.HTTPS.Listen)
	}

	for name, yaml := range map[string]string{
		"hosts without listen": "https: {hosts: [a.lan]}\n",
		"cert without key":     "https: {listen: \":8443\", cert_file: a.pem}\n",
		"same port as http":    "listen: \":8443\"\nhttps: {listen: \":8443\"}\n",
		"bad address":          "https: {listen: \"8443\"}\n",
		"bad extra host":       "https: {listen: \":8443\", hosts: [\"https://a.lan\"]}\n",
	} {
		if _, err := Load(write(t, minimal+yaml)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// "unilb -init" with the flags you start with writes a file that does the same.
func TestStarterKeepsEveryFlag(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	o := Overrides{Listen: ":80", HealthPath: "/healthz", AccessLog: true}
	for _, s := range []string{"/api=nas:80", "files.home.lan=nas:80"} { // one server, two routes
		r, err := ParseRoute(s)
		if err != nil {
			t.Fatal(err)
		}
		o.Routes = append(o.Routes, r)
	}
	if err := WriteStarter(path, o); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Listen != ":80" || cfg.HealthCheck.Path != "/healthz" || !cfg.Log.Access {
		t.Errorf("listen %q, health %q, access log %v", cfg.Listen, cfg.HealthCheck.Path, cfg.Log.Access)
	}
	if o.Routes[0].Backends[0].Name != "" {
		t.Error("Starter changed the caller's settings")
	}
}
