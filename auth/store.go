// Package auth decides who may use lmon's web UI. Identity comes from the
// X-Auth-Request-Email header that oauth2-proxy sets; users and their roles
// live in a JSON file or an object store, next to an admin email from the
// environment.
package auth

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"net/mail"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"lmon/objstore"
)

// Role is what a user may do: view the dashboards, or also change settings.
type Role string

const (
	RoleView  Role = "view"
	RoleAdmin Role = "admin"
)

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

var (
	// ErrConflict means another lmon instance changed the users twice while
	// this one tried to save.
	ErrConflict = objstore.ErrConflict
	// ErrNotLoaded means the users object could not be read, so changes are refused.
	ErrNotLoaded = objstore.ErrNotLoaded
)

// Store holds the users in memory. Every change is saved before it is
// visible, so the backend and memory never disagree.
type Store struct {
	mu    sync.RWMutex // guards users, ready and loadErr
	users map[string]Role
	admin string
	// ready mirrors loaded for readers that must not wait on wmu.
	ready bool
	// loadErr is why the last load or refresh failed; nil once one succeeds.
	loadErr error

	// wmu serialises loads and saves, which can be slow, so that lookups
	// only wait for the map swap.
	wmu     sync.Mutex
	backend objstore.Backend
	name    string
	version string
	loaded  bool
	// seedFile, if set, is a local users file that fills a new users object.
	seedFile string
}

// NewStore loads the users file at path. A missing file means no users. A file
// that can't be read or holds an invalid entry is an error, so lmon fails at
// startup instead of running with nobody allowed in.
func NewStore(path, adminEmail string) (*Store, error) {
	s, err := newStore(fileBackend{path: path}, path, adminEmail)
	if err != nil {
		return nil, err
	}
	if err := s.reload(context.Background()); err != nil {
		return nil, err
	}
	return s, nil
}

// NewObjectStore loads the users from an object store. If it can't, the store
// starts not loaded: only the env-var admin can sign in, changes return
// ErrNotLoaded, and Refresh keeps trying. When the object does not exist yet
// it is created from seedFile, a local users file, if that exists.
func NewObjectStore(ctx context.Context, b objstore.Backend, name, adminEmail, seedFile string) (*Store, error) {
	s, err := newStore(b, name, adminEmail)
	if err != nil {
		return nil, err
	}
	s.seedFile = seedFile
	if err := s.reload(ctx); err != nil {
		s.setLoadErr(err)
		log.Printf("users: can't load %s; only %s can sign in until it loads: %v", name, s.admin, err)
	}
	return s, nil
}

func newStore(b objstore.Backend, name, adminEmail string) (*Store, error) {
	admin := NormalizeEmail(adminEmail)
	if !validEmail(admin) {
		return nil, fmt.Errorf("LMON_ADMIN_EMAIL %q: %w", adminEmail, ErrInvalidEmail)
	}
	return &Store{backend: b, name: name, admin: admin, users: map[string]Role{}}, nil
}

// Refresh reloads the users when another instance changed them.
func (s *Store) Refresh(ctx context.Context) error {
	s.wmu.Lock()
	defer s.wmu.Unlock()
	wasLoaded := s.loaded
	err := s.reload(ctx)
	s.setLoadErr(err)
	if err != nil {
		return err
	}
	if !wasLoaded {
		log.Printf("users: loaded %s", s.name)
	}
	return nil
}

// reload reads the backend into memory. A missing or empty users file is
// written as an empty list now, so a store lmon can't write fails at startup
// rather than on the first change in the UI. One that goes missing or empty
// after it was loaded is written back from memory. The caller holds s.wmu, or owns
// s before anyone else sees it.
func (s *Store) reload(ctx context.Context) error {
	for attempt := 0; ; attempt++ {
		data, version, err := s.backend.Load(ctx)
		missing := errors.Is(err, objstore.ErrNotFound)
		if err != nil && !missing {
			return fmt.Errorf("read users file: %w", err)
		}
		if s.loaded && version != "" && version == s.version {
			return nil
		}
		if !missing && len(bytes.TrimSpace(data)) > 0 {
			return s.apply(data, version)
		}
		err = s.writeInitial(ctx, missing, version)
		if errors.Is(err, objstore.ErrConflict) && attempt == 0 {
			continue // another instance wrote first; read what it wrote
		}
		return err
	}
}

// apply parses a users file and makes it the users in memory.
func (s *Store) apply(data []byte, version string) error {
	users, err := s.parse(data)
	if err != nil {
		return err
	}
	s.set(users, version)
	return nil
}

// writeInitial writes a missing or empty users object (version is the empty
// one's) and makes what it wrote the users in memory.
func (s *Store) writeInitial(ctx context.Context, missing bool, version string) error {
	users, err := s.initialUsers(missing)
	if err != nil {
		return err
	}
	if s.loaded && missing {
		version = "" // a deleted object is created again
	}
	version, err = s.write(ctx, users, version)
	if err != nil {
		return err
	}
	s.set(users, version)
	return nil
}

// initialUsers picks the users for a missing or empty users object. Once
// loaded, it was deleted or emptied while running: write back the users in
// memory rather than dropping them. At the first load a missing object is
// seeded from the users file, if there is one; otherwise it has no users.
func (s *Store) initialUsers(missing bool) (map[string]Role, error) {
	if s.loaded {
		log.Printf("users: %s is missing or empty; writing it back from the users in memory", s.name)
		s.mu.RLock()
		defer s.mu.RUnlock()
		return maps.Clone(s.users), nil
	}
	if missing && s.seedFile != "" {
		return s.readSeed()
	}
	return map[string]Role{}, nil
}

// readSeed reads the local users file that seeds a new users object. No file
// means no users. A file that can't be read or holds an invalid entry is an
// error, so a bad file is never copied.
func (s *Store) readSeed() (map[string]Role, error) {
	data, err := os.ReadFile(s.seedFile)
	if errors.Is(err, os.ErrNotExist) {
		return map[string]Role{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read users file: %w", err)
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return map[string]Role{}, nil
	}
	users, err := parseUsers(s.seedFile, s.admin, data)
	if err != nil {
		return nil, err
	}
	log.Printf("users: seeding %s from %s", s.name, s.seedFile)
	return users, nil
}

func (s *Store) parse(data []byte) (map[string]Role, error) {
	return parseUsers(s.name, s.admin, data)
}

func parseUsers(name, admin string, data []byte) (map[string]Role, error) {
	var f usersFile
	if err := json.Unmarshal(data, &f); err != nil {
		return nil, fmt.Errorf("parse users file %s: %w", name, err)
	}
	users := map[string]Role{}
	for _, u := range f.Users {
		email := NormalizeEmail(u.Email)
		switch {
		case !validEmail(email):
			return nil, fmt.Errorf("users file %s: %q: %w", name, u.Email, ErrInvalidEmail)
		case !u.Role.Valid():
			return nil, fmt.Errorf("users file %s: %q role %q: %w", name, u.Email, u.Role, ErrInvalidRole)
		case email == admin:
			// The env var wins, e.g. after handing the admin role to a file user.
			log.Printf("users file %s: %s is LMON_ADMIN_EMAIL; ignoring its file entry", name, u.Email)
			continue
		}
		if _, dup := users[email]; dup {
			return nil, fmt.Errorf("users file %s: %q: %w", name, u.Email, ErrExists)
		}
		users[email] = u.Role
	}
	return users, nil
}

func (s *Store) set(users map[string]Role, version string) {
	s.mu.Lock()
	s.users = users
	s.ready = true
	s.loadErr = nil
	s.mu.Unlock()
	s.version = version
	s.loaded = true
}

// NormalizeEmail trims and lower-cases an email so lookups ignore case.
func NormalizeEmail(s string) string { return strings.ToLower(strings.TrimSpace(s)) }

// validEmail accepts a bare address only (no display name). Commas are refused
// because the middleware refuses them in the identity header.
func validEmail(email string) bool {
	addr, err := mail.ParseAddress(email)
	return err == nil && addr.Address == email && !strings.Contains(email, ",")
}

func (s *Store) AdminEmail() string { return s.admin }

func (s *Store) setLoadErr(err error) {
	s.mu.Lock()
	s.loadErr = err
	s.mu.Unlock()
}

// LoadState says why the last load or refresh failed, or nil if it worked.
// loaded is false until the users first load; until then only the env-var
// admin can sign in and changes are refused.
func (s *Store) LoadState() (loaded bool, err error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.ready, s.loadErr
}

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

func (s *Store) Create(email string, role Role) error {
	email, err := checkChange(s.admin, email, role)
	if err != nil {
		return err
	}
	return s.update(func(users map[string]Role) error {
		if _, ok := users[email]; ok {
			return ErrExists
		}
		users[email] = role
		return nil
	})
}

func (s *Store) Update(email string, role Role) error {
	email, err := checkChange(s.admin, email, role)
	if err != nil {
		return err
	}
	return s.update(func(users map[string]Role) error {
		if _, ok := users[email]; !ok {
			return ErrNotFound
		}
		users[email] = role
		return nil
	})
}

func (s *Store) Delete(email string) error {
	email = NormalizeEmail(email)
	if email == s.admin {
		return ErrProtected
	}
	return s.update(func(users map[string]Role) error {
		if _, ok := users[email]; !ok {
			return ErrNotFound
		}
		delete(users, email)
		return nil
	})
}

// checkChange validates a create or update and returns the normalised email.
func checkChange(admin, email string, role Role) (string, error) {
	email = NormalizeEmail(email)
	switch {
	case email == admin:
		return "", ErrProtected
	case !validEmail(email):
		return "", ErrInvalidEmail
	case !role.Valid():
		return "", ErrInvalidRole
	}
	return email, nil
}

// update applies fn to a copy of the users and saves the copy. If another
// instance saved first, it reloads, applies fn once more and saves again.
func (s *Store) update(fn func(users map[string]Role) error) error {
	ctx := context.Background()
	s.wmu.Lock()
	defer s.wmu.Unlock()
	if !s.loaded {
		return ErrNotLoaded
	}
	for attempt := 0; ; attempt++ {
		s.mu.RLock()
		users := maps.Clone(s.users)
		s.mu.RUnlock()
		if err := fn(users); err != nil {
			return err
		}
		version, err := s.write(ctx, users, s.version)
		if err == nil {
			s.set(users, version)
			return nil
		}
		if !errors.Is(err, objstore.ErrConflict) || attempt > 0 {
			return err
		}
		if err := s.reload(ctx); err != nil {
			return err
		}
	}
}

func (s *Store) write(ctx context.Context, users map[string]Role, version string) (string, error) {
	f := usersFile{Users: make([]User, 0, len(users))}
	for email, role := range users {
		f.Users = append(f.Users, User{Email: email, Role: role})
	}
	slices.SortFunc(f.Users, func(a, b User) int { return strings.Compare(a.Email, b.Email) })
	data, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return "", err
	}
	return s.backend.Save(ctx, data, version)
}

// fileBackend keeps the users in a local file. It has no versions.
type fileBackend struct{ path string }

func (f fileBackend) Load(context.Context) ([]byte, string, error) {
	data, err := os.ReadFile(f.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, "", objstore.ErrNotFound
	}
	return data, "", err
}

// Save writes through a temp file and a rename, so a crash never leaves a
// partial file.
func (f fileBackend) Save(_ context.Context, data []byte, _ string) (string, error) {
	dir := filepath.Dir(f.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("create users dir: %w", err)
	}
	tmp, err := os.CreateTemp(dir, ".users-*.json")
	if err != nil {
		return "", fmt.Errorf("write users file: %w", err)
	}
	defer os.Remove(tmp.Name()) // no-op after a successful rename
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return "", fmt.Errorf("write users file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return "", fmt.Errorf("write users file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return "", fmt.Errorf("write users file: %w", err)
	}
	if err := os.Rename(tmp.Name(), f.path); err != nil {
		return "", fmt.Errorf("write users file: %w", err)
	}
	return "", nil
}
