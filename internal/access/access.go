// Package access decides who may use an app behind UniLB: which networks
// may connect at all (an allowlist), and who must give a password.
//
// Passwords are never stored, only a slow one-way hash of them (PBKDF2 with
// SHA-256 and 600,000 rounds, as OWASP recommends). Checking a guess takes
// about 0.1 s on purpose, which makes guessing millions of passwords
// impractical even for someone who copies the config file. So that a
// visitor who logged in doesn't pay that on every request, correct answers
// are remembered for a while.
package access

import (
	"crypto/hmac"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/netip"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ---------- who may connect ----------

// Words that can stand for groups of addresses in an allow list.
const (
	Any       = "any"       // everyone (the same as no list)
	LAN       = "lan"       // devices on your home or office network, and this machine
	Localhost = "localhost" // this machine only
)

// Allowlist is a set of networks; a nil Allowlist allows everyone.
type Allowlist struct {
	lan, local bool
	prefixes   []netip.Prefix
	text       []string // as written, for messages
}

// ParseAllow reads entries like "lan", "192.168.1.0/24", "10.0.0.5" or
// "fd00::/8". An empty list, or one containing "any", returns nil: no limit.
func ParseAllow(entries []string) (*Allowlist, error) {
	if len(entries) == 0 {
		return nil, nil
	}
	a := &Allowlist{}
	for _, e := range entries {
		e = strings.ToLower(strings.TrimSpace(e))
		a.text = append(a.text, e)
		switch e {
		case Any:
			return nil, nil
		case LAN:
			a.lan = true
			continue
		case Localhost:
			a.local = true
			continue
		}
		if p, err := netip.ParsePrefix(e); err == nil {
			a.prefixes = append(a.prefixes, p.Masked())
			continue
		}
		ip, err := netip.ParseAddr(e)
		if err != nil {
			return nil, fmt.Errorf("allow: %q is not lan, localhost, any, an IP address or a network like 192.168.1.0/24", e)
		}
		ip = ip.Unmap()
		a.prefixes = append(a.prefixes, netip.PrefixFrom(ip, ip.BitLen()))
	}
	return a, nil
}

// Contains reports whether ip may connect.
func (a *Allowlist) Contains(ip netip.Addr) bool {
	if a == nil {
		return true
	}
	ip = ip.Unmap() // ::ffff:192.168.1.5 is 192.168.1.5
	if !ip.IsValid() {
		return false
	}
	if (a.lan || a.local) && ip.IsLoopback() {
		return true
	}
	// Private ranges (10.x, 172.16-31.x, 192.168.x, fc00::/7) and link-local
	// ones (169.254.x, fe80::), which a home router never forwards from outside.
	if a.lan && (ip.IsPrivate() || ip.IsLinkLocalUnicast()) {
		return true
	}
	for _, p := range a.prefixes {
		if p.Contains(ip) {
			return true
		}
	}
	return false
}

// String is the list as written, like "lan, 100.64.0.0/10".
func (a *Allowlist) String() string {
	if a == nil {
		return Any
	}
	return strings.Join(a.text, ", ")
}

// PrivateName reports whether host is a name no outsider can make point
// here: an IP address, a single word like "nas", or a name in a zone that
// only exists inside home networks (.lan, .home.arpa, .local, ...).
func PrivateName(host string) bool {
	if _, err := netip.ParseAddr(host); err == nil || !strings.Contains(host, ".") {
		return true
	}
	for _, zone := range []string{".localhost", ".local", ".lan", ".home", ".home.arpa", ".internal"} {
		if strings.HasSuffix(host, zone) {
			return true
		}
	}
	return false
}

// ---------- passwords ----------

const (
	hashScheme = "pbkdf2-sha256"
	hashRounds = 600_000
)

// HashPassword returns the text to put in the config file for a password:
// "pbkdf2-sha256$600000$<salt>$<hash>". The random salt means two people
// with the same password get different hashes.
func HashPassword(password string) (string, error) {
	return hashWithRounds(password, hashRounds)
}

func hashWithRounds(password string, rounds int) (string, error) {
	if password == "" {
		return "", errors.New("the password is empty")
	}
	salt := make([]byte, 16)
	_, _ = rand.Read(salt) // never fails (see crypto/rand)
	key, err := pbkdf2.Key(sha256.New, password, salt, rounds, sha256.Size)
	if err != nil {
		return "", err
	}
	enc := base64.RawStdEncoding
	return fmt.Sprintf("%s$%d$%s$%s", hashScheme, rounds, enc.EncodeToString(salt), enc.EncodeToString(key)), nil
}

// hash is a parsed password hash.
type hash struct {
	rounds    int
	salt, key []byte
}

// parseHash reads what HashPassword wrote.
func parseHash(s string) (hash, error) {
	bad := fmt.Errorf("%q is not a password hash: make one with  unilb -hash-password", clip(s))
	parts := strings.Split(strings.TrimSpace(s), "$")
	if len(parts) != 4 || parts[0] != hashScheme {
		return hash{}, bad
	}
	rounds, err := strconv.Atoi(parts[1])
	if err != nil || rounds < 10_000 || rounds > 10_000_000 {
		return hash{}, bad
	}
	salt, err1 := base64.RawStdEncoding.DecodeString(parts[2])
	key, err2 := base64.RawStdEncoding.DecodeString(parts[3])
	if err1 != nil || err2 != nil || len(salt) < 8 || len(key) != sha256.Size {
		return hash{}, bad
	}
	return hash{rounds, salt, key}, nil
}

func (h hash) matches(password string) bool {
	key, err := pbkdf2.Key(sha256.New, password, h.salt, h.rounds, len(h.key))
	return err == nil && subtle.ConstantTimeCompare(key, h.key) == 1
}

// CheckHash reports whether s is a hash UniLB can use.
func CheckHash(s string) error {
	_, err := parseHash(s)
	return err
}

// clip shortens a value for an error message, in case someone pasted a
// real password where the hash should go.
func clip(s string) string {
	if len(s) > 12 {
		return s[:12] + "..."
	}
	return s
}

// ---------- policy: the rules for one app ----------

// Policy is who may use one route.
type Policy struct {
	Allow *Allowlist      // nil = any address
	users map[string]hash // nil = no password
	realm string          // shown by the browser's login box
	dummy hash            // checked for unknown names, so they take as long as known ones
}

// NewPolicy builds the rules for a route. users maps names to hashes made
// by HashPassword. It returns nil when there is nothing to check.
func NewPolicy(name string, allow []string, users map[string]string) (*Policy, error) {
	list, err := ParseAllow(allow)
	if err != nil {
		return nil, err
	}
	if list == nil && len(users) == 0 {
		return nil, nil
	}
	p := &Policy{Allow: list, realm: "UniLB"}
	if name != "" {
		p.realm += ": " + name
	}
	if len(users) > 0 {
		p.users = make(map[string]hash, len(users))
		for user, s := range users {
			if user == "" || strings.ContainsAny(user, ":\r\n") {
				return nil, fmt.Errorf("users: %q can't be a user name (no colon)", user)
			}
			h, err := parseHash(s)
			if err != nil {
				return nil, fmt.Errorf("users: %s: %w", user, err)
			}
			p.users[user] = h
			p.dummy = h
		}
	}
	return p, nil
}

// AllowString describes who may connect: "any", "lan", "lan, 10.8.0.0/24".
func (p *Policy) AllowString() string {
	if p == nil {
		return Any
	}
	return p.Allow.String()
}

// HasPassword reports whether visitors must log in.
func (p *Policy) HasPassword() bool { return p != nil && len(p.users) > 0 }

// Users returns the user names, for display.
func (p *Policy) Users() []string {
	if p == nil {
		return nil
	}
	return slices.Sorted(maps.Keys(p.users))
}

// ---------- gate: checks requests against a policy ----------

// After maxFailures wrong passwords from one address within failureWindow,
// that address must wait until the window ends.
const (
	maxFailures   = 10
	failureWindow = time.Minute
	rememberFor   = 10 * time.Minute // how long a correct login is remembered
	maxRemembered = 10_000
)

// Gate checks requests. One Gate serves every route, so an address that
// guesses wrong on one app is slowed down on all of them.
type Gate struct {
	mu       sync.Mutex
	failures map[netip.Addr]*strikes // by limitKey
	known    map[[32]byte]time.Time  // correct logins, as a keyed hash
	secret   []byte                  // the key, random per run
	now      func() time.Time

	// slow limits how many password checks run at once: each one takes
	// 0.1 s of CPU, and guesses from many addresses must not take all of it.
	slow chan struct{}
}

type strikes struct {
	count int
	since time.Time
}

// NewGate returns a Gate with empty memories.
func NewGate() *Gate {
	secret := make([]byte, 32)
	_, _ = rand.Read(secret)
	return &Gate{
		failures: map[netip.Addr]*strikes{},
		known:    map[[32]byte]time.Time{},
		secret:   secret,
		now:      time.Now,
		slow:     make(chan struct{}, max(1, runtime.NumCPU()/2)),
	}
}

// limitKey is what wrong guesses are counted by: the address, or for IPv6
// its /64 network. One home or server gets a whole /64 and could otherwise
// use a fresh address for every guess.
func limitKey(ip netip.Addr) netip.Addr {
	if ip.Is6() {
		if p, err := ip.Prefix(64); err == nil {
			return p.Addr()
		}
	}
	return ip
}

// ClientIP is the address of whoever opened the connection. Headers like
// X-Forwarded-For are ignored: anyone can write those.
func ClientIP(r *http.Request) netip.Addr {
	ap, err := netip.ParseAddrPort(r.RemoteAddr)
	if err != nil {
		return netip.Addr{}
	}
	return ap.Addr().Unmap()
}

// Check lets r through, or answers it (403, 401 or 429) and returns false.
// It returns the logged-in user's name, if the route has passwords.
func (g *Gate) Check(w http.ResponseWriter, r *http.Request, p *Policy) (string, bool) {
	if p == nil {
		return "", true
	}
	ip := ClientIP(r)
	if !p.Allow.Contains(ip) {
		http.Error(w, "403 forbidden: this app only accepts connections from "+describe(p.Allow), http.StatusForbidden)
		return "", false
	}
	if !p.HasPassword() {
		return "", true
	}
	key := limitKey(ip)
	if wait := g.blocked(key); wait > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(int(wait.Seconds())+1))
		http.Error(w, "429 too many wrong passwords: try again in a minute", http.StatusTooManyRequests)
		return "", false
	}
	user, password, ok := r.BasicAuth()
	if ok && g.verify(r, p, user, password) {
		return user, true
	}
	if ok && r.Context().Err() == nil {
		g.strike(key)
		// Not the name itself: people type their password there by mistake.
		_, known := p.users[user]
		slog.Warn("wrong user name or password", "client", ip.String(), "known_user", known, "app", p.realm)
	}
	w.Header().Set("WWW-Authenticate", fmt.Sprintf("Basic realm=%q, charset=\"UTF-8\"", p.realm))
	http.Error(w, "401 log in to use this app", http.StatusUnauthorized)
	return "", false
}

func describe(a *Allowlist) string {
	if a.lan && len(a.prefixes) == 0 && !a.local {
		return "devices on the local network"
	}
	return a.String()
}

// verify checks a user name and password, remembering correct answers.
func (g *Gate) verify(r *http.Request, p *Policy, user, password string) bool {
	mac := hmac.New(sha256.New, g.secret)
	fmt.Fprintf(mac, "%s\x00%s\x00%s\x00%x", p.realm, user, password, p.users[user].key)
	var id [32]byte
	copy(id[:], mac.Sum(nil))

	now := g.now()
	g.mu.Lock()
	seen, ok := g.known[id]
	g.mu.Unlock()
	if ok && now.Sub(seen) < rememberFor {
		return true
	}

	select { // wait for a free slot for the slow check
	case g.slow <- struct{}{}:
		defer func() { <-g.slow }()
	case <-r.Context().Done():
		return false // the visitor left
	}
	h, known := p.users[user]
	if !known {
		p.dummy.matches(password) // take as long as a real check: don't reveal who exists
		return false
	}
	if !h.matches(password) {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(g.known) >= maxRemembered {
		clear(g.known) // forget everyone: they each pay one slow check again
	}
	g.known[id] = now
	return true
}

// blocked returns how long key (see limitKey) must wait, or 0.
func (g *Gate) blocked(ip netip.Addr) time.Duration {
	g.mu.Lock()
	defer g.mu.Unlock()
	s := g.failures[ip]
	if s == nil {
		return 0
	}
	left := failureWindow - g.now().Sub(s.since)
	if left <= 0 {
		delete(g.failures, ip)
		return 0
	}
	if s.count < maxFailures {
		return 0
	}
	return left
}

// strike records one wrong password from key (see limitKey).
func (g *Gate) strike(ip netip.Addr) {
	g.mu.Lock()
	defer g.mu.Unlock()
	now := g.now()
	if _, tracked := g.failures[ip]; !tracked && len(g.failures) >= maxRemembered {
		// Full: forget expired entries, or else the one with the fewest
		// strikes (the oldest of those). Never everything, and never the
		// busiest guessers: flooding the memory from many addresses must not
		// wipe out the strikes of the one guessing.
		var victim netip.Addr
		var least *strikes
		for k, s := range g.failures {
			if now.Sub(s.since) >= failureWindow {
				delete(g.failures, k)
			} else if least == nil || s.count < least.count || (s.count == least.count && s.since.Before(least.since)) {
				victim, least = k, s
			}
		}
		if len(g.failures) >= maxRemembered {
			delete(g.failures, victim)
		}
	}
	s := g.failures[ip]
	if s == nil || now.Sub(s.since) >= failureWindow {
		s = &strikes{since: now}
		g.failures[ip] = s
	}
	s.count++
}
