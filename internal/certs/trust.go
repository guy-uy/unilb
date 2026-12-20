package certs

import (
	"html/template"
	"net/http"
	"strings"
)

// Paths of the "trust this CA" page and file. They are served on plain
// HTTP (a device can't use HTTPS until it trusts the CA), on every name.
const (
	TrustPath     = "/unilb-ca"
	TrustCertPath = "/unilb-ca.crt"
)

// Trust serves the CA page and file, and passes everything else to next.
func (a *Authority) Trust(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case TrustCertPath:
			// This type makes phones offer to install it.
			w.Header().Set("Content-Type", "application/x-x509-ca-cert")
			w.Header().Set("Content-Disposition", `attachment; filename="`+CertFile+`"`)
			_, _ = w.Write(a.certPEM)
		case TrustPath:
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'")
			_ = trustPage.Execute(w, map[string]string{
				"Name":        a.Cert.Subject.CommonName,
				"Fingerprint": a.Fingerprint(),
				"Short":       a.ShortFingerprint(),
			})
		default:
			next.ServeHTTP(w, r)
		}
	})
}

// ShortFingerprint is the start of the fingerprint, easy to compare by eye.
func (a *Authority) ShortFingerprint() string {
	return strings.ReplaceAll(a.Fingerprint()[:23], ":", " ")
}

var trustPage = template.Must(template.New("trust").Parse(`<!DOCTYPE html>
<html lang="en"><head><meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>Trust UniLB on this device</title>
<style>
body { font: 16px/1.5 system-ui, sans-serif; max-width: 40rem; margin: 0 auto; padding: 1.5rem; color: #1f2328; background: #fafaf7; }
h1 { font-size: 1.4rem; } h2 { font-size: 1.05rem; margin: 1.4rem 0 .3rem; }
a.button { display: inline-block; background: #2563eb; color: #fff; padding: .7rem 1.1rem; border-radius: .5rem; text-decoration: none; font-weight: 600; }
code { background: #ecece6; padding: .1rem .3rem; border-radius: .25rem; font-size: .9em; word-break: break-all; }
details { background: #fff; border: 1px solid #e3e3dc; border-radius: .5rem; padding: .5rem .9rem; margin: .5rem 0; }
summary { cursor: pointer; font-weight: 600; } ol { padding-left: 1.2rem; margin: .4rem 0; }
.note { color: #57606a; font-size: .92rem; }
@media (prefers-color-scheme: dark) { body { background: #16171a; color: #e6e6e3; } details { background: #1e2024; border-color: #33363c; } code { background: #2a2d33; } .note { color: #a0a4ab; } }
</style></head><body>
<h1>Trust UniLB on this device</h1>
<p>Your apps here use HTTPS with certificates from <b>{{.Name}}</b>, a small
certificate authority that lives on your UniLB machine. Install its
certificate once on each device and the browser warnings go away.</p>
<p><a class="button" href="/unilb-ca.crt">Download the certificate</a></p>
<p class="note">Before you trust it, check that this fingerprint starts the
same as the one UniLB printed when it started: <b>{{.Short}}</b>.<br>
Full SHA-256: <code>{{.Fingerprint}}</code></p>

<details><summary>iPhone and iPad</summary><ol>
<li>Open this page in <b>Safari</b> and tap the button. Allow the download.</li>
<li>Settings, <b>Profile Downloaded</b>, Install.</li>
<li>Settings, General, About, <b>Certificate Trust Settings</b>: turn on full trust for {{.Name}}.</li>
</ol></details>
<details><summary>Android</summary><ol>
<li>Tap the button to download the file.</li>
<li>Settings, Security (or Security &amp; privacy), Encryption &amp; credentials, <b>Install a certificate</b>, <b>CA certificate</b>, and pick the file.</li>
</ol><p class="note">Browsers then trust it. Some other apps only trust built-in authorities.</p></details>
<details><summary>Windows</summary><ol>
<li>Download the file and double-click it, then <b>Install Certificate</b>.</li>
<li>Current User, <b>Place all certificates in the following store</b>, Browse, <b>Trusted Root Certification Authorities</b>, Finish.</li>
</ol><p class="note">Or in PowerShell: <code>Import-Certificate -FilePath unilb-ca.crt -CertStoreLocation Cert:\CurrentUser\Root</code></p></details>
<details><summary>Mac</summary><ol>
<li>Download the file and double-click it: Keychain Access adds it to your login keychain.</li>
<li>Double-click {{.Name}} there, open <b>Trust</b>, and set it to <b>Always Trust</b>.</li>
</ol></details>
<details><summary>Linux</summary><ol>
<li>Debian, Ubuntu, Raspberry Pi OS: <code>sudo cp unilb-ca.crt /usr/local/share/ca-certificates/ &amp;&amp; sudo update-ca-certificates</code></li>
<li>Fedora: <code>sudo cp unilb-ca.crt /etc/pki/ca-trust/source/anchors/ &amp;&amp; sudo update-ca-trust</code></li>
</ol></details>
<details><summary>Firefox (any computer)</summary><ol>
<li>Settings, Privacy &amp; Security, Certificates, <b>View Certificates</b>, Authorities, <b>Import</b>, and pick the file. Tick "Trust this CA to identify websites".</li>
</ol></details>

<p class="note">Only install it on your own devices. To stop trusting it,
remove "{{.Name}}" from the same place.</p>
</body></html>
`))
