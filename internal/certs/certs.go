// Package certs gives UniLB its HTTPS certificates.
//
// Browsers only show the padlock when a certificate is signed by someone
// they trust. On the internet that's a public authority like Let's Encrypt,
// which only signs names it can check on the internet: photos.home.lan
// isn't one. So UniLB can be its own small authority ("local CA"):
//
//  1. The first time HTTPS is on, it makes a CA: a certificate and a
//     private key, kept in the data folder. The key never leaves it.
//  2. You install the CA's certificate (not the key) on your devices once.
//     They then trust whatever this CA signs.
//  3. When a browser asks for photos.home.lan, UniLB signs a certificate
//     for that name on the spot, valid for a month, and renews it itself.
//
// Or bring your own certificate files (Manager with Files): they are read
// again when they change, so a renewal by certbot needs no restart.
package certs

import (
	"bytes"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/guy-uy/unilb/internal/access"
)

// File names of the CA in the data folder.
const (
	CertFile = "unilb-ca.crt" // public: install this on your devices
	KeyFile  = "unilb-ca.key" // secret: anyone with it can fake sites to those devices
)

const (
	caLifetime    = 10 * 365 * 24 * time.Hour
	leafLifetime  = 30 * 24 * time.Hour
	renewBefore   = 10 * 24 * time.Hour // renew a leaf with less than this left
	clockSkew     = time.Hour           // valid from an hour ago: device clocks drift
	maxCachedLeaf = 1000
)

// Authority is a local certificate authority.
type Authority struct {
	Cert    *x509.Certificate
	key     crypto.Signer
	certPEM []byte
}

// LoadOrCreate reads the CA in dir, or makes one if there's none yet.
// created says which happened.
func LoadOrCreate(dir string) (a *Authority, created bool, err error) {
	certPath, keyPath := filepath.Join(dir, CertFile), filepath.Join(dir, KeyFile)
	certPEM, certErr := os.ReadFile(certPath)
	keyPEM, keyErr := os.ReadFile(keyPath)
	switch {
	case certErr == nil && keyErr == nil:
		a, err := parseAuthority(certPEM, keyPEM)
		if err != nil {
			return nil, false, fmt.Errorf("local CA in %s: %w", dir, err)
		}
		return a, false, nil
	case errors.Is(certErr, os.ErrNotExist) && errors.Is(keyErr, os.ErrNotExist):
		a, err := newAuthority()
		if err != nil {
			return nil, false, err
		}
		return a, true, a.save(dir)
	case certErr == nil || keyErr == nil:
		// One file without the other: don't guess, and never overwrite a key
		// that devices may already trust.
		return nil, false, fmt.Errorf("local CA in %s: %s and %s must both exist, or neither (delete the other to make a new CA)", dir, CertFile, KeyFile)
	default:
		return nil, false, fmt.Errorf("local CA: %w", errors.Join(certErr, keyErr))
	}
}

func newAuthority() (*Authority, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	host, _ := os.Hostname()
	now := time.Now()
	tmpl := &x509.Certificate{
		SerialNumber: serial(),
		Subject: pkix.Name{
			CommonName:   strings.TrimSpace("UniLB local CA " + host),
			Organization: []string{"UniLB local CA"},
		},
		NotBefore:             now.Add(-clockSkew),
		NotAfter:              now.Add(caLifetime),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
		IsCA:                  true,
		MaxPathLenZero:        true, // it signs sites, never other CAs
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, key.Public(), key)
	if err != nil {
		return nil, err
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, err
	}
	return &Authority{Cert: cert, key: key, certPEM: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})}, nil
}

func parseAuthority(certPEM, keyPEM []byte) (*Authority, error) {
	cb, _ := pem.Decode(certPEM)
	kb, _ := pem.Decode(keyPEM)
	if cb == nil || kb == nil {
		return nil, errors.New("the files aren't PEM certificates and keys")
	}
	cert, err := x509.ParseCertificate(cb.Bytes)
	if err != nil {
		return nil, err
	}
	k, err := x509.ParsePKCS8PrivateKey(kb.Bytes)
	if err != nil {
		return nil, err
	}
	key, ok := k.(crypto.Signer)
	if !ok || !cert.IsCA {
		return nil, errors.New("not a CA certificate and key")
	}
	type equaler interface{ Equal(crypto.PublicKey) bool }
	if pub, ok := key.Public().(equaler); !ok || !pub.Equal(cert.PublicKey) {
		return nil, errors.New("the key doesn't belong to the certificate")
	}
	if time.Now().After(cert.NotAfter) {
		return nil, fmt.Errorf("it expired on %s: delete both files to make a new one, then install it on your devices again", cert.NotAfter.Format(time.DateOnly))
	}
	return &Authority{Cert: cert, key: key, certPEM: pem.EncodeToMemory(cb)}, nil
}

// save writes the CA: the key readable by this user only.
func (a *Authority) save(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("local CA: %w", err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(a.key)
	if err != nil {
		return err
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
	// O_EXCL: if another UniLB made a CA a moment ago, keep that one.
	if err := writeNew(filepath.Join(dir, KeyFile), keyPEM, 0o600); err != nil {
		return fmt.Errorf("local CA: %w", err)
	}
	if err := writeNew(filepath.Join(dir, CertFile), a.certPEM, 0o644); err != nil {
		return fmt.Errorf("local CA: %w", err)
	}
	return nil
}

func writeNew(path string, data []byte, perm os.FileMode) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// CertPEM is the CA certificate to install on devices.
func (a *Authority) CertPEM() []byte { return a.certPEM }

// Fingerprint is the SHA-256 of the CA certificate, like "3F:A2:...", so a
// person can check that the file their phone downloaded is the right one.
func (a *Authority) Fingerprint() string {
	sum := sha256.Sum256(a.Cert.Raw)
	hex := fmt.Sprintf("%X", sum[:])
	var b strings.Builder
	for i := 0; i < len(hex); i += 2 {
		if i > 0 {
			b.WriteByte(':')
		}
		b.WriteString(hex[i : i+2])
	}
	return b.String()
}

// issue signs a certificate for one name or IP address.
func (a *Authority) issue(name string, ip netip.Addr, now time.Time) (*tls.Certificate, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	tmpl := &x509.Certificate{
		SerialNumber: serial(),
		Subject:      pkix.Name{Organization: []string{"UniLB local CA"}},
		NotBefore:    now.Add(-clockSkew),
		NotAfter:     now.Add(leafLifetime),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	if ip.IsValid() {
		tmpl.Subject.CommonName = ip.String()
		tmpl.IPAddresses = []net.IP{ip.AsSlice()}
	} else {
		tmpl.Subject.CommonName = name
		tmpl.DNSNames = []string{name}
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, a.Cert, key.Public(), a.key)
	if err != nil {
		return nil, err
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, err
	}
	return &tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: leaf}, nil
}

func serial() *big.Int {
	n, _ := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
	return n
}

// ---------- Manager: picks the certificate for each connection ----------

// Manager answers "which certificate?" for every new HTTPS connection.
type Manager struct {
	ca    *Authority // signs certificates on the spot, or
	files *fileCert  // serves the user's own files

	names        []string // names it may sign: exact or "*.home.lan"
	privateNames bool     // also any home name (for the catch-all)

	mu      sync.Mutex
	cache   map[string]*tls.Certificate
	refused map[string]bool // names already logged as refused
	now     func() time.Time
}

// NewLocal returns a Manager that signs certificates with ca. It signs the
// names listed (exact, or "*.home.lan" for any name under home.lan), and,
// if privateNames is set, any home name (nas, nas.lan, x.home.arpa...) and
// IP address too: that's for the catch-all, which answers any name.
func NewLocal(ca *Authority, names []string, privateNames bool) *Manager {
	return &Manager{ca: ca, names: names, privateNames: privateNames, cache: map[string]*tls.Certificate{}, now: time.Now}
}

// NewFiles returns a Manager that serves the certificate in these files,
// read again whenever they change.
func NewFiles(certFile, keyFile string) (*Manager, error) {
	f := &fileCert{certFile: certFile, keyFile: keyFile}
	if err := f.load(); err != nil {
		return nil, err
	}
	return &Manager{files: f, now: time.Now}, nil
}

// TLSConfig is a server configuration using this Manager. TLS 1.2 is the
// oldest it accepts: 1.0 and 1.1 have known weaknesses.
func (m *Manager) TLSConfig() *tls.Config {
	return &tls.Config{MinVersion: tls.VersionTLS12, GetCertificate: m.GetCertificate}
}

// GetCertificate is called by Go's TLS server during each handshake.
func (m *Manager) GetCertificate(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
	if m.files != nil {
		return m.files.get(m.now())
	}
	name := strings.TrimSuffix(strings.ToLower(hello.ServerName), ".")
	var ip netip.Addr
	if name == "" {
		// No name: the visitor typed an IP address, like https://192.168.1.10.
		// Sign for the address they reached, which is ours by definition.
		if hello.Conn == nil {
			return nil, errors.New("no server name")
		}
		ap, err := netip.ParseAddrPort(hello.Conn.LocalAddr().String())
		if err != nil {
			return nil, err
		}
		ip = ap.Addr().Unmap()
		name = ip.String()
	} else if !m.mayIssue(name) {
		m.logRefusal(name)
		return nil, fmt.Errorf("no certificate for %q", name)
	}
	return m.leaf(name, ip)
}

// mayIssue reports whether the CA may sign name. Signing only known names
// keeps a scanner from filling memory with certificates for made-up ones.
func (m *Manager) mayIssue(name string) bool {
	if name == "localhost" || strings.HasSuffix(name, ".localhost") {
		return true
	}
	for _, pattern := range m.names {
		if pattern == name || (strings.HasPrefix(pattern, "*.") && strings.HasSuffix(name, pattern[1:])) {
			return true
		}
	}
	return m.privateNames && access.PrivateName(name)
}

// logRefusal says once per name why a browser got no certificate: without
// it, all the user sees is a vague connection error.
func (m *Manager) logRefusal(name string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.refused == nil || len(m.refused) >= 100 {
		m.refused = map[string]bool{} // forget, so a scanner can't fill memory
	}
	if !m.refused[name] {
		m.refused[name] = true
		slog.Warn("https: not signing a certificate for this name: add it to a route's host or to https.hosts", "name", name)
	}
}

// leaf returns the cached certificate for name, signing a new one when
// there's none or it's getting old.
func (m *Manager) leaf(name string, ip netip.Addr) (*tls.Certificate, error) {
	now := m.now()
	m.mu.Lock()
	defer m.mu.Unlock()
	if c := m.cache[name]; c != nil && now.Before(c.Leaf.NotAfter.Add(-renewBefore)) {
		return c, nil
	}
	c, err := m.ca.issue(name, ip, now)
	if err != nil {
		return nil, err
	}
	if len(m.cache) >= maxCachedLeaf {
		clear(m.cache) // a wildcard route can have endless names: start over
	}
	m.cache[name] = c
	return c, nil
}

// ---------- your own certificate files ----------

type fileCert struct {
	certFile, keyFile string

	mu      sync.Mutex
	cert    *tls.Certificate
	stamp   string    // sizes and times of the files when read
	checked time.Time // when we last looked for changes
}

func (f *fileCert) load() error {
	c, err := tls.LoadX509KeyPair(f.certFile, f.keyFile)
	if err != nil {
		return fmt.Errorf("https certificate: %w", err)
	}
	f.cert, f.stamp = &c, f.fileStamp()
	return nil
}

func (f *fileCert) fileStamp() string {
	var b bytes.Buffer
	for _, p := range []string{f.certFile, f.keyFile} {
		if st, err := os.Stat(p); err == nil {
			fmt.Fprintf(&b, "%d/%d;", st.Size(), st.ModTime().UnixNano())
		}
	}
	return b.String()
}

// get returns the certificate, reading the files again if they changed
// (checked at most every 30 seconds). If the new files are broken, the old
// certificate stays in use.
func (f *fileCert) get(now time.Time) (*tls.Certificate, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if now.Sub(f.checked) >= 30*time.Second {
		f.checked = now
		if f.fileStamp() != f.stamp {
			if err := f.load(); err != nil { // f.cert is only replaced on success
				slog.Warn("https: the certificate files changed but can't be used: keeping the old one", "error", err)
			} else {
				slog.Info("https: certificate files reloaded", "file", f.certFile)
			}
		}
	}
	return f.cert, nil
}
