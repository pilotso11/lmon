package auth

import (
	"context"
	"encoding/json"
	"fmt"
	"html"
	"net"
	"net/http"
	"net/url"
	"strings"
)

// HeaderEmail is set by oauth2-proxy through Traefik forwardAuth. lmon trusts
// it only when logins are enforced, and the deployment must make sure only
// the proxy can reach lmon.
const HeaderEmail = "X-Auth-Request-Email"

// Class is how much access a route needs.
type Class int

const (
	ClassPublic Class = iota // no login: probes
	ClassView                // any listed user
	ClassAdmin               // admins only
)

var viewPaths = map[string]bool{
	"/":            true,
	"/favicon.ico": true,
	"/index.html":  true,
	"/mobile":      true,
	"/history":     true,
	"/metrics":     true,
	"/api/items":   true,
	"/api/history": true,
	"/api/summary": true,
}

// Classify returns the access a request needs. Anything not listed as public
// or view is admin-only, so a new route stays closed until it is classified.
func Classify(r *http.Request) Class {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return ClassAdmin
	}
	p := r.URL.Path
	switch {
	case p == "/healthz":
		return ClassPublic
	case viewPaths[p], strings.HasPrefix(p, "/static/"), strings.HasPrefix(p, "/api/items/"):
		return ClassView
	default:
		return ClassAdmin
	}
}

type ctxKey struct{}

// UserFromContext returns the signed-in user that Middleware stored.
func UserFromContext(ctx context.Context) (User, bool) {
	u, ok := ctx.Value(ctxKey{}).(User)
	return u, ok
}

// Middleware enforces the role table and, for changes, a same-host Origin.
func Middleware(store *Store) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			class := Classify(r)
			if class == ClassPublic {
				next.ServeHTTP(w, r)
				return
			}
			// Pages and API responses carry the signed-in email and admin-only
			// data, so shared caches must not keep them. Static assets are the
			// same for everyone and stay cacheable.
			if !strings.HasPrefix(r.URL.Path, "/static/") && r.URL.Path != "/favicon.ico" {
				w.Header().Set("Cache-Control", "no-store")
			}

			// Exactly one value, with no comma: a proxy that appends rather than
			// replaces would otherwise let a client-sent value win.
			email := ""
			if vals := r.Header.Values(HeaderEmail); len(vals) == 1 && !strings.Contains(vals[0], ",") {
				email = NormalizeEmail(vals[0])
			}
			if email == "" {
				deny(w, r, http.StatusUnauthorized, "Not signed in.")
				return
			}
			role, ok := store.Lookup(email)
			if !ok {
				deny(w, r, http.StatusForbidden, fmt.Sprintf("%s does not have access to lmon.", email))
				return
			}
			if class == ClassAdmin && role != RoleAdmin {
				deny(w, r, http.StatusForbidden, fmt.Sprintf("%s can view lmon but not change it.", email))
				return
			}
			if r.Method != http.MethodGet && r.Method != http.MethodHead && !sameOrigin(r) {
				deny(w, r, http.StatusForbidden, "Cross-site request refused.")
				return
			}
			ctx := context.WithValue(r.Context(), ctxKey{}, User{Email: email, Role: role})
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

// sameOrigin reports whether the request came from a page on the same host.
// The SSO cookie is shared across sibling subdomains, so without this a page
// on another subdomain could make changes with an admin's session.
func sameOrigin(r *http.Request) bool {
	src := r.Header.Get("Origin")
	if src == "" {
		src = r.Header.Get("Referer")
	}
	if src == "" {
		return false
	}
	u, err := url.Parse(src)
	if err != nil || u.Host == "" {
		return false
	}
	return strings.EqualFold(hostPort(u.Host, u.Scheme), hostPort(r.Host, requestScheme(r)))
}

// hostPort drops the scheme's default port, so "lmon:443" over https equals "lmon".
func hostPort(host, scheme string) string {
	if h, port, err := net.SplitHostPort(host); err == nil &&
		((scheme == "https" && port == "443") || (scheme == "http" && port == "80")) {
		return h
	}
	return host
}

// requestScheme is the scheme the browser used. Behind Traefik the request to
// lmon is plain http, so trust X-Forwarded-Proto when it is set.
func requestScheme(r *http.Request) string {
	if p := r.Header.Get("X-Forwarded-Proto"); p != "" {
		// Chained proxies append; the first entry is the browser's.
		first, _, _ := strings.Cut(p, ",")
		return strings.TrimSpace(first)
	}
	if r.TLS != nil {
		return "https"
	}
	return "http"
}

// WriteJSONError writes {"message": msg}, the shape the UI's fetchJson reads.
func WriteJSONError(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]string{"message": msg})
}

// deny writes JSON for API calls and a small HTML page for browsers.
func deny(w http.ResponseWriter, r *http.Request, code int, msg string) {
	if strings.HasPrefix(r.URL.Path, "/api/") || r.URL.Path == "/metrics" {
		WriteJSONError(w, code, msg)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(code)
	_, _ = fmt.Fprintf(w, `<!doctype html><html><head><title>lmon: %d</title></head><body><h1>%d %s</h1><p>%s</p></body></html>`,
		code, code, http.StatusText(code), html.EscapeString(msg))
}
