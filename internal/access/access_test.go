package access

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"
)

func TestAllowlist(t *testing.T) {
	lan, _ := ParseAllow([]string{"lan"})
	local, _ := ParseAllow([]string{"localhost"})
	mixed, _ := ParseAllow([]string{" LAN ", "100.64.0.0/10", "203.0.113.7"})
	for _, c := range []struct {
		list  *Allowlist
		ip    string
		allow bool
	}{
		{lan, "192.168.1.5", true},
		{lan, "10.1.2.3", true},
		{lan, "172.16.0.1", true},
		{lan, "172.31.255.255", true},
		{lan, "169.254.10.1", true}, // link-local
		{lan, "127.0.0.1", true},
		{lan, "::1", true},
		{lan, "fd12:3456::1", true}, // IPv6 home networks
		{lan, "fe80::1", true},
		{lan, "::ffff:192.168.1.5", true}, // IPv4 seen through an IPv6 socket
		{lan, "8.8.8.8", false},
		{lan, "172.32.0.1", false},
		{lan, "100.64.0.1", false}, // Tailscale and carrier NAT: add them yourself
		{lan, "2001:db8::1", false},
		{local, "127.0.0.1", true},
		{local, "192.168.1.5", false},
		{mixed, "100.101.102.103", true},
		{mixed, "203.0.113.7", true},
		{mixed, "203.0.113.8", false},
		{nil, "8.8.8.8", true}, // no list: anyone
	} {
		if got := c.list.Contains(netip.MustParseAddr(c.ip)); got != c.allow {
			t.Errorf("%v contains %s = %v, want %v", c.list, c.ip, got, c.allow)
		}
	}
	if lan.Contains(netip.Addr{}) {
		t.Error("an unknown address must not pass a list")
	}
	if a, err := ParseAllow([]string{"lan", "any"}); a != nil || err != nil {
		t.Errorf(`"any" should mean no limit: %v %v`, a, err)
	}
	for _, bad := range []string{"everyone", "192.168.1", "10.0.0.0/33", "http://10.0.0.5"} {
		if _, err := ParseAllow([]string{bad}); err == nil {
			t.Errorf("%q: accepted", bad)
		}
	}
}

func TestPasswordHash(t *testing.T) {
	h1, err := HashPassword("correct horse")
	if err != nil {
		t.Fatal(err)
	}
	h2, _ := HashPassword("correct horse")
	if h1 == h2 {
		t.Error("the same password must hash differently each time (random salt)")
	}
	if !strings.HasPrefix(h1, "pbkdf2-sha256$600000$") || strings.Contains(h1, "correct") {
		t.Errorf("hash = %q", h1)
	}
	parsed, err := parseHash(h1)
	if err != nil {
		t.Fatal(err)
	}
	if !parsed.matches("correct horse") || parsed.matches("correct horse ") || parsed.matches("") {
		t.Error("the hash must match its password and nothing else")
	}
	for _, bad := range []string{"", "correct horse", "pbkdf2-sha256$600000$abc", "pbkdf2-sha256$5$c2FsdHNhbHQ$" + strings.Repeat("A", 43), "bcrypt$x$y$z"} {
		if CheckHash(bad) == nil {
			t.Errorf("%q: accepted as a hash", bad)
		}
	}
	// A real password pasted by mistake isn't echoed whole in the error.
	if err := CheckHash("my-very-secret-password"); strings.Contains(err.Error(), "secret-password") {
		t.Errorf("error shows the value: %v", err)
	}
	if _, err := HashPassword(""); err == nil {
		t.Error("an empty password was accepted")
	}
}

// policy builds a password-protected policy with quick hashes.
func policy(t *testing.T, allow ...string) *Policy {
	t.Helper()
	h, err := hashWithRounds("s3cret", 10_000)
	if err != nil {
		t.Fatal(err)
	}
	p, err := NewPolicy("photos", allow, map[string]string{"guy": h})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func try(g *Gate, p *Policy, ip, user, password string) *httptest.ResponseRecorder {
	r := httptest.NewRequest("GET", "/", nil)
	r.RemoteAddr = ip + ":51000"
	if user != "" {
		r.SetBasicAuth(user, password)
	}
	w := httptest.NewRecorder()
	if _, ok := g.Check(w, r, p); ok {
		w.WriteHeader(http.StatusOK)
	}
	return w
}

func TestGate(t *testing.T) {
	g := NewGate()
	p := policy(t, "lan")
	if w := try(g, p, "8.8.8.8", "guy", "s3cret"); w.Code != http.StatusForbidden {
		t.Errorf("outside the network: %d, want 403 even with the right password", w.Code)
	}
	w := try(g, p, "192.168.1.5", "", "")
	if w.Code != http.StatusUnauthorized || !strings.Contains(w.Header().Get("WWW-Authenticate"), `Basic realm="UniLB: photos"`) {
		t.Errorf("no password: %d %q, want 401 asking to log in", w.Code, w.Header().Get("WWW-Authenticate"))
	}
	if w := try(g, p, "192.168.1.5", "guy", "wrong"); w.Code != http.StatusUnauthorized {
		t.Errorf("wrong password: %d, want 401", w.Code)
	}
	if w := try(g, p, "192.168.1.5", "nobody", "s3cret"); w.Code != http.StatusUnauthorized {
		t.Errorf("unknown user: %d, want 401", w.Code)
	}
	if w := try(g, p, "192.168.1.5", "guy", "s3cret"); w.Code != http.StatusOK {
		t.Errorf("right password: %d, want through", w.Code)
	}
	if len(g.known) != 1 {
		t.Errorf("the correct login should be remembered, have %d", len(g.known))
	}
	if _, ok := g.Check(httptest.NewRecorder(), httptest.NewRequest("GET", "/", nil), nil); !ok {
		t.Error("no policy: everyone may pass")
	}
}

// Ten wrong guesses in a minute lock that address out for the rest of the
// minute, even with the right password; other addresses aren't affected.
func TestGuessingIsSlowedDown(t *testing.T) {
	g := NewGate()
	now := time.Unix(1_700_000_000, 0)
	g.now = func() time.Time { return now }
	p := policy(t)
	for range maxFailures {
		try(g, p, "10.0.0.66", "guy", "guess")
	}
	w := try(g, p, "10.0.0.66", "guy", "s3cret")
	if w.Code != http.StatusTooManyRequests || w.Header().Get("Retry-After") == "" {
		t.Errorf("after %d wrong guesses: %d, want 429 with Retry-After", maxFailures, w.Code)
	}
	if w := try(g, p, "10.0.0.7", "guy", "s3cret"); w.Code != http.StatusOK {
		t.Errorf("another address: %d, want through", w.Code)
	}
	now = now.Add(failureWindow)
	if w := try(g, p, "10.0.0.66", "guy", "s3cret"); w.Code != http.StatusOK {
		t.Errorf("a minute later: %d, want through", w.Code)
	}
}

func TestPolicyValidation(t *testing.T) {
	if p, err := NewPolicy("x", nil, nil); p != nil || err != nil {
		t.Errorf("no rules: %v %v, want nil", p, err)
	}
	if p, _ := NewPolicy("x", []string{"any"}, map[string]string{}); p != nil {
		t.Error(`"any" and no users: want nil`)
	}
	if _, err := NewPolicy("x", nil, map[string]string{"guy": "plain-text-password"}); err == nil {
		t.Error("a plain password was accepted as a hash")
	}
	h, _ := hashWithRounds("pw", 10_000)
	if _, err := NewPolicy("x", nil, map[string]string{"a:b": h}); err == nil {
		t.Error("a user name with a colon was accepted")
	}
	var nilPolicy *Policy
	if nilPolicy.HasPassword() || nilPolicy.AllowString() != "any" || nilPolicy.Users() != nil {
		t.Error("a nil policy must read as: anyone, no password")
	}
}

// IPv6 guesses count per /64: a guesser can't take a fresh address from
// their network for every try.
func TestIPv6GuessesCountPerNetwork(t *testing.T) {
	g := NewGate()
	p := policy(t)
	for i := range maxFailures {
		try(g, p, fmt.Sprintf("[2001:db8:1:2::%x]", i+1), "guy", "guess")
	}
	if w := try(g, p, "[2001:db8:1:2::ffff]", "guy", "s3cret"); w.Code != http.StatusTooManyRequests {
		t.Errorf("another address in the same /64: %d, want 429", w.Code)
	}
	if w := try(g, p, "[2001:db8:1:3::1]", "guy", "s3cret"); w.Code != http.StatusOK {
		t.Errorf("another /64: %d, want through", w.Code)
	}
}

// When the memory of guessers is full, the oldest entries go: never the
// strikes of whoever is guessing right now.
func TestFullMemoryKeepsActiveStrikes(t *testing.T) {
	g := NewGate()
	now := time.Unix(1_700_000_000, 0)
	g.now = func() time.Time { return now }
	others := func(n, from int) {
		for i := range n {
			g.strike(netip.AddrFrom4([4]byte{10, byte((from + i) >> 16), byte((from + i) >> 8), byte(from + i)}))
		}
	}
	guesser := netip.MustParseAddr("192.0.2.66")
	for range maxFailures - 1 {
		g.strike(guesser)
	}
	now = now.Add(time.Second)
	others(maxRemembered+100, 0) // floods the memory with new addresses
	g.strike(guesser)
	if g.blocked(guesser) == 0 {
		t.Error("the guesser's strikes were forgotten when the memory filled up")
	}
	if len(g.failures) > maxRemembered {
		t.Errorf("memory holds %d entries, limit %d", len(g.failures), maxRemembered)
	}
}
