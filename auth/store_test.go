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
		"not json":  "{",
		"bad role":  `{"users":[{"email":"a@example.com","role":"owner"}]}`,
		"bad email": `{"users":[{"email":"nope","role":"view"}]}`,
		"duplicate": `{"users":[{"email":"a@example.com","role":"view"},{"email":"A@example.com","role":"admin"}]}`,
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
	assert.ErrorIs(t, s.Create(`"ops,team"@example.com`, RoleView), ErrInvalidEmail)
	assert.ErrorIs(t, s.Create("a@example.com", Role("owner")), ErrInvalidRole)
	assert.ErrorIs(t, s.Create(admin, RoleView), ErrProtected)
	assert.ErrorIs(t, s.Update(admin, RoleView), ErrProtected)
	assert.ErrorIs(t, s.Delete(admin), ErrProtected)
}

func TestNewStore_EmptyFileMeansNoUsers(t *testing.T) {
	path := filepath.Join(t.TempDir(), "users.json")
	require.NoError(t, os.WriteFile(path, nil, 0o600))
	s, err := NewStore(path, admin)
	require.NoError(t, err)
	assert.Empty(t, s.List())
}

func TestNewStore_FileEntryForEnvAdminIsIgnored(t *testing.T) {
	path := filepath.Join(t.TempDir(), "users.json")
	body := `{"users":[{"email":"admin@example.com","role":"view"},{"email":"a@example.com","role":"view"}]}`
	require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
	s, err := NewStore(path, admin)
	require.NoError(t, err)
	role, _ := s.Lookup(admin)
	assert.Equal(t, RoleAdmin, role)
	assert.Equal(t, []User{{Email: "a@example.com", Role: RoleView}}, s.List())
}

func TestStore_LookupUnknown(t *testing.T) {
	s, _ := newTestStore(t)
	_, ok := s.Lookup("someone@example.com")
	assert.False(t, ok)
	_, ok = s.Lookup("")
	assert.False(t, ok)
}

func TestNewStore_UnwritablePathFailsAtStartup(t *testing.T) {
	// A regular file where the directory should be: lmon can't create users.json.
	blocker := filepath.Join(t.TempDir(), "not-a-dir")
	require.NoError(t, os.WriteFile(blocker, nil, 0o600))
	_, err := NewStore(filepath.Join(blocker, "users.json"), admin)
	assert.Error(t, err)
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
