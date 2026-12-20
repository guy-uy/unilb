package certs

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestAuthorityIsMadeOnceAndKept(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "data")
	a, created, err := LoadOrCreate(dir)
	if err != nil || !created {
		t.Fatalf("first run: created=%v err=%v", created, err)
	}
	if !a.Cert.IsCA || !a.Cert.MaxPathLenZero || a.Cert.NotAfter.Before(time.Now().AddDate(9, 0, 0)) {
		t.Errorf("CA = IsCA %v, MaxPathLenZero %v, until %v", a.Cert.IsCA, a.Cert.MaxPathLenZero, a.Cert.NotAfter)
	}
	b, created, err := LoadOrCreate(dir)
	if err != nil || created || b.Fingerprint() != a.Fingerprint() {
		t.Errorf("second run must load the same CA: created=%v err=%v", created, err)
	}
	if runtime.GOOS != "windows" { // Windows has no Unix file modes
		if st, _ := os.Stat(filepath.Join(dir, KeyFile)); st.Mode().Perm() != 0o600 {
			t.Errorf("key file mode %v, want 0600", st.Mode().Perm())
		}
	}
	if len(strings.Split(a.Fingerprint(), ":")) != 32 || len(a.ShortFingerprint()) != 23 {
		t.Errorf("fingerprint %q / %q", a.Fingerprint(), a.ShortFingerprint())
	}

	// Half a CA is an error, never a reason to make a new key.
	if err := os.Remove(filepath.Join(dir, CertFile)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := LoadOrCreate(dir); err == nil || !strings.Contains(err.Error(), "both exist") {
		t.Errorf("key without certificate: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, CertFile), []byte("garbage"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := LoadOrCreate(dir); err == nil {
		t.Error("a broken certificate file was accepted")
	}
}

// fakeConn reports a local address, like a real connection to us.
type fakeConn struct {
	net.Conn
	local net.Addr
}

func (c fakeConn) LocalAddr() net.Addr { return c.local }

func hello(name string) *tls.ClientHelloInfo {
	return &tls.ClientHelloInfo{ServerName: name, Conn: fakeConn{local: &net.TCPAddr{IP: net.ParseIP("192.168.1.10"), Port: 8443}}}
}

func verify(t *testing.T, a *Authority, c *tls.Certificate, name string) {
	t.Helper()
	pool := x509.NewCertPool()
	pool.AddCert(a.Cert)
	if _, err := c.Leaf.Verify(x509.VerifyOptions{DNSName: name, Roots: pool}); err != nil {
		t.Errorf("certificate for %s doesn't verify: %v", name, err)
	}
}

func TestLocalCertificates(t *testing.T) {
	a, _, err := LoadOrCreate(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	m := NewLocal(a, []string{"photos.home.lan", "*.dev.example.com"}, false)
	for _, name := range []string{"photos.home.lan", "PHOTOS.home.lan.", "app.dev.example.com", "localhost", "x.localhost"} {
		c, err := m.GetCertificate(hello(name))
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		verify(t, a, c, strings.TrimSuffix(strings.ToLower(name), "."))
		if c.Leaf.NotAfter.Sub(c.Leaf.NotBefore) > 32*24*time.Hour {
			t.Errorf("%s: valid %v, want about a month", name, c.Leaf.NotAfter.Sub(c.Leaf.NotBefore))
		}
	}
	for _, name := range []string{"www.google.com", "dev.example.com", "nas.lan"} {
		if _, err := m.GetCertificate(hello(name)); err == nil {
			t.Errorf("%s: signed, but it isn't a route's name", name)
		}
	}

	// No name (the visitor typed an IP): signed for the address they reached.
	c, err := m.GetCertificate(hello(""))
	if err != nil || len(c.Leaf.IPAddresses) != 1 || c.Leaf.IPAddresses[0].String() != "192.168.1.10" {
		t.Fatalf("by IP: %v %v", c, err)
	}

	// With a catch-all, any home name may be signed, but still no public one.
	m = NewLocal(a, nil, true)
	if _, err := m.GetCertificate(hello("nas.lan")); err != nil {
		t.Errorf("catch-all, nas.lan: %v", err)
	}
	if _, err := m.GetCertificate(hello("bank.example")); err == nil {
		t.Error("catch-all: signed a public name nobody listed")
	}
}

func TestLocalCertificatesAreRenewed(t *testing.T) {
	a, _, _ := LoadOrCreate(t.TempDir())
	m := NewLocal(a, []string{"photos.home.lan"}, false)
	now := time.Now()
	m.now = func() time.Time { return now }
	first, _ := m.GetCertificate(hello("photos.home.lan"))
	again, _ := m.GetCertificate(hello("photos.home.lan"))
	if first != again {
		t.Error("the same name should reuse its certificate")
	}
	now = now.Add(leafLifetime - renewBefore + time.Minute)
	renewed, _ := m.GetCertificate(hello("photos.home.lan"))
	if renewed == first || !renewed.Leaf.NotAfter.After(first.Leaf.NotAfter) {
		t.Error("a certificate close to its end should be replaced")
	}
}

// writePair writes a certificate for name, signed by a, as PEM files.
func writePair(t *testing.T, a *Authority, dir, name string) (string, string) {
	t.Helper()
	c, err := a.issue(name, netipNone, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	key, err := x509.MarshalPKCS8PrivateKey(c.PrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	certPath, keyPath := filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem")
	if err := os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: c.Certificate[0]}), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: key}), 0o600); err != nil {
		t.Fatal(err)
	}
	return certPath, keyPath
}

func TestOwnCertificateFilesAreReloaded(t *testing.T) {
	a, _, _ := LoadOrCreate(t.TempDir())
	dir := t.TempDir()
	certPath, keyPath := writePair(t, a, dir, "old.example.com")
	m, err := NewFiles(certPath, keyPath)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	m.now = func() time.Time { return now }
	c, _ := m.GetCertificate(hello("anything"))
	if c.Leaf == nil {
		c.Leaf, _ = x509.ParseCertificate(c.Certificate[0])
	}
	if c.Leaf.DNSNames[0] != "old.example.com" {
		t.Fatalf("serving %v", c.Leaf.DNSNames)
	}

	// certbot renews: new files appear. They're picked up within 30 s.
	time.Sleep(20 * time.Millisecond) // a different modification time
	writePair(t, a, dir, "new.example.com")
	now = now.Add(31 * time.Second)
	c, _ = m.GetCertificate(hello("anything"))
	if leaf, _ := x509.ParseCertificate(c.Certificate[0]); leaf.DNSNames[0] != "new.example.com" {
		t.Errorf("after renewal: serving %v", leaf.DNSNames)
	}

	// A broken renewal keeps the working certificate.
	if err := os.WriteFile(certPath, []byte("half a file"), 0o644); err != nil {
		t.Fatal(err)
	}
	now = now.Add(31 * time.Second)
	if c2, err := m.GetCertificate(hello("anything")); err != nil || c2 != c {
		t.Errorf("broken files: %v, want the previous certificate", err)
	}

	if _, err := NewFiles(filepath.Join(dir, "missing.pem"), keyPath); err == nil {
		t.Error("a missing certificate file was accepted")
	}
}

func TestTrustPage(t *testing.T) {
	a, _, _ := LoadOrCreate(t.TempDir())
	h := a.Trust(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "app") }))
	get := func(path string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
		return rec
	}
	if rec := get(TrustCertPath); rec.Header().Get("Content-Type") != "application/x-x509-ca-cert" || rec.Body.String() != string(a.CertPEM()) {
		t.Errorf("certificate download: %q", rec.Header().Get("Content-Type"))
	}
	if rec := get(TrustPath); !strings.Contains(rec.Body.String(), a.Fingerprint()) || !strings.Contains(rec.Body.String(), "iPhone") {
		t.Error("the trust page should show the fingerprint and the steps")
	}
	if rec := get("/photos"); rec.Body.String() != "app" {
		t.Error("other paths must reach the app")
	}
}

var netipNone = netip.Addr{}
