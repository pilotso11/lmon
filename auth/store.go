// Package auth decides who may use lmon's web UI. Identity comes from the
// X-Auth-Request-Email header that oauth2-proxy sets; users and their roles
// live in a JSON file next to an admin email from the environment.
package auth

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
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

// validEmail accepts a bare address only (no display name). Commas are refused
// because the middleware refuses them in the identity header.
func validEmail(email string) bool {
	addr, err := mail.ParseAddress(email)
	return err == nil && addr.Address == email && !strings.Contains(email, ",")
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
		// Write the empty file now, so a path lmon can't write fails at
		// startup rather than on the first change in the UI.
		if err := s.saveLocked(); err != nil {
			return nil, err
		}
		return s, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read users file: %w", err)
	}
	if len(strings.TrimSpace(string(data))) == 0 {
		if err := s.saveLocked(); err != nil {
			return nil, err
		}
		return s, nil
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
			// The env var wins, e.g. after handing the admin role to a file user.
			log.Printf("users file %s: %s is LMON_ADMIN_EMAIL; ignoring its file entry", path, u.Email)
			continue
		}
		if _, dup := s.users[email]; dup {
			return nil, fmt.Errorf("users file %s: %q: %w", path, u.Email, ErrExists)
		}
		s.users[email] = u.Role
	}
	return s, nil
}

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

func (s *Store) Create(email string, role Role) error {
	return s.change(email, role, func(exists bool) error {
		if exists {
			return ErrExists
		}
		return nil
	})
}

func (s *Store) Update(email string, role Role) error {
	return s.change(email, role, func(exists bool) error {
		if !exists {
			return ErrNotFound
		}
		return nil
	})
}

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
