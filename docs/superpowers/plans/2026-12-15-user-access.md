# lmon User Access Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** When `LMON_ADMIN_EMAIL` is set, lmon checks every web request against an admin email plus a file of `view`/`admin` users, and admins manage those users from the settings page.

**Architecture:** A new `auth` package holds the user store (a JSON file, in memory behind a mutex) and an `http.Handler` middleware that reads `X-Auth-Request-Email`, classifies the route, checks the role and checks `Origin` on changes. `web.Server` gets `SetAuth(*auth.Store)`, which wraps its router with the middleware, adds a users API, and passes the user to templates. `main.go` builds the store from env vars.

**Tech Stack:** Go standard library (`net/http`, `encoding/json`, `net/mail`), testify, go-rod for UI tests.

**Spec:** `docs/superpowers/specs/2026-12-15-user-access-design.md`

## Global Constraints

- Logins are enforced only when `LMON_ADMIN_EMAIL` is set; unset means today's behaviour exactly. Every existing test must pass unchanged.
- Users file path: `LMON_USERS_FILE`, default `/var/lib/lmon/users.json`, format `{"users":[{"email":"...","role":"view"}]}`, mode 0600, written by temp file + rename.
- Identity header: `X-Auth-Request-Email`. Emails trimmed and lower-cased.
- Roles: `view`, `admin`. The env-var admin is always admin, not stored in the file, and cannot be edited or deleted.
- Unclassified routes are admin-only.
- Run tests with `CGO_ENABLED=0 go test -race ./...`. Use testify; rod tests must not use `Must*` helpers.
- No new module dependencies.
- Commits end with `Co-Authored-By: Claude Opus 5.5 <noreply@anthropic.com>`.

## File Structure

- Create `auth/store.go`: `Role`, `User`, errors, `Store` (load, persist, CRUD, lookup).
- Create `auth/store_test.go`.
- Create `auth/middleware.go`: `Class`, `Classify`, `Middleware`, `UserFromContext`, deny responses, Origin check.
- Create `auth/middleware_test.go`.
- Modify `web/server.go`: `LoggingHandler` takes `http.Handler`; `Server.auth` field; `SetAuth`; register users routes; add user data to the template map.
- Modify `web/aggregator.go`, `web/history.go`: add user data to their template maps.
- Create `web/users.go`: users API handlers and `pageAuthData`.
- Create `web/users_test.go`.
- Modify `web/templates/nav.html`: hide Configuration for non-admins, show signed-in user.
- Create `web/templates/config-users.html`; modify `web/templates/config.html` to include it.
- Create `web/static/js/users.js`.
- Create `uitest/users_test.go`.
- Modify `main.go`: `setupAuth`.
- Modify `README.md`, `CLAUDE.md`: document the env vars and the deployment rule.

---

### Task 1: User store

**Files:**
- Create: `auth/store.go`
- Test: `auth/store_test.go`

**Interfaces:**
- Produces:
  - `type Role string`; `const RoleView Role = "view"`, `RoleAdmin Role = "admin"`
  - `type User struct { Email string \`json:"email"\`; Role Role \`json:"role"\` }`
  - Errors: `ErrInvalidEmail`, `ErrInvalidRole`, `ErrExists`, `ErrNotFound`, `ErrProtected`
  - `func NormalizeEmail(s string) string`
  - `func NewStore(path, adminEmail string) (*Store, error)`
  - `func (s *Store) AdminEmail() string`
  - `func (s *Store) List() []User` (sorted, excludes the env-var admin)
  - `func (s *Store) Lookup(email string) (Role, bool)` (includes the env-var admin)
  - `func (s *Store) Create(email string, role Role) error`
  - `func (s *Store) Update(email string, role Role) error`
  - `func (s *Store) Delete(email string) error`

- [ ] **Step 1: Write the failing tests**

```go
package auth

import (
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const admin = "admin@example.com"

func newTestStore(t *testing.T) (*Store, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "users.json")
	s, err := NewStore(path, admin)
	require.NoError(t, err)
	return s, path
}

func TestNewStore_MissingFileMeansNoUsers(t *testing.T) {
	s, _ := newTestStore(t)
	assert.Empty(t, s.List())
	role, ok := s.Lookup("ADMIN@example.com ")
	assert.True(t, ok)
	assert.Equal(t, RoleAdmin, role)
}

func TestNewStore_RejectsBadAdminEmail(t *testing.T) {
	_, err := NewStore(filepath.Join(t.TempDir(), "users.json"), "not-an-email")
	assert.ErrorIs(t, err, ErrInvalidEmail)
}

func TestNewStore_BadFileFails(t *testing.T) {
	cases := map[string]string{
		"not json":     "{",
		"bad role":     `{"users":[{"email":"a@example.com","role":"owner"}]}`,
		"bad email":    `{"users":[{"email":"nope","role":"view"}]}`,
		"duplicate":    `{"users":[{"email":"a@example.com","role":"view"},{"email":"A@example.com","role":"admin"}]}`,
		"lists admin":  `{"users":[{"email":"admin@example.com","role":"view"}]}`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "users.json")
			require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
			_, err := NewStore(path, admin)
			assert.Error(t, err)
		})
	}
}

func TestStore_CRUDPersists(t *testing.T) {
	s, path := newTestStore(t)

	require.NoError(t, s.Create(" Viewer@Example.com", RoleView))
	require.NoError(t, s.Create("boss@example.com", RoleAdmin))
	assert.ErrorIs(t, s.Create("viewer@example.com", RoleAdmin), ErrExists)

	require.NoError(t, s.Update("viewer@example.com", RoleAdmin))
	assert.ErrorIs(t, s.Update("ghost@example.com", RoleView), ErrNotFound)

	require.NoError(t, s.Delete("boss@example.com"))
	assert.ErrorIs(t, s.Delete("boss@example.com"), ErrNotFound)

	assert.Equal(t, []User{{Email: "viewer@example.com", Role: RoleAdmin}}, s.List())

	// A new store reads the same file back.
	s2, err := NewStore(path, admin)
	require.NoError(t, err)
	assert.Equal(t, s.List(), s2.List())

	info, err := os.Stat(path)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())

	entries, err := os.ReadDir(filepath.Dir(path))
	require.NoError(t, err)
	assert.Len(t, entries, 1, "no temp files left behind")
}

func TestStore_Validation(t *testing.T) {
	s, _ := newTestStore(t)
	assert.ErrorIs(t, s.Create("nope", RoleView), ErrInvalidEmail)
	assert.ErrorIs(t, s.Create("Name <a@example.com>", RoleView), ErrInvalidEmail)
	assert.ErrorIs(t, s.Create("a@example.com", Role("owner")), ErrInvalidRole)
	assert.ErrorIs(t, s.Create(admin, RoleView), ErrProtected)
	assert.ErrorIs(t, s.Update(admin, RoleView), ErrProtected)
	assert.ErrorIs(t, s.Delete(admin), ErrProtected)
}

func TestStore_LookupUnknown(t *testing.T) {
	s, _ := newTestStore(t)
	_, ok := s.Lookup("someone@example.com")
	assert.False(t, ok)
	_, ok = s.Lookup("")
	assert.False(t, ok)
}

func TestStore_CreatesMissingDirectory(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", "users.json")
	s, err := NewStore(path, admin)
	require.NoError(t, err)
	require.NoError(t, s.Create("a@example.com", RoleView))
	_, err = os.Stat(path)
	assert.NoError(t, err)
}

func TestStore_Concurrent(t *testing.T) {
	s, _ := newTestStore(t)
	var wg sync.WaitGroup
	for i := range 20 {
		wg.Add(2)
		go func() {
			defer wg.Done()
			_ = s.Create(string(rune('a'+i))+"@example.com", RoleView)
		}()
		go func() {
			defer wg.Done()
			_ = s.List()
			_, _ = s.Lookup("a@example.com")
		}()
	}
	wg.Wait()
	assert.Len(t, s.List(), 20)
}
```

- [ ] **Step 2: Run the tests to verify they fail**

Run: `CGO_ENABLED=0 go test -race ./auth/`
Expected: FAIL to compile, `undefined: NewStore`.

- [ ] **Step 3: Implement the store**

```go
// Package auth decides who may use lmon's web UI. Identity comes from the
// X-Auth-Request-Email header that oauth2-proxy sets; users and their roles
// live in a JSON file next to an admin email from the environment.
package auth

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/mail"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
)

// Role is what a user may do: view the dashboards, or also change settings.
type Role string

const (
	RoleView  Role = "view"
	RoleAdmin Role = "admin"
)

// Valid reports whether r is a known role.
func (r Role) Valid() bool { return r == RoleView || r == RoleAdmin }

// User is one entry in the users file.
type User struct {
	Email string `json:"email"`
	Role  Role   `json:"role"`
}

var (
	ErrInvalidEmail = errors.New("invalid email")
	ErrInvalidRole  = errors.New("invalid role")
	ErrExists       = errors.New("user already exists")
	ErrNotFound     = errors.New("user not found")
	ErrProtected    = errors.New("the admin from LMON_ADMIN_EMAIL cannot be changed")
)

type usersFile struct {
	Users []User `json:"users"`
}

// Store holds the users file in memory. Every change is written back to disk
// before it is visible, so the file and memory never disagree.
type Store struct {
	mu    sync.RWMutex
	path  string
	admin string
	users map[string]Role
}

// NormalizeEmail trims and lower-cases an email so lookups ignore case.
func NormalizeEmail(s string) string { return strings.ToLower(strings.TrimSpace(s)) }

// validEmail accepts a bare address only (no display name).
func validEmail(email string) bool {
	addr, err := mail.ParseAddress(email)
	return err == nil && addr.Address == email
}

// NewStore loads the users file at path. A missing file means no users. A file
// that can't be read or holds an invalid entry is an error, so lmon fails at
// startup instead of running with nobody allowed in.
func NewStore(path, adminEmail string) (*Store, error) {
	admin := NormalizeEmail(adminEmail)
	if !validEmail(admin) {
		return nil, fmt.Errorf("LMON_ADMIN_EMAIL %q: %w", adminEmail, ErrInvalidEmail)
	}
	s := &Store{path: path, admin: admin, users: map[string]Role{}}

	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read users file: %w", err)
	}
	var f usersFile
	if err := json.Unmarshal(data, &f); err != nil {
		return nil, fmt.Errorf("parse users file %s: %w", path, err)
	}
	for _, u := range f.Users {
		email := NormalizeEmail(u.Email)
		switch {
		case !validEmail(email):
			return nil, fmt.Errorf("users file %s: %q: %w", path, u.Email, ErrInvalidEmail)
		case !u.Role.Valid():
			return nil, fmt.Errorf("users file %s: %q role %q: %w", path, u.Email, u.Role, ErrInvalidRole)
		case email == admin:
			return nil, fmt.Errorf("users file %s: %q: %w", path, u.Email, ErrProtected)
		}
		if _, dup := s.users[email]; dup {
			return nil, fmt.Errorf("users file %s: %q: %w", path, u.Email, ErrExists)
		}
		s.users[email] = u.Role
	}
	return s, nil
}

// AdminEmail returns the env-var admin, normalized.
func (s *Store) AdminEmail() string { return s.admin }

// List returns the users from the file, sorted by email. It does not include
// the env-var admin.
func (s *Store) List() []User {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]User, 0, len(s.users))
	for email, role := range s.users {
		out = append(out, User{Email: email, Role: role})
	}
	slices.SortFunc(out, func(a, b User) int { return strings.Compare(a.Email, b.Email) })
	return out
}

// Lookup returns the role for email, including the env-var admin.
func (s *Store) Lookup(email string) (Role, bool) {
	email = NormalizeEmail(email)
	if email == "" {
		return "", false
	}
	if email == s.admin {
		return RoleAdmin, true
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	role, ok := s.users[email]
	return role, ok
}

// Create adds a user.
func (s *Store) Create(email string, role Role) error {
	return s.change(email, role, func(exists bool) error {
		if exists {
			return ErrExists
		}
		return nil
	})
}

// Update changes an existing user's role.
func (s *Store) Update(email string, role Role) error {
	return s.change(email, role, func(exists bool) error {
		if !exists {
			return ErrNotFound
		}
		return nil
	})
}

// Delete removes a user.
func (s *Store) Delete(email string) error {
	email = NormalizeEmail(email)
	if email == s.admin {
		return ErrProtected
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	role, ok := s.users[email]
	if !ok {
		return ErrNotFound
	}
	delete(s.users, email)
	if err := s.saveLocked(); err != nil {
		s.users[email] = role
		return err
	}
	return nil
}

// change validates and applies a create or update. check decides, from
// whether the user exists, if the change is allowed.
func (s *Store) change(email string, role Role, check func(exists bool) error) error {
	email = NormalizeEmail(email)
	switch {
	case email == s.admin:
		return ErrProtected
	case !validEmail(email):
		return ErrInvalidEmail
	case !role.Valid():
		return ErrInvalidRole
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	old, exists := s.users[email]
	if err := check(exists); err != nil {
		return err
	}
	s.users[email] = role
	if err := s.saveLocked(); err != nil {
		if exists {
			s.users[email] = old
		} else {
			delete(s.users, email)
		}
		return err
	}
	return nil
}

// saveLocked writes the users file through a temp file and a rename, so a
// crash never leaves a partial file. The caller holds s.mu.
func (s *Store) saveLocked() error {
	f := usersFile{Users: make([]User, 0, len(s.users))}
	for email, role := range s.users {
		f.Users = append(f.Users, User{Email: email, Role: role})
	}
	slices.SortFunc(f.Users, func(a, b User) int { return strings.Compare(a.Email, b.Email) })
	data, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return err
	}

	dir := filepath.Dir(s.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create users dir: %w", err)
	}
	tmp, err := os.CreateTemp(dir, ".users-*.json")
	if err != nil {
		return fmt.Errorf("write users file: %w", err)
	}
	defer os.Remove(tmp.Name()) // no-op after a successful rename
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return fmt.Errorf("write users file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return fmt.Errorf("write users file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("write users file: %w", err)
	}
	if err := os.Rename(tmp.Name(), s.path); err != nil {
		return fmt.Errorf("write users file: %w", err)
	}
	return nil
}
```

`os.CreateTemp` creates the file with mode 0600, so the renamed file keeps it.

- [ ] **Step 4: Run the tests to verify they pass**

Run: `CGO_ENABLED=0 go test -race ./auth/`
Expected: `ok  lmon/auth`

- [ ] **Step 5: Commit**

```bash
git add auth/store.go auth/store_test.go
git commit -m "feat(auth): add a file-backed user store with view and admin roles"
```

---

### Task 2: Middleware

**Files:**
- Create: `auth/middleware.go`
- Test: `auth/middleware_test.go`

**Interfaces:**
- Consumes: `*Store`, `Store.Lookup`, `Role`, `User`, `NormalizeEmail` from Task 1.
- Produces:
  - `const HeaderEmail = "X-Auth-Request-Email"`
  - `type Class int`; `ClassPublic`, `ClassView`, `ClassAdmin`
  - `func Classify(r *http.Request) Class`
  - `func Middleware(store *Store) func(http.Handler) http.Handler`
  - `func UserFromContext(ctx context.Context) (User, bool)`

- [ ] **Step 1: Write the failing tests**

```go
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
```

- [ ] **Step 2: Run the tests to verify they fail**

Run: `CGO_ENABLED=0 go test -race ./auth/`
Expected: FAIL to compile, `undefined: Classify`.

- [ ] **Step 3: Implement the middleware**

```go
package auth

import (
	"context"
	"encoding/json"
	"fmt"
	"html"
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
			email := NormalizeEmail(r.Header.Get(HeaderEmail))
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
	return strings.EqualFold(u.Host, r.Host)
}

// deny writes JSON for API calls and a small HTML page for browsers.
func deny(w http.ResponseWriter, r *http.Request, code int, msg string) {
	if strings.HasPrefix(r.URL.Path, "/api/") {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(map[string]string{"message": msg})
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(code)
	_, _ = fmt.Fprintf(w, `<!doctype html><html><head><title>lmon: %d</title></head><body><h1>%d %s</h1><p>%s</p></body></html>`,
		code, code, http.StatusText(code), html.EscapeString(msg))
}
```

- [ ] **Step 4: Run the tests to verify they pass**

Run: `CGO_ENABLED=0 go test -race ./auth/`
Expected: `ok  lmon/auth`

- [ ] **Step 5: Commit**

```bash
git add auth/middleware.go auth/middleware_test.go
git commit -m "feat(auth): add the route-class middleware with an Origin check"
```

---

### Task 3: Server wiring and the users API

**Files:**
- Modify: `web/server.go` (`Server` struct ~line 119, `LoggingHandler` line 196, `setupRoutes` line 342, template data map ~line 596)
- Modify: `web/aggregator.go` (data map ~line 64), `web/history.go` (data map ~line 130)
- Create: `web/users.go`
- Test: `web/users_test.go`

**Interfaces:**
- Consumes: `auth.Store`, `auth.Middleware`, `auth.UserFromContext`, `auth.Role`, `auth.User`, the `auth.Err*` errors.
- Produces:
  - `func (s *Server) SetAuth(store *auth.Store)` (call before `Start`)
  - `func (s *Server) pageAuthData(r *http.Request) map[string]any` returning keys `AuthEnabled` (bool), `User` (`*auth.User`, nil when logins are off), `IsAdmin` (bool, true when logins are off), `AdminEmail` (string).
  - Routes: `GET /api/users`, `POST /api/users/{email}`, `PUT /api/users/{email}`, `DELETE /api/users/{email}`. `GET /api/users` returns `{"admin":"<env admin>","users":[{"email":..,"role":..}]}`.

- [ ] **Step 1: Write the failing tests**

```go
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
		{"not found", "PUT", "/api/users/ghost@example.com", map[string]string{"role": "view"}, 410},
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
	// LoggingHandler turns 404 into a redirect to the 404 page.
	assert.Equal(t, http.StatusFound, rec.Code)
	assert.Equal(t, "/static/404.html", rec.Header().Get("Location"))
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
	assert.Contains(t, rec.Body.String(), `id="users-card"`)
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
```

The two `TestNav_*` tests also need Task 4's templates; they fail until Task 4 is done. Run only the `TestUsersAPI_*` tests in this task.

- [ ] **Step 2: Run the tests to verify they fail**

Run: `CGO_ENABLED=0 go test -race ./web/ -run 'TestUsersAPI'`
Expected: FAIL to compile, `s.SetAuth undefined`.

- [ ] **Step 3: Change `LoggingHandler` to take any handler**

In `web/server.go`, change the signature at line 196:

```go
func LoggingHandler(router http.Handler) http.Handler {
```

The body already only calls `router.ServeHTTP`, so nothing else changes.

- [ ] **Step 4: Add the auth field, `SetAuth`, and the routes**

In the `Server` struct, after `store db.Store`:

```go
	auth            *auth.Store        // Optional user store; nil means logins are off.
```

Add the import `"lmon/auth"`.

Append to `setupRoutes` (before its closing brace):

```go
	// User management (admin only; 404 while logins are off)
	s.router.HandleFunc("GET /api/users", s.handleListUsers)
	s.router.HandleFunc("POST /api/users/{email}", s.handleCreateUser)
	s.router.HandleFunc("PUT /api/users/{email}", s.handleUpdateUser)
	s.router.HandleFunc("DELETE /api/users/{email}", s.handleDeleteUser)
```

- [ ] **Step 5: Write `web/users.go`**

```go
package web

import (
	"encoding/json"
	"errors"
	"net/http"

	"lmon/auth"
)

// SetAuth turns on logins: every request goes through auth.Middleware.
// Call it before Start.
func (s *Server) SetAuth(store *auth.Store) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.auth = store
	s.httpServer.Handler = LoggingHandler(auth.Middleware(store)(s.router))
}

// pageAuthData is merged into every page's template data.
func (s *Server) pageAuthData(r *http.Request) map[string]any {
	if s.auth == nil {
		return map[string]any{"AuthEnabled": false, "User": (*auth.User)(nil), "IsAdmin": true, "AdminEmail": ""}
	}
	data := map[string]any{"AuthEnabled": true, "User": (*auth.User)(nil), "IsAdmin": false, "AdminEmail": s.auth.AdminEmail()}
	if u, ok := auth.UserFromContext(r.Context()); ok {
		data["User"] = &u
		data["IsAdmin"] = u.Role == auth.RoleAdmin
	}
	return data
}

type userBody struct {
	Role auth.Role `json:"role"`
}

func (s *Server) writeUserError(w http.ResponseWriter, err error) {
	code := http.StatusInternalServerError
	switch {
	case errors.Is(err, auth.ErrInvalidEmail), errors.Is(err, auth.ErrInvalidRole):
		code = http.StatusBadRequest
	case errors.Is(err, auth.ErrProtected):
		code = http.StatusForbidden
	case errors.Is(err, auth.ErrNotFound):
		// Not 404: LoggingHandler turns every 404 into a redirect to the
		// HTML 404 page, which fetchJson can't read as an error.
		code = http.StatusGone
	case errors.Is(err, auth.ErrExists):
		code = http.StatusConflict
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]string{"message": err.Error()})
}

// usersStore returns the store, or writes 404 when logins are off.
func (s *Server) usersStore(w http.ResponseWriter) *auth.Store {
	if s.auth == nil {
		http.NotFound(w, nil)
		return nil
	}
	return s.auth
}

func (s *Server) readUserBody(w http.ResponseWriter, r *http.Request) (auth.Role, bool) {
	var body userBody
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		s.writeUserError(w, auth.ErrInvalidRole)
		return "", false
	}
	return body.Role, true
}

// handleListUsers: GET /api/users
func (s *Server) handleListUsers(w http.ResponseWriter, _ *http.Request) {
	store := s.usersStore(w)
	if store == nil {
		return
	}
	s.writeJson(w, map[string]any{"admin": store.AdminEmail(), "users": store.List()})
}

// handleCreateUser: POST /api/users/{email} {"role":"view"}
func (s *Server) handleCreateUser(w http.ResponseWriter, r *http.Request) {
	store := s.usersStore(w)
	if store == nil {
		return
	}
	role, ok := s.readUserBody(w, r)
	if !ok {
		return
	}
	if err := store.Create(r.PathValue("email"), role); err != nil {
		s.writeUserError(w, err)
		return
	}
	w.WriteHeader(http.StatusCreated)
}

// handleUpdateUser: PUT /api/users/{email} {"role":"admin"}
func (s *Server) handleUpdateUser(w http.ResponseWriter, r *http.Request) {
	store := s.usersStore(w)
	if store == nil {
		return
	}
	role, ok := s.readUserBody(w, r)
	if !ok {
		return
	}
	if err := store.Update(r.PathValue("email"), role); err != nil {
		s.writeUserError(w, err)
		return
	}
	w.WriteHeader(http.StatusOK)
}

// handleDeleteUser: DELETE /api/users/{email}
func (s *Server) handleDeleteUser(w http.ResponseWriter, r *http.Request) {
	store := s.usersStore(w)
	if store == nil {
		return
	}
	if err := store.Delete(r.PathValue("email")); err != nil {
		s.writeUserError(w, err)
		return
	}
	w.WriteHeader(http.StatusOK)
}
```

`http.NotFound(w, nil)` is fine: it ignores the request. A bad JSON body reports `invalid role` (400), which is what the test expects.

- [ ] **Step 6: Pass auth data to every page**

Every template that includes `nav` needs these keys: with a missing `IsAdmin`
key the nav would hide Configuration even when logins are off.

In `web/server.go` `handleTemplate`, after the `data := map[string]any{...}` literal, add:

```go
		maps.Copy(data, s.pageAuthData(r))
```

Add `"maps"` to the imports. Do the same after the `data` literal in `web/aggregator.go` (~line 64) and `web/history.go` (~line 130). In `history.go` the handler is a method, so use `s.pageAuthData(r)`; in `aggregator.go` check the enclosing closure has `s` and `r` in scope (it is returned from a `Server` method), and add `"maps"` to both files' imports.

- [ ] **Step 7: Run the tests**

Run: `CGO_ENABLED=0 go test -race ./web/ -run 'TestUsersAPI'`
Expected: PASS.
Run: `CGO_ENABLED=0 go test -race ./...`
Expected: everything passes except `TestNav_HidesConfigurationForViewers` (needs Task 4).

- [ ] **Step 8: Commit**

```bash
git add web/server.go web/users.go web/users_test.go web/aggregator.go web/history.go
git commit -m "feat(web): enforce logins when an auth store is set, add the users API"
```

---

### Task 4: Nav and the Users card

**Files:**
- Modify: `web/templates/nav.html`
- Create: `web/templates/config-users.html`
- Modify: `web/templates/config.html` (after the docker row, ~line 37)
- Create: `web/static/js/users.js`
- Test: `web/users_test.go` (`TestNav_*` from Task 3), `uitest/users_test.go`

**Interfaces:**
- Consumes: template keys `AuthEnabled`, `User`, `IsAdmin`, `AdminEmail` (Task 3); the users API (Task 3); `showToast`, `fetchJson`, `handleFetchError` from `web/static/js/utils.js`.
- Produces: DOM ids used by the UI test: `#users-card`, `#users-table`, `#add-user-form`, `#user-email`, `#user-role`; each user row has `data-email`, a `select.user-role-select` and a `button.user-delete-btn`.

- [ ] **Step 1: Update the nav**

In `web/templates/nav.html`, wrap the Configuration `<li>` and add the signed-in user after it:

```html
                {{ if .IsAdmin }}
                <li class="nav-item" role="none">
                    <a class="nav-link{{ if eq .ActivePage "config" }} active{{ end }}" href="/config" role="menuitem" aria-current="{{ if eq .ActivePage "config" }}page{{ end }}">Configuration</a>
                </li>
                {{ end }}
                {{ if .User }}
                <li class="nav-item" role="none">
                    <span class="navbar-text ms-3" id="signed-in-user">{{ .User.Email }} ({{ .User.Role }})</span>
                </li>
                {{ end }}
```

`IsAdmin` is true when logins are off, so the link shows as it does today.

- [ ] **Step 2: Create `web/templates/config-users.html`**

```html
{{ define "config-users" }}
<div class="card-header">Users</div>
<div class="card-body">
    <table class="table table-sm align-middle" id="users-table" aria-label="Users">
        <thead>
            <tr><th>Email</th><th>Role</th><th></th></tr>
        </thead>
        <tbody>
            <tr data-email="{{ .AdminEmail }}">
                <td>{{ .AdminEmail }}</td>
                <td>admin</td>
                <td><span class="badge bg-secondary" title="Set by LMON_ADMIN_EMAIL">locked</span></td>
            </tr>
            <!-- users.js fills in the rest -->
        </tbody>
    </table>
    <form id="add-user-form" class="d-flex gap-2" aria-label="Add user">
        <input type="email" class="form-control" id="user-email" placeholder="email@example.com" required />
        <select class="form-select" id="user-role" style="width: 8rem">
            <option value="view" selected>view</option>
            <option value="admin">admin</option>
        </select>
        <button class="btn btn-primary" type="submit">Add</button>
    </form>
</div>
{{ end }}
```

- [ ] **Step 3: Include the card in `config.html`**

After the row that holds `config-docker-list` (before the toast markup), add:

```html
            {{ if .AuthEnabled }}
            <div class="row mt-4">
                <div class="col-md-6">
                    <div class="card" id="users-card">{{ template "config-users" . }}</div>
                </div>
            </div>
            <script type="module" src="/static/js/users.js"></script>
            {{ end }}
```

- [ ] **Step 4: Create `web/static/js/users.js`**

```js
/**
 * lmon users.js
 * The Users card on the settings page: list, add, change role, delete.
 */

import { showToast, fetchJson, handleFetchError } from "./utils.js";

const api = (email) => `/api/users/${encodeURIComponent(email)}`;

function userRow(user) {
  const tr = document.createElement("tr");
  tr.dataset.email = user.email;

  const email = document.createElement("td");
  email.textContent = user.email;

  const roleCell = document.createElement("td");
  const select = document.createElement("select");
  select.className = "form-select form-select-sm user-role-select";
  select.setAttribute("aria-label", `Role for ${user.email}`);
  for (const role of ["view", "admin"]) {
    const opt = document.createElement("option");
    opt.value = role;
    opt.textContent = role;
    opt.selected = role === user.role;
    select.appendChild(opt);
  }
  select.addEventListener("change", async () => {
    try {
      await fetchJson(api(user.email), {
        method: "PUT",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ role: select.value }),
      });
      showToast("Saved", `${user.email} is now ${select.value}`);
    } catch (e) {
      handleFetchError(e, "Change role failed");
      await loadUsers();
    }
  });
  roleCell.appendChild(select);

  const actions = document.createElement("td");
  const del = document.createElement("button");
  del.type = "button";
  del.className = "btn btn-sm btn-outline-danger user-delete-btn";
  del.textContent = "Delete";
  del.setAttribute("aria-label", `Delete ${user.email}`);
  del.addEventListener("click", async () => {
    if (!confirm(`Remove ${user.email}?`)) return;
    try {
      await fetchJson(api(user.email), { method: "DELETE" });
      showToast("Removed", user.email);
      await loadUsers();
    } catch (e) {
      handleFetchError(e, "Delete failed");
    }
  });
  actions.appendChild(del);

  tr.append(email, roleCell, actions);
  return tr;
}

async function loadUsers() {
  const tbody = document.querySelector("#users-table tbody");
  try {
    const data = await fetchJson("/api/users");
    tbody.querySelectorAll("tr").forEach((tr) => {
      if (tr.dataset.email !== data.admin) tr.remove();
    });
    for (const user of data.users) tbody.appendChild(userRow(user));
  } catch (e) {
    handleFetchError(e, "Loading users failed");
  }
}

document.addEventListener("DOMContentLoaded", () => {
  const form = document.getElementById("add-user-form");
  if (!form) return;
  form.addEventListener("submit", async (e) => {
    e.preventDefault();
    const email = document.getElementById("user-email").value.trim();
    const role = document.getElementById("user-role").value;
    try {
      await fetchJson(api(email), {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ role }),
      });
      showToast("Added", `${email} (${role})`);
      form.reset();
      await loadUsers();
    } catch (err) {
      handleFetchError(err, "Add user failed");
    }
  });
  loadUsers();
});
```

Check `handleFetchError` in `utils.js` shows a toast (it does; it calls `showToast`). Bootstrap's `confirm` is the browser's; the rod test accepts it with `page.HandleDialog`.

- [ ] **Step 5: Run the Go tests**

Run: `CGO_ENABLED=0 go test -race ./web/ ./auth/`
Expected: PASS, including `TestNav_HidesConfigurationForViewers` and `TestNav_UnchangedWhenLoginsOff`.

- [ ] **Step 6: Write the rod UI test**

Create `uitest/users_test.go`:

```go
package uitest

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/go-rod/rod/lib/proto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"lmon/auth"
	"lmon/web"
)

func TestUsersCardCRUDViaUI(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	s, _ := web.StartTestServer(ctx, t, "")
	store, err := auth.NewStore(filepath.Join(t.TempDir(), "users.json"), "admin@example.com")
	require.NoError(t, err)
	s.SetAuth(store)
	s.Start(ctx)

	browser := getBrowser(t)
	defer closeBrowser(browser)
	page, err := browser.Page(proto.TargetCreateTarget{})
	require.NoError(t, err, "new page")
	defer closePage(page)
	cleanup, err := page.SetExtraHeaders([]string{auth.HeaderEmail, "admin@example.com"})
	require.NoError(t, err, "set identity header")
	defer cleanup()
	err = page.Navigate(s.ServerUrl + "/config")
	requireNoErrorWithScreenshot(t, page, err, "open config")

	// Add a viewer.
	_, err = page.Timeout(2 * time.Second).Element(`#add-user-form`)
	requireNoErrorWithScreenshot(t, page, err, "find add-user form")
	emailEl, err := page.Element(`#user-email`)
	requireNoErrorWithScreenshot(t, page, err, "find email input")
	requireNoErrorWithScreenshot(t, page, emailEl.Input("viewer@example.com"), "type email")
	btn, err := page.Element(`#add-user-form button[type="submit"]`)
	requireNoErrorWithScreenshot(t, page, err, "find add button")
	requireNoErrorWithScreenshot(t, page, btn.Click(proto.InputMouseButtonLeft, 1), "click add")

	assert.Eventually(t, func() bool {
		role, ok := store.Lookup("viewer@example.com")
		return ok && role == auth.RoleView
	}, 3*time.Second, 50*time.Millisecond, "viewer added")

	// Promote to admin.
	var sel *rod.Element
	assert.Eventually(t, func() bool {
		sel, err = page.Element(`tr[data-email="viewer@example.com"] select.user-role-select`)
		return err == nil
	}, 3*time.Second, 50*time.Millisecond, "row rendered")
	require.NotNil(t, sel)
	requireNoErrorWithScreenshot(t, page, sel.Select([]string{"admin"}, true, rod.SelectorTypeText), "choose admin")
	assert.Eventually(t, func() bool {
		role, _ := store.Lookup("viewer@example.com")
		return role == auth.RoleAdmin
	}, 3*time.Second, 50*time.Millisecond, "role changed")

	// Delete, accepting the confirm dialog.
	wait, handle := page.HandleDialog()
	del, err := page.Element(`tr[data-email="viewer@example.com"] button.user-delete-btn`)
	requireNoErrorWithScreenshot(t, page, err, "find delete")
	go func() {
		wait()
		_ = handle(&proto.PageHandleJavaScriptDialog{Accept: true})
	}()
	requireNoErrorWithScreenshot(t, page, del.Click(proto.InputMouseButtonLeft, 1), "click delete")
	assert.Eventually(t, func() bool {
		_, ok := store.Lookup("viewer@example.com")
		return !ok
	}, 3*time.Second, 50*time.Millisecond, "viewer deleted")
}

func TestViewerHasNoSettingsLink(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	s, _ := web.StartTestServer(ctx, t, "")
	store, err := auth.NewStore(filepath.Join(t.TempDir(), "users.json"), "admin@example.com")
	require.NoError(t, err)
	require.NoError(t, store.Create("viewer@example.com", auth.RoleView))
	s.SetAuth(store)
	s.Start(ctx)

	browser := getBrowser(t)
	defer closeBrowser(browser)
	page, err := browser.Page(proto.TargetCreateTarget{})
	require.NoError(t, err, "new page")
	defer closePage(page)
	cleanup, err := page.SetExtraHeaders([]string{auth.HeaderEmail, "viewer@example.com"})
	require.NoError(t, err, "set identity header")
	defer cleanup()
	requireNoErrorWithScreenshot(t, page, page.Navigate(s.ServerUrl), "open dashboard")
	requireNoErrorWithScreenshot(t, page, page.WaitLoad(), "wait load")

	has, _, err := page.Has(`a.nav-link[href="/config"]`)
	requireNoErrorWithScreenshot(t, page, err, "look for config link")
	assert.False(t, has, "viewer must not see the Configuration link")

	user, err := page.Element(`#signed-in-user`)
	requireNoErrorWithScreenshot(t, page, err, "find signed-in user")
	text, err := user.Text()
	requireNoErrorWithScreenshot(t, page, err, "read signed-in user")
	assert.Equal(t, "viewer@example.com (view)", text)
}
```

Add `"github.com/go-rod/rod"` to the imports (used for `rod.Element` and `rod.SelectorTypeText`). Check the helper names `closeBrowser`, `closePage` and `requireNoErrorWithScreenshot` in `uitest/main_test.go` and match them.

- [ ] **Step 7: Run the UI tests**

Run: `CGO_ENABLED=0 go test -race ./uitest/ -run 'TestUsersCardCRUDViaUI|TestViewerHasNoSettingsLink' -v`
Expected: both PASS. Then run the whole UI suite: `CGO_ENABLED=0 go test -race ./uitest/`, expected PASS.

- [ ] **Step 8: Commit**

```bash
git add web/templates/nav.html web/templates/config-users.html web/templates/config.html web/static/js/users.js uitest/users_test.go
git commit -m "feat(web): add the Users card and hide settings from viewers"
```

---

### Task 5: main.go wiring and docs

**Files:**
- Modify: `main.go` (both `startNode` ~line 97 and `startAggregator` ~line 185)
- Test: `main_test.go`
- Modify: `README.md`, `CLAUDE.md`

**Interfaces:**
- Consumes: `auth.NewStore`, `(*web.Server).SetAuth`.
- Produces: `func setupAuth(server *web.Server) error` and `const defaultUsersFile = "/var/lib/lmon/users.json"`.

- [ ] **Step 1: Write the failing test**

Append to `main_test.go`:

```go
func TestSetupAuth(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	t.Run("off without admin", func(t *testing.T) {
		t.Setenv("LMON_ADMIN_EMAIL", "")
		s, _ := web.StartTestServer(ctx, t, "")
		require.NoError(t, setupAuth(s))
	})

	t.Run("on with admin", func(t *testing.T) {
		t.Setenv("LMON_ADMIN_EMAIL", "admin@example.com")
		t.Setenv("LMON_USERS_FILE", filepath.Join(t.TempDir(), "users.json"))
		s, _ := web.StartTestServer(ctx, t, "")
		require.NoError(t, setupAuth(s))
		res, _ := web.GetTestRequest(ctx, t, s, "/healthz")
		assert.Equal(t, http.StatusOK, res.StatusCode)
	})

	t.Run("bad users file fails", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "users.json")
		require.NoError(t, os.WriteFile(path, []byte("{"), 0o600))
		t.Setenv("LMON_ADMIN_EMAIL", "admin@example.com")
		t.Setenv("LMON_USERS_FILE", path)
		s, _ := web.StartTestServer(ctx, t, "")
		assert.Error(t, setupAuth(s))
	})
}
```

The `/healthz` request goes to a server that was never `Start`ed in this test; if `GetTestRequest` needs a running server, call `s.Start(ctx)` before it. Add any missing imports (`net/http`, `os`, `path/filepath`, `lmon/web`, testify) to `main_test.go`.

- [ ] **Step 2: Run it to verify it fails**

Run: `CGO_ENABLED=0 go test -race . -run TestSetupAuth`
Expected: FAIL to compile, `undefined: setupAuth`.

- [ ] **Step 3: Implement `setupAuth` and call it**

Add to `main.go`:

```go
// defaultUsersFile is where the users file lives unless LMON_USERS_FILE says otherwise.
const defaultUsersFile = "/var/lib/lmon/users.json"

// setupAuth turns on logins when LMON_ADMIN_EMAIL is set. A users file that
// can't be read is an error, so lmon doesn't start with nobody allowed in.
func setupAuth(server *web.Server) error {
	admin := os.Getenv("LMON_ADMIN_EMAIL")
	if admin == "" {
		return nil
	}
	path := os.Getenv("LMON_USERS_FILE")
	if path == "" {
		path = defaultUsersFile
	}
	store, err := auth.NewStore(path, admin)
	if err != nil {
		return err
	}
	server.SetAuth(store)
	log.Printf("Logins enforced: admin %s, users file %s", store.AdminEmail(), path)
	return nil
}
```

In both `startNode` and `startAggregator`, directly after the `web.NewServerWithContext` error check, add:

```go
	if err := setupAuth(server); err != nil {
		log.Fatalf("Failed to set up logins: %v", err)
	}
```

Add `"lmon/auth"` to `main.go`'s imports (and `"os"` if not already imported).

- [ ] **Step 4: Run all tests**

Run: `CGO_ENABLED=0 go test -race ./...`
Expected: PASS.
Run: `CGO_ENABLED=0 go build`
Expected: no output.

- [ ] **Step 5: Document it**

In `README.md`, add a section after the configuration section:

```markdown
## Logins

lmon has no login of its own. To publish it, put it behind an SSO proxy that
sets `X-Auth-Request-Email` (for example oauth2-proxy with Traefik forwardAuth)
and set:

| Variable | Meaning |
|---|---|
| `LMON_ADMIN_EMAIL` | Turns logins on. This user is always an admin and can't be removed from the UI. |
| `LMON_USERS_FILE` | Users file, default `/var/lib/lmon/users.json`. Must be on a writable, persistent volume. |

Users are `view` (dashboards and history) or `admin` (also settings and user
management). Admins manage users in the Users card on the Configuration page.

lmon trusts `X-Auth-Request-Email`, so only the proxy may reach it. On
Kubernetes, use a NetworkPolicy that allows ingress only from the proxy.
```

In `CLAUDE.md`, add `auth/` to Core Components:

```markdown
9. **auth/** - Optional logins (on when `LMON_ADMIN_EMAIL` is set):
   - **store.go** - `Store`: view/admin users in a JSON file (`LMON_USERS_FILE`), atomic writes
   - **middleware.go** - `Classify` routes as public/view/admin (unlisted routes are admin-only), role check, same-host Origin check on changes
   - New routes must be added to `viewPaths` in middleware.go if viewers should reach them
```

- [ ] **Step 6: Commit**

```bash
git add main.go main_test.go README.md CLAUDE.md
git commit -m "feat: turn on logins from LMON_ADMIN_EMAIL and document them"
```

---

### Task 6: Release and deploy (after the lmon PR merges)

Not code in this repo; listed so the rollout isn't forgotten.

- [ ] Tag a release (e.g. `v0.3.0`) following the repo's release process, and check the image is published.
- [ ] In k3-dev, on the existing `lmon-dashboard-sso` branch:
  - Remove `infrastructure-hetzner/lmon/access-middleware.yaml` and its kustomization entry, and drop `lmon-access` from the IngressRoute (keep `oauth-auth`).
  - Aggregator Deployment: image `pilotso11/lmon:0.3.0`; env `LMON_ADMIN_EMAIL=seth@oshers.com`; a `lmon-users` PVC (local-path, 64Mi) mounted at `/var/lib/lmon`.
  - Add a NetworkPolicy in `lmon` selecting `app.kubernetes.io/name: lmon-aggregator`, allowing ingress only from namespace `traefik` on port 8080.
  - Update the kustomization comment and the CLAUDE.md SSO section (drop the `allowed_emails` recipe; point at lmon's own users list).
  - Run `/code-review medium`, open the PR, merge after oshrevbot approves.
- [ ] Live check: sign in as the admin; add a second Google account as `view`; that account sees the dashboard and gets 403 on `/config`; any other account gets the 403 page; `kubectl -n lmon exec` from another namespace can't reach the aggregator.
