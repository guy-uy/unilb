package proxy

import (
	"net"
	"net/http"
	"net/url"
	"path"
	"strings"
)

// Routing: which group of backends gets a request.
//
// A route matches on the host the visitor typed (photos.home.lan, or a
// wildcard like *.home.lan) and/or a path prefix (/api). When several routes
// match, the most specific one wins, like in nginx:
//
//  1. an exact host beats a wildcard, which beats "any host";
//  2. between wildcards, the longer one (*.photos.home.lan beats *.home.lan);
//  3. then the longer path prefix (/api/v2 beats /api, which beats none).

// match returns the best route for r, or nil if none matches.
func (h *Handler) match(r *http.Request) *Route {
	host := requestHost(r.Host)
	p := mergeSlashes(r.URL.Path)
	var best *Route
	var bestScore [3]int
	for _, rt := range h.routes {
		if !pathMatches(rt.Path, p) {
			continue
		}
		hosts := rt.Hosts
		if len(hosts) == 0 {
			hosts = []string{""}
		}
		for _, pattern := range hosts {
			rank, ok := hostMatches(pattern, host)
			if !ok {
				continue
			}
			score := [3]int{rank, len(pattern), len(rt.Path)}
			if best == nil || less(bestScore, score) {
				best, bestScore = rt, score
			}
		}
	}
	return best
}

// less compares two scores item by item.
func less(a, b [3]int) bool {
	for i := range a {
		if a[i] != b[i] {
			return a[i] < b[i]
		}
	}
	return false
}

// hostMatches reports whether host matches pattern, and how specifically:
// 2 = exact, 1 = wildcard, 0 = any host.
func hostMatches(pattern, host string) (int, bool) {
	switch {
	case pattern == "":
		return 0, true
	case pattern == host:
		return 2, true
	case strings.HasPrefix(pattern, "*."):
		// *.home.lan matches photos.home.lan and a.b.home.lan, not home.lan.
		return 1, strings.HasSuffix(host, pattern[1:])
	default:
		return 0, false
	}
}

// pathMatches reports whether p is under prefix: /api matches /api and
// /api/users, never /apix.
//
// It errs on the side of matching, because a route's password or allow
// list must hold however the backend reads the path: case is ignored
// (Windows and macOS servers serve /ADMIN as /admin), and ";" ends the
// prefix too (Java servers read /admin;x/ as /admin/).
func pathMatches(prefix, p string) bool {
	if prefix == "" {
		return true
	}
	rest, ok := cutPrefixFold(p, prefix)
	return ok && (rest == "" || rest[0] == '/' || rest[0] == ';')
}

// cutPrefixFold is strings.CutPrefix, ignoring upper and lower case.
func cutPrefixFold(s, prefix string) (string, bool) {
	if len(s) < len(prefix) || !strings.EqualFold(s[:len(prefix)], prefix) {
		return s, false
	}
	return s[len(prefix):], true
}

// requestHost turns "Photos.Home.Lan.:8080" into "photos.home.lan".
func requestHost(h string) string {
	if host, _, err := net.SplitHostPort(h); err == nil {
		h = host
	}
	return strings.TrimSuffix(strings.ToLower(h), ".")
}

// mergeSlashes turns "//api///users" into "/api/users" for matching, so
// doubled slashes can't dodge a route that a backend would serve anyway.
func mergeSlashes(p string) string {
	for strings.Contains(p, "//") {
		p = strings.ReplaceAll(p, "//", "/")
	}
	return p
}

// hasDotSegment reports whether a path contains "." or ".." as a segment
// (after decoding, so %2e%2e counts too).
func hasDotSegment(p string) bool {
	for seg := range strings.SplitSeq(p, "/") {
		if seg == "." || seg == ".." {
			return true
		}
	}
	return false
}

// refuseDotSegments answers a request whose path has "/./" or "/../":
// browsers never send those (they resolve them first), so it's a script or
// an attack. A GET or HEAD is redirected to the clean path, anything else
// gets a 400.
func refuseDotSegments(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "bad request: the path contains . or .. segments", http.StatusBadRequest)
		return
	}
	clean := path.Clean("/" + r.URL.Path)
	if strings.HasSuffix(r.URL.Path, "/") && clean != "/" {
		clean += "/"
	}
	u := url.URL{Path: clean, RawQuery: r.URL.RawQuery}
	http.Redirect(w, r, u.String(), http.StatusMovedPermanently)
}

// stripPrefix removes a route's path prefix before forwarding:
// /api/users -> /users, /api -> /.
func stripPrefix(u *url.URL, prefix string) {
	if prefix == "" {
		return
	}
	p, _ := cutPrefixFold(mergeSlashes(u.Path), prefix)
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	u.Path = p
	// The encoded form, if the client sent one (like %2F in a file name):
	// strip it the same way. If it no longer matches Path, Go ignores it
	// and encodes Path itself, so this can't smuggle anything.
	if raw, ok := cutPrefixFold(u.RawPath, prefix); ok && (raw == "" || raw[0] == '/') {
		u.RawPath = raw
	} else {
		u.RawPath = ""
	}
}
