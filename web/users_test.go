package web

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"lmon/auth"
)

const testAdmin = "admin@example.com"

func authServer(t *testing.T) (*Server, *auth.Store) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	s, _ := StartTestServer(ctx, t, "")
	store, err := auth.NewStore(filepath.Join(t.TempDir(), "users.json"), testAdmin)
	require.NoError(t, err)
	require.NoError(t, store.Create("viewer@example.com", auth.RoleView))
	s.SetAuth(store)
	return s, store
}

func do(t *testing.T, s *Server, method, path, email string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		require.NoError(t, json.NewEncoder(&buf).Encode(body))
	}
	req := httptest.NewRequest(method, "http://lmon.test"+path, &buf)
	if email != "" {
		req.Header.Set(auth.HeaderEmail, email)
	}
	req.Header.Set("Origin", "http://lmon.test")
	rec := httptest.NewRecorder()
	s.httpServer.Handler.ServeHTTP(rec, req)
	return rec
}

func TestUsersAPI_CRUD(t *testing.T) {
	s, store := authServer(t)

	rec := do(t, s, "POST", "/api/users/new@example.com", testAdmin, map[string]string{"role": "view"})
	assert.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())

	rec = do(t, s, "PUT", "/api/users/new@example.com", testAdmin, map[string]string{"role": "admin"})
	assert.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	role, _ := store.Lookup("new@example.com")
	assert.Equal(t, auth.RoleAdmin, role)

	rec = do(t, s, "GET", "/api/users", testAdmin, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	var got struct {
		Admin string      `json:"admin"`
		Users []auth.User `json:"users"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
	assert.Equal(t, testAdmin, got.Admin)
	assert.Equal(t, []auth.User{
		{Email: "new@example.com", Role: auth.RoleAdmin},
		{Email: "viewer@example.com", Role: auth.RoleView},
	}, got.Users)

	rec = do(t, s, "DELETE", "/api/users/new@example.com", testAdmin, nil)
	assert.Equal(t, http.StatusOK, rec.Code)
	_, ok := store.Lookup("new@example.com")
	assert.False(t, ok)
}

func TestUsersAPI_Errors(t *testing.T) {
	s, _ := authServer(t)
	cases := []struct {
		name, method, path string
		body               any
		want               int
	}{
		{"bad email", "POST", "/api/users/nope", map[string]string{"role": "view"}, 400},
		{"bad role", "POST", "/api/users/a@example.com", map[string]string{"role": "owner"}, 400},
		{"bad json", "POST", "/api/users/a@example.com", "not an object", 400},
		{"exists", "POST", "/api/users/viewer@example.com", map[string]string{"role": "view"}, 409},
		{"not found", "PUT", "/api/users/ghost@example.com", map[string]string{"role": "view"}, 404},
		{"protected", "DELETE", "/api/users/" + testAdmin, nil, 403},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rec := do(t, s, c.method, c.path, testAdmin, c.body)
			assert.Equal(t, c.want, rec.Code, rec.Body.String())
			assert.Contains(t, rec.Body.String(), `"message"`)
		})
	}
}

func TestUsersAPI_ViewerRefused(t *testing.T) {
	s, _ := authServer(t)
	assert.Equal(t, http.StatusForbidden, do(t, s, "GET", "/api/users", "viewer@example.com", nil).Code)
}

func TestUsersAPI_NotFoundWhenLoginsOff(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s, _ := StartTestServer(ctx, t, "")
	rec := do(t, s, "GET", "/api/users", "", nil)
	assert.Equal(t, http.StatusNotFound, rec.Code)
	assert.Contains(t, rec.Body.String(), `"message"`)
}

func TestNotFound_PagesRedirectButAPIsDont(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s, _ := StartTestServer(ctx, t, "")

	rec := do(t, s, "GET", "/no-such-page", "", nil)
	assert.Equal(t, http.StatusFound, rec.Code)
	assert.Equal(t, "/static/404.html", rec.Header().Get("Location"))

	rec = do(t, s, "GET", "/api/no-such-thing", "", nil)
	assert.Equal(t, http.StatusNotFound, rec.Code)
}

func TestRestartButtonsHiddenForViewers(t *testing.T) {
	s, _ := authServer(t)
	const rule = ".restart-docker-btn"
	assert.Contains(t, do(t, s, "GET", "/", "viewer@example.com", nil).Body.String(), rule)
	assert.NotContains(t, do(t, s, "GET", "/", testAdmin, nil).Body.String(), rule)
}

func TestNav_HidesConfigurationForViewers(t *testing.T) {
	s, _ := authServer(t)

	rec := do(t, s, "GET", "/", "viewer@example.com", nil)
	require.Equal(t, http.StatusOK, rec.Code)
	assert.NotContains(t, rec.Body.String(), `href="/config"`)
	assert.Contains(t, rec.Body.String(), "viewer@example.com")

	rec = do(t, s, "GET", "/", testAdmin, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Body.String(), `href="/config"`)

	rec = do(t, s, "GET", "/config", testAdmin, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	body := rec.Body.String()
	assert.Contains(t, body, `id="users-card"`)
	// The file store is loaded: no warning, and the add form is on.
	assert.NotContains(t, body, `id="users-load-error"`)
	assert.NotContains(t, body, `id="users-refresh-error"`)
	assert.Contains(t, body, `id="add-user-fields"`)
	assert.NotRegexp(t, `id="add-user-fields"[^>]* disabled`, body)
}

func TestNav_UnchangedWhenLoginsOff(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s, _ := StartTestServer(ctx, t, "")
	rec := do(t, s, "GET", "/config", "", nil)
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Body.String(), `href="/config"`)
	assert.NotContains(t, rec.Body.String(), `id="users-card"`)
}

func TestFramingRefused(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s, _ := StartTestServer(ctx, t, "")
	rec := do(t, s, "GET", "/config", "", nil) // logins off
	assert.Equal(t, "DENY", rec.Header().Get("X-Frame-Options"))
	assert.Equal(t, "frame-ancestors 'none'", rec.Header().Get("Content-Security-Policy"))

	s2, _ := authServer(t)
	rec = do(t, s2, "GET", "/config", testAdmin, nil)
	assert.Equal(t, "DENY", rec.Header().Get("X-Frame-Options"))
}

func TestWriteUserError_StateStore(t *testing.T) {
	for err, code := range map[error]int{auth.ErrConflict: http.StatusConflict, auth.ErrNotLoaded: http.StatusServiceUnavailable} {
		rec := httptest.NewRecorder()
		writeUserError(rec, err)
		assert.Equal(t, code, rec.Code)
	}
}
