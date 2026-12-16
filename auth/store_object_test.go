package auth

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"lmon/objstore"
	"lmon/objstore/objstoretest"
)

func newObjectStore(t *testing.T, fake *objstoretest.Server) *Store {
	t.Helper()
	s, err := NewObjectStore(t.Context(), fake.Client().Object("users.json"), "users.json", admin, "")
	require.NoError(t, err)
	return s
}

func TestObjectStore_CreatesEmptyObjectAndLoads(t *testing.T) {
	fake := objstoretest.New(t)
	s := newObjectStore(t, fake)
	assert.Empty(t, s.List())
	_, ok := fake.Object("users.json")
	assert.True(t, ok, "empty users object created at start")

	require.NoError(t, s.Create("a@example.com", RoleView))
	s2 := newObjectStore(t, fake)
	assert.Equal(t, []User{{Email: "a@example.com", Role: RoleView}}, s2.List())
}

func TestObjectStore_ConflictResolvedByRetry(t *testing.T) {
	fake := objstoretest.New(t)
	a := newObjectStore(t, fake)
	b := newObjectStore(t, fake)

	require.NoError(t, a.Create("a@example.com", RoleView))
	// b still holds the old version: its save conflicts, it reloads and reapplies.
	require.NoError(t, b.Create("b@example.com", RoleAdmin))
	want := []User{{Email: "a@example.com", Role: RoleView}, {Email: "b@example.com", Role: RoleAdmin}}
	assert.Equal(t, want, b.List())
	assert.Equal(t, want, newObjectStore(t, fake).List())

	// The reapplied change is checked again against the reloaded users.
	require.NoError(t, a.Delete("a@example.com"))
	assert.ErrorIs(t, b.Update("a@example.com", RoleAdmin), ErrNotFound)
}

func TestObjectStore_SecondConflictFails(t *testing.T) {
	fake := objstoretest.New(t)
	s := newObjectStore(t, fake)
	fake.ConflictNext(2)
	assert.ErrorIs(t, s.Create("a@example.com", RoleView), ErrConflict)
	assert.Empty(t, s.List(), "memory unchanged after a failed save")
}

func TestObjectStore_RefreshSeesOtherStore(t *testing.T) {
	fake := objstoretest.New(t)
	a := newObjectStore(t, fake)
	b := newObjectStore(t, fake)
	require.NoError(t, a.Create("a@example.com", RoleView))

	_, ok := b.Lookup("a@example.com")
	assert.False(t, ok)
	require.NoError(t, b.Refresh(t.Context()))
	role, ok := b.Lookup("a@example.com")
	assert.True(t, ok)
	assert.Equal(t, RoleView, role)
	require.NoError(t, b.Refresh(t.Context()), "unchanged version is a no-op")
}

func TestObjectStore_UnreachableAtStartThenRecovers(t *testing.T) {
	fake := objstoretest.New(t)
	fake.SetObject("users.json", []byte(`{"users":[{"email":"a@example.com","role":"view"}]}`))
	fake.Fail(http.StatusServiceUnavailable)

	s := newObjectStore(t, fake)
	role, ok := s.Lookup(admin)
	assert.True(t, ok, "env admin can still sign in")
	assert.Equal(t, RoleAdmin, role)
	_, ok = s.Lookup("a@example.com")
	assert.False(t, ok)
	assert.ErrorIs(t, s.Create("b@example.com", RoleView), ErrNotLoaded)
	assert.ErrorIs(t, s.Delete("a@example.com"), ErrNotLoaded)
	assert.Error(t, s.Refresh(t.Context()))
	loaded, err := s.LoadState()
	assert.Error(t, err)
	assert.False(t, loaded)

	fake.Fail(0)
	require.NoError(t, s.Refresh(t.Context()))
	loaded, err = s.LoadState()
	assert.NoError(t, err)
	assert.True(t, loaded)
	_, ok = s.Lookup("a@example.com")
	assert.True(t, ok)
	require.NoError(t, s.Create("b@example.com", RoleView))
}

func TestObjectStore_BadObjectIsNotLoaded(t *testing.T) {
	fake := objstoretest.New(t)
	fake.SetObject("users.json", []byte("{"))
	s := newObjectStore(t, fake)
	assert.ErrorIs(t, s.Create("b@example.com", RoleView), ErrNotLoaded)
	assert.Error(t, s.Refresh(t.Context()))
}

func TestObjectStore_RefreshKeepsUsersOnError(t *testing.T) {
	fake := objstoretest.New(t)
	s := newObjectStore(t, fake)
	require.NoError(t, s.Create("a@example.com", RoleView))
	fake.SetObject("users.json", []byte(`{"users":[{"email":"bad","role":"view"}]}`))
	assert.ErrorIs(t, s.Refresh(t.Context()), ErrInvalidEmail)
	loaded, err := s.LoadState()
	assert.ErrorIs(t, err, ErrInvalidEmail, "shown on the settings page")
	assert.True(t, loaded, "the users in memory stay")
	_, ok := s.Lookup("a@example.com")
	assert.True(t, ok)
}

func TestObjectStore_SeedRace(t *testing.T) {
	fake := objstoretest.New(t)
	fake.ConflictNext(1) // another instance creates the object first
	s := newObjectStore(t, fake)
	require.NoError(t, s.Create("a@example.com", RoleView), "reloaded after the conflict")

	fake = objstoretest.New(t)
	fake.ConflictNext(2)
	s = newObjectStore(t, fake)
	assert.ErrorIs(t, s.Create("a@example.com", RoleView), ErrNotLoaded)
}

func TestObjectStore_BadAdmin(t *testing.T) {
	_, err := NewObjectStore(t.Context(), objstoretest.New(t).Client().Object("users.json"), "users.json", "nope", "")
	assert.ErrorIs(t, err, ErrInvalidEmail)
}

func TestObjectStore_DeletedWhileRunningKeepsUsers(t *testing.T) {
	fake := objstoretest.New(t)
	s := newObjectStore(t, fake)
	require.NoError(t, s.Create("a@example.com", RoleView))

	fake.DeleteObject("users.json")
	require.NoError(t, s.Refresh(t.Context()))
	_, ok := s.Lookup("a@example.com")
	assert.True(t, ok, "users kept in memory")
	stored, ok := fake.Object("users.json")
	require.True(t, ok, "object recreated from memory")
	assert.Contains(t, string(stored), "a@example.com")

	// Deleted, then a change before any refresh noticed.
	fake.DeleteObject("users.json")
	require.NoError(t, s.Create("b@example.com", RoleAdmin))
	want := []User{{Email: "a@example.com", Role: RoleView}, {Email: "b@example.com", Role: RoleAdmin}}
	assert.Equal(t, want, s.List())
	assert.Equal(t, want, newObjectStore(t, fake).List())
}

func newSeededStore(t *testing.T, b objstore.Backend, seedFile string) (*Store, error) {
	t.Helper()
	return NewObjectStore(t.Context(), b, "users.json", admin, seedFile)
}

func TestObjectStore_SeedsFromUsersFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "users.json")
	require.NoError(t, os.WriteFile(path, []byte(`{"users":[{"email":"A@example.com","role":"admin"}]}`), 0o600))
	fake := objstoretest.New(t)
	s, err := newSeededStore(t, fake.Client().Object("users.json"), path)
	require.NoError(t, err)
	want := []User{{Email: "a@example.com", Role: RoleAdmin}}
	assert.Equal(t, want, s.List())
	stored, _ := fake.Object("users.json")
	assert.Contains(t, string(stored), "a@example.com")

	// Later starts use the object, not the file.
	require.NoError(t, os.WriteFile(path, []byte(`{"users":[]}`), 0o600))
	s, err = newSeededStore(t, fake.Client().Object("users.json"), path)
	require.NoError(t, err)
	assert.Equal(t, want, s.List())
}

func TestObjectStore_SeedFileMissingMeansEmpty(t *testing.T) {
	fake := objstoretest.New(t)
	s, err := newSeededStore(t, fake.Client().Object("users.json"), filepath.Join(t.TempDir(), "none.json"))
	require.NoError(t, err)
	assert.Empty(t, s.List())
	_, ok := fake.Object("users.json")
	assert.True(t, ok)
	require.NoError(t, s.Create("b@example.com", RoleView), "loaded")
}

func TestObjectStore_InvalidSeedFileIsNotSeeded(t *testing.T) {
	path := filepath.Join(t.TempDir(), "users.json")
	require.NoError(t, os.WriteFile(path, []byte(`{"users":[{"email":"nope","role":"view"}]}`), 0o600))
	fake := objstoretest.New(t)
	s, err := newSeededStore(t, fake.Client().Object("users.json"), path)
	require.NoError(t, err)
	assert.ErrorIs(t, s.Create("b@example.com", RoleView), ErrNotLoaded)
	_, ok := fake.Object("users.json")
	assert.False(t, ok, "nothing seeded from an invalid file")
	_, err = s.LoadState()
	assert.ErrorContains(t, err, path, "the error names the file to fix")

	require.NoError(t, os.WriteFile(path, []byte(`{"users":[{"email":"c@example.com","role":"view"}]}`), 0o600))
	require.NoError(t, s.Refresh(t.Context()), "a refresh seeds once the file is fixed")
	_, ok = s.Lookup("c@example.com")
	assert.True(t, ok)
}

// missingOnce reports the object missing on its first Load, as if another
// instance seeds it between this one's GET and PUT.
type missingOnce struct {
	objstore.Backend
	done bool
}

func (m *missingOnce) Load(ctx context.Context) ([]byte, string, error) {
	if !m.done {
		m.done = true
		return nil, "", objstore.ErrNotFound
	}
	return m.Backend.Load(ctx)
}

func TestObjectStore_SeedConflictLoadsWinner(t *testing.T) {
	path := filepath.Join(t.TempDir(), "users.json")
	require.NoError(t, os.WriteFile(path, []byte(`{"users":[{"email":"mine@example.com","role":"view"}]}`), 0o600))
	fake := objstoretest.New(t)
	fake.SetObject("users.json", []byte(`{"users":[{"email":"winner@example.com","role":"admin"}]}`))
	s, err := newSeededStore(t, &missingOnce{Backend: fake.Client().Object("users.json")}, path)
	require.NoError(t, err)
	assert.Equal(t, []User{{Email: "winner@example.com", Role: RoleAdmin}}, s.List())
}

func TestObjectStore_EmptiedWhileRunningKeepsUsers(t *testing.T) {
	for name, body := range map[string]string{"empty": "", "whitespace": " \n\t"} {
		t.Run(name, func(t *testing.T) {
			fake := objstoretest.New(t)
			s := newObjectStore(t, fake)
			require.NoError(t, s.Create("a@example.com", RoleView))

			fake.SetObject("users.json", []byte(body))
			require.NoError(t, s.Refresh(t.Context()))
			_, ok := s.Lookup("a@example.com")
			assert.True(t, ok, "users kept in memory")
			stored, _ := fake.Object("users.json")
			assert.Contains(t, string(stored), "a@example.com", "written back from memory")
		})
	}
}
