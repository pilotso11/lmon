package auth

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestClassify(t *testing.T) {
	cases := []struct {
		method, path string
		want         Class
	}{
		{"GET", "/healthz", ClassPublic},
		{"GET", "/", ClassView},
		{"GET", "/index.html", ClassView},
		{"GET", "/mobile", ClassView},
		{"GET", "/favicon.ico", ClassView},
		{"GET", "/history", ClassView},
		{"GET", "/metrics", ClassView},
		{"GET", "/static/js/utils.js", ClassView},
		{"HEAD", "/static/404.html", ClassView},
		{"GET", "/api/items", ClassView},
		{"GET", "/api/items/disk/root", ClassView},
		{"GET", "/api/history", ClassView},
		{"GET", "/api/summary", ClassView},
		{"GET", "/config", ClassAdmin},
		{"GET", "/api/config", ClassAdmin},
		{"GET", "/api/users", ClassAdmin},
		{"POST", "/api/items", ClassAdmin},
		{"POST", "/testhook", ClassAdmin},
		{"DELETE", "/api/config/disk/x", ClassAdmin},
		{"GET", "/something-new", ClassAdmin},
		{"POST", "/healthz", ClassAdmin},
	}
	for _, c := range cases {
		t.Run(c.method+" "+c.path, func(t *testing.T) {
			assert.Equal(t, c.want, Classify(httptest.NewRequest(c.method, c.path, nil)))
		})
	}
}

func middlewareStore(t *testing.T) *Store {
	t.Helper()
	s, err := NewStore(filepath.Join(t.TempDir(), "users.json"), "admin@example.com")
	require.NoError(t, err)
	require.NoError(t, s.Create("viewer@example.com", RoleView))
	require.NoError(t, s.Create("boss@example.com", RoleAdmin))
	return s
}

// serve runs one request through the middleware. The wrapped handler writes
// the signed-in email so tests can check the context.
func serve(t *testing.T, s *Store, method, path, email string, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u, _ := UserFromContext(r.Context())
		_, _ = w.Write([]byte("ok " + u.Email + " " + string(u.Role)))
	})
	req := httptest.NewRequest(method, "http://lmon.example.com"+path, nil)
	if email != "" {
		req.Header.Set(HeaderEmail, email)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	Middleware(s)(next).ServeHTTP(rec, req)
	return rec
}

func TestMiddleware_RoleTable(t *testing.T) {
	s := middlewareStore(t)
	sameOrigin := map[string]string{"Origin": "http://lmon.example.com"}
	cases := []struct {
		name, method, path, email string
		want                      int
	}{
		{"probe without header", "GET", "/healthz", "", 200},
		{"view page without header", "GET", "/", "", 401},
		{"view page, not listed", "GET", "/", "stranger@example.com", 403},
		{"view page, viewer", "GET", "/", "viewer@example.com", 200},
		{"view page, admin", "GET", "/", "boss@example.com", 200},
		{"settings without header", "GET", "/config", "", 401},
		{"settings, not listed", "GET", "/config", "stranger@example.com", 403},
		{"settings, viewer", "GET", "/config", "viewer@example.com", 403},
		{"settings, file admin", "GET", "/config", "boss@example.com", 200},
		{"settings, env admin any case", "GET", "/config", "Admin@Example.com", 200},
		{"change, viewer", "POST", "/api/config/webhook", "viewer@example.com", 403},
		{"change, admin", "POST", "/api/config/webhook", "boss@example.com", 200},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rec := serve(t, s, c.method, c.path, c.email, sameOrigin)
			assert.Equal(t, c.want, rec.Code, rec.Body.String())
		})
	}
}

func TestMiddleware_PutsUserOnContext(t *testing.T) {
	rec := serve(t, middlewareStore(t), "GET", "/", " Viewer@Example.com", nil)
	require.Equal(t, 200, rec.Code)
	assert.Equal(t, "ok viewer@example.com view", rec.Body.String())
}

func TestMiddleware_DenyFormat(t *testing.T) {
	s := middlewareStore(t)

	rec := serve(t, s, "GET", "/api/config", "viewer@example.com", nil)
	assert.Equal(t, 403, rec.Code)
	assert.Equal(t, "application/json", rec.Header().Get("Content-Type"))
	assert.Contains(t, rec.Body.String(), `"message"`)

	rec = serve(t, s, "GET", "/metrics", "", nil)
	assert.Equal(t, 401, rec.Code)
	assert.Equal(t, "application/json", rec.Header().Get("Content-Type"))

	rec = serve(t, s, "GET", "/config", "viewer@example.com", nil)
	assert.Equal(t, 403, rec.Code)
	assert.True(t, strings.HasPrefix(rec.Header().Get("Content-Type"), "text/html"))
	assert.Contains(t, rec.Body.String(), "viewer@example.com")
}

func TestMiddleware_OriginCheck(t *testing.T) {
	s := middlewareStore(t)
	cases := []struct {
		name    string
		headers map[string]string
		want    int
	}{
		{"same origin", map[string]string{"Origin": "http://lmon.example.com"}, 200},
		{"same host via referer", map[string]string{"Referer": "https://lmon.example.com/config"}, 200},
		{"other subdomain", map[string]string{"Origin": "https://evil.example.com"}, 403},
		{"other subdomain via referer", map[string]string{"Referer": "https://evil.example.com/x"}, 403},
		{"origin null", map[string]string{"Origin": "null"}, 403},
		{"explicit default port behind TLS proxy", map[string]string{"Origin": "https://lmon.example.com:443", "X-Forwarded-Proto": "https"}, 200},
		{"different port", map[string]string{"Origin": "http://lmon.example.com:8443"}, 403},
		{"proxy list in forwarded proto", map[string]string{"Origin": "https://lmon.example.com:443", "X-Forwarded-Proto": "https, http"}, 200},
		{"no origin or referer", nil, 403},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rec := serve(t, s, "DELETE", "/api/config/disk/x", "boss@example.com", c.headers)
			assert.Equal(t, c.want, rec.Code, rec.Body.String())
		})
	}
	// GET needs no Origin.
	assert.Equal(t, 200, serve(t, s, "GET", "/config", "boss@example.com", nil).Code)
}

func TestMiddleware_RepeatedIdentityHeaderIsRefused(t *testing.T) {
	s := middlewareStore(t)
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok")) })
	req := httptest.NewRequest("GET", "http://lmon.example.com/config", nil)
	req.Header.Add(HeaderEmail, "boss@example.com")
	req.Header.Add(HeaderEmail, "viewer@example.com")
	rec := httptest.NewRecorder()
	Middleware(s)(next).ServeHTTP(rec, req)
	assert.Equal(t, http.StatusUnauthorized, rec.Code)
}

func TestMiddleware_CommaJoinedIdentityIsRefused(t *testing.T) {
	rec := serve(t, middlewareStore(t), "GET", "/config", "viewer@example.com, boss@example.com", nil)
	assert.Equal(t, http.StatusUnauthorized, rec.Code)
}

func TestMiddleware_NoStoreExceptStatic(t *testing.T) {
	s := middlewareStore(t)
	for _, path := range []string{"/", "/config", "/api/items"} {
		assert.Equal(t, "no-store", serve(t, s, "GET", path, "boss@example.com", nil).Header().Get("Cache-Control"), path)
	}
	assert.Empty(t, serve(t, s, "GET", "/static/js/utils.js", "boss@example.com", nil).Header().Get("Cache-Control"))
}
