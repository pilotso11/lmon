package config

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"lmon/objstore"
	"lmon/objstore/objstoretest"
)

const seedYAML = `monitoring:
  interval: 42
  disk:
    root:
      path: /
      threshold: 80
`

// storeLoader returns a loader on fake whose local config file holds content
// ("" means no local file).
func storeLoader(t *testing.T, fake *objstoretest.Server, content string) *Loader {
	t.Helper()
	dir := t.TempDir()
	if content != "" {
		require.NoError(t, os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(content), 0o600))
	}
	l := NewLoader("config.yaml", []string{dir})
	l.SetStore(fake.Client().Object("config.yaml"))
	return l
}

func TestStore_SeedsFromLocalFileOnce(t *testing.T) {
	fake := objstoretest.New(t)
	l := storeLoader(t, fake, seedYAML)
	cfg, err := loadAndSeed(t, l)
	require.NoError(t, err)
	assert.Equal(t, 42, cfg.Monitoring.Interval)
	stored, ok := fake.Object("config.yaml")
	require.True(t, ok)
	assert.Contains(t, string(stored), "interval: 42")
	assert.Contains(t, string(stored), "path: /")
	require.NoError(t, l.Ready())

	// Later starts ignore the local file.
	other := storeLoader(t, fake, "monitoring:\n  interval: 7\n")
	cfg, err = loadAndSeed(t, other)
	require.NoError(t, err)
	assert.Equal(t, 42, cfg.Monitoring.Interval)
}

func TestStore_SeedRace(t *testing.T) {
	fake := objstoretest.New(t)
	a := storeLoader(t, fake, "monitoring:\n  interval: 11\n")
	b := storeLoader(t, fake, "monitoring:\n  interval: 22\n")
	var wg sync.WaitGroup
	var ca, cb *Config
	var ea, eb error
	wg.Add(2)
	go func() { defer wg.Done(); ca, ea = loadAndSeed(t, a) }()
	go func() { defer wg.Done(); cb, eb = loadAndSeed(t, b) }()
	wg.Wait()
	require.NoError(t, ea)
	require.NoError(t, eb)
	assert.Equal(t, ca.Monitoring.Interval, cb.Monitoring.Interval, "both load the one seeded object")
	require.NoError(t, a.Ready())
	require.NoError(t, b.Ready())
}

func TestStore_NoLocalFileDoesNotSeed(t *testing.T) {
	fake := objstoretest.New(t)
	a := storeLoader(t, fake, "")
	cfg, err := loadAndSeed(t, a)
	require.NoError(t, err)
	assert.Equal(t, 60, cfg.Monitoring.Interval, "defaults")
	_, ok := fake.Object("config.yaml")
	assert.False(t, ok, "no local file: nothing to seed")
	require.NoError(t, a.Ready())
	changed, err := a.Changed(t.Context())
	require.NoError(t, err)
	assert.False(t, changed, "still missing is not a change")

	// An instance with a local file still seeds.
	b := storeLoader(t, fake, seedYAML)
	cfg, err = loadAndSeed(t, b)
	require.NoError(t, err)
	assert.Equal(t, 42, cfg.Monitoring.Interval)
	stored, ok := fake.Object("config.yaml")
	require.True(t, ok)
	assert.Contains(t, string(stored), "interval: 42")

	changed, err = a.Changed(t.Context())
	require.NoError(t, err)
	assert.True(t, changed)
	cfg, err = a.Reload(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 42, cfg.Monitoring.Interval)
}

func TestStore_NoLocalFileFirstSaveCreates(t *testing.T) {
	fake := objstoretest.New(t)
	a := storeLoader(t, fake, "")
	cfg, err := a.Load()
	require.NoError(t, err)
	cfg.Monitoring.Interval = 9
	require.NoError(t, a.Save(cfg))
	stored, ok := fake.Object("config.yaml")
	require.True(t, ok)
	assert.Contains(t, string(stored), "interval: 9")

	// If someone seeded first, the create-only save conflicts.
	fake2 := objstoretest.New(t)
	b := storeLoader(t, fake2, "")
	cfg, err = b.Load()
	require.NoError(t, err)
	fake2.SetObject("config.yaml", []byte(seedYAML))
	assert.ErrorIs(t, b.Save(cfg), ErrConflict)
}

func TestStore_SaveAndReload(t *testing.T) {
	fake := objstoretest.New(t)
	a := storeLoader(t, fake, seedYAML)
	cfg, err := a.Load()
	require.NoError(t, err)

	b := storeLoader(t, fake, "")
	_, err = b.Load()
	require.NoError(t, err)
	changed, err := b.Changed(t.Context())
	require.NoError(t, err)
	assert.False(t, changed)

	cfg.Monitoring.Interval = 5
	cfg.Monitoring.Ping["gw"] = PingConfig{Address: "10.0.0.1", Timeout: 100, AmberThreshold: 50}
	require.NoError(t, a.Save(cfg))
	changed, err = a.Changed(t.Context())
	require.NoError(t, err)
	assert.False(t, changed, "own save is not a change")

	changed, err = b.Changed(t.Context())
	require.NoError(t, err)
	assert.True(t, changed)
	got, err := b.Reload(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 5, got.Monitoring.Interval)
	assert.Equal(t, "10.0.0.1", got.Monitoring.Ping["gw"].Address)
	assert.Contains(t, got.Monitoring.Disk, "root")
}

func TestStore_SaveConflict(t *testing.T) {
	fake := objstoretest.New(t)
	a := storeLoader(t, fake, seedYAML)
	b := storeLoader(t, fake, "")
	ca, err := a.Load()
	require.NoError(t, err)
	cb, err := b.Load()
	require.NoError(t, err)

	require.NoError(t, a.Save(ca))
	assert.ErrorIs(t, b.Save(cb), ErrConflict)

	_, err = b.Reload(t.Context())
	require.NoError(t, err)
	require.NoError(t, b.Save(cb))
}

func TestStore_UnreachableAtStartThenRecovers(t *testing.T) {
	fake := objstoretest.New(t)
	fake.SetObject("config.yaml", []byte("monitoring:\n  interval: 77\n"))
	fake.Fail(http.StatusServiceUnavailable)

	l := storeLoader(t, fake, seedYAML)
	cfg, err := l.Load()
	require.NoError(t, err, "falls back to the local file")
	assert.Equal(t, 42, cfg.Monitoring.Interval)
	assert.ErrorIs(t, l.Ready(), ErrNotLoaded)
	assert.ErrorIs(t, l.Save(cfg), ErrNotLoaded)
	_, err = l.Changed(t.Context())
	assert.Error(t, err)
	_, err = l.Reload(t.Context())
	assert.Error(t, err)

	fake.Fail(0)
	changed, err := l.Changed(t.Context())
	require.NoError(t, err)
	assert.True(t, changed, "not loaded counts as changed")
	cfg, err = l.Reload(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 77, cfg.Monitoring.Interval)
	require.NoError(t, l.Ready())
	require.NoError(t, l.Save(cfg))
}

func TestStore_BadStoredYAMLFallsBack(t *testing.T) {
	fake := objstoretest.New(t)
	bad := []byte("monitoring: [\n")
	fake.SetObject("config.yaml", bad)
	l := storeLoader(t, fake, seedYAML)
	cfg, err := l.Load()
	require.NoError(t, err)
	assert.Equal(t, 42, cfg.Monitoring.Interval, "runs on the local file")

	// The store is reachable, so a change may replace the unusable object.
	require.NoError(t, l.Ready())
	assert.Equal(t, objstoretest.ETag(bad), l.Version())
	changed, err := l.Changed(t.Context())
	require.NoError(t, err)
	assert.False(t, changed, "the same unusable object is not retried every tick")
	fake.SetObject("config.yaml", []byte("monitoring: [ still bad\n"))
	changed, err = l.Changed(t.Context())
	require.NoError(t, err)
	assert.True(t, changed, "a new version is tried")
	fake.SetObject("config.yaml", bad)

	cfg.Monitoring.Interval = 43
	require.NoError(t, l.Save(cfg))
	stored, _ := fake.Object("config.yaml")
	assert.Contains(t, string(stored), "interval: 43")
	changed, err = l.Changed(t.Context())
	require.NoError(t, err)
	assert.False(t, changed, "usable again after the save")
}

func TestStore_UseLocalFile(t *testing.T) {
	fake := objstoretest.New(t)
	fake.SetObject("config.yaml", []byte("monitoring:\n  interval: 77\n"))
	l := storeLoader(t, fake, seedYAML)
	cfg, err := l.Load()
	require.NoError(t, err)
	require.Equal(t, 77, cfg.Monitoring.Interval)
	version := l.Version()

	// The caller could not apply what the store holds.
	cfg, err = l.UseLocalFile(errors.New("rejected"))
	require.NoError(t, err)
	assert.Equal(t, 42, cfg.Monitoring.Interval)
	require.NoError(t, l.Ready())
	assert.Equal(t, version, l.Version())
	changed, err := l.Changed(t.Context())
	require.NoError(t, err)
	assert.False(t, changed, "retried only when the stored version changes")

	plain := NewLoader("config.yaml", []string{t.TempDir()})
	_, err = plain.UseLocalFile(errors.New("x"))
	assert.Error(t, err, "only with a store")
}

func TestStore_BadLocalFileCannotSeed(t *testing.T) {
	fake := objstoretest.New(t)
	l := storeLoader(t, fake, "monitoring: [\n")
	_, err := l.Load()
	assert.Error(t, err)
	_, ok := fake.Object("config.yaml")
	assert.False(t, ok)
}

func TestStore_EnvSecretsNotWritten(t *testing.T) {
	t.Setenv("LMON_WEBHOOK_URL", "https://hooks.example/secret-token")
	t.Setenv("LMON_DATABASE_URL", "postgres://u:secret-pass@db/lmon")
	fake := objstoretest.New(t)
	l := storeLoader(t, fake, "webhook:\n  url: https://hooks.example/from-file\n")
	cfg, err := l.Load()
	require.NoError(t, err)
	assert.Equal(t, "https://hooks.example/secret-token", cfg.Webhook.URL)
	require.NoError(t, l.Save(cfg))

	stored, _ := fake.Object("config.yaml")
	assert.NotContains(t, string(stored), "secret-token")
	assert.NotContains(t, string(stored), "secret-pass")
	assert.NotContains(t, string(stored), "from-file", "file URLs are not seeded either")
}

func TestStore_ChangedWhenObjectDeleted(t *testing.T) {
	fake := objstoretest.New(t)
	l := storeLoader(t, fake, seedYAML)
	_, err := l.Load()
	require.NoError(t, err)
	// Simulate a different object by writing new content.
	fake.SetObject("config.yaml", []byte("monitoring:\n  interval: 3\n"))
	changed, err := l.Changed(t.Context())
	require.NoError(t, err)
	assert.True(t, changed)
}

func TestFileMode_NoStore(t *testing.T) {
	l := NewLoader("config.yaml", []string{t.TempDir()})
	_, err := l.Load()
	require.NoError(t, err)
	assert.NoError(t, l.Ready())
	changed, err := l.Changed(t.Context())
	require.NoError(t, err)
	assert.False(t, changed)
	cfg, err := l.Reload(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 60, cfg.Monitoring.Interval)
}

// notFoundOnce reports the object as missing on its first Load, as if another
// instance seeds it between our GET and our PUT.
type notFoundOnce struct {
	Backend interface {
		Load(context.Context) ([]byte, string, error)
		Save(context.Context, []byte, string) (string, error)
	}
	done bool
}

func (n *notFoundOnce) Load(ctx context.Context) ([]byte, string, error) {
	if !n.done {
		n.done = true
		return nil, "", objstore.ErrNotFound
	}
	return n.Backend.Load(ctx)
}

func (n *notFoundOnce) Save(ctx context.Context, d []byte, v string) (string, error) {
	return n.Backend.Save(ctx, d, v)
}

func TestStore_SeedConflictLoadsOther(t *testing.T) {
	fake := objstoretest.New(t)
	fake.SetObject("config.yaml", []byte("monitoring:\n  interval: 99\n"))
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(seedYAML), 0o600))
	l := NewLoader("config.yaml", []string{dir})
	l.SetStore(&notFoundOnce{Backend: fake.Client().Object("config.yaml")})
	cfg, err := loadAndSeed(t, l)
	require.NoError(t, err)
	assert.Equal(t, 99, cfg.Monitoring.Interval)
	require.NoError(t, l.Ready())
}

func TestStore_SnapshotRestore(t *testing.T) {
	fake := objstoretest.New(t)
	a := storeLoader(t, fake, seedYAML)
	_, err := a.Load()
	require.NoError(t, err)
	snap := a.Snapshot()

	otherInstanceSave(t, fake, 5)
	_, err = a.Reload(t.Context())
	require.NoError(t, err)
	changed, err := a.Changed(t.Context())
	require.NoError(t, err)
	require.False(t, changed)

	// The caller could not use what it reloaded: put the loader back.
	a.Restore(snap)
	changed, err = a.Changed(t.Context())
	require.NoError(t, err)
	assert.True(t, changed, "the next refresh tries again")

	notLoaded := storeLoader(t, fake, "")
	assert.ErrorIs(t, func() error { notLoaded.Restore(State{}); return notLoaded.Ready() }(), ErrNotLoaded)
}

func otherInstanceSave(t *testing.T, fake *objstoretest.Server, interval int) {
	t.Helper()
	l := storeLoader(t, fake, "")
	cfg, err := l.Load()
	require.NoError(t, err)
	cfg.Monitoring.Interval = interval
	require.NoError(t, l.Save(cfg))
}

func TestStore_DeletedWhileRunningIsNotReseeded(t *testing.T) {
	fake := objstoretest.New(t)
	l := storeLoader(t, fake, seedYAML)
	cfg, err := l.Load()
	require.NoError(t, err)
	cfg.Monitoring.Interval = 13 // a change made at runtime
	require.NoError(t, l.Save(cfg))

	fake.DeleteObject("config.yaml")
	changed, err := l.Changed(t.Context())
	require.NoError(t, err)
	require.True(t, changed)
	_, err = l.Reload(t.Context())
	assert.ErrorIs(t, err, ErrStoredMissing, "nothing to apply: the caller keeps its running config")
	_, ok := fake.Object("config.yaml")
	assert.False(t, ok, "not reseeded from the local file")

	changed, err = l.Changed(t.Context())
	require.NoError(t, err)
	assert.False(t, changed, "noticed once")

	cfg.Monitoring.Interval = 14
	require.NoError(t, l.Save(cfg), "the next save recreates it from the running config")
	stored, ok := fake.Object("config.yaml")
	require.True(t, ok)
	assert.Contains(t, string(stored), "interval: 14")
}

func TestStore_ReloadReportsUnusableStoredConfig(t *testing.T) {
	fake := objstoretest.New(t)
	l := storeLoader(t, fake, seedYAML)
	cfg, err := l.Load()
	require.NoError(t, err)
	bad := []byte("monitoring: [\n")
	fake.SetObject("config.yaml", bad)

	_, err = l.Reload(t.Context())
	var unusable *BadStoredError
	require.ErrorAs(t, err, &unusable)
	assert.Equal(t, objstoretest.ETag(bad), unusable.Version)
	assert.ErrorIs(t, l.Save(cfg), ErrConflict, "loader unchanged by the failed reload")

	l.UseVersion(unusable.Version)
	require.NoError(t, l.Save(cfg), "overwrites the unusable object")
	assert.Equal(t, l.Version(), objstoretest.ETag(mustObject(t, fake)))
}

func mustObject(t *testing.T, fake *objstoretest.Server) []byte {
	t.Helper()
	data, ok := fake.Object("config.yaml")
	require.True(t, ok)
	return data
}

func TestStore_SeedLeavesSecretURLsLocal(t *testing.T) {
	fake := objstoretest.New(t)
	local := seedYAML + `webhook:
  enabled: true
  url: https://hooks.example/file-token
database:
  url: postgres://u:file-pass@db/lmon
  retention_days: 3
`
	l := storeLoader(t, fake, local)
	cfg, err := loadAndSeed(t, l)
	require.NoError(t, err)
	assert.Equal(t, "https://hooks.example/file-token", cfg.Webhook.URL, "this node still uses the file's URLs")
	assert.Equal(t, "postgres://u:file-pass@db/lmon", cfg.Database.URL)

	stored := string(mustObject(t, fake))
	assert.NotContains(t, stored, "file-token")
	assert.NotContains(t, stored, "file-pass")
	assert.Contains(t, stored, "interval: 42", "everything else is seeded")
	assert.Contains(t, stored, "retention_days: 3")

	// Saves keep them out too.
	cfg.Monitoring.Interval = 5
	require.NoError(t, l.Save(cfg))
	stored = string(mustObject(t, fake))
	assert.NotContains(t, stored, "file-token")
	assert.NotContains(t, stored, "file-pass")

	// A URL set in the UI is not a local secret: it is stored.
	cfg.Webhook.URL = "https://hooks.example/from-ui"
	require.NoError(t, l.Save(cfg))
	assert.Contains(t, string(mustObject(t, fake)), "https://hooks.example/from-ui")
	other := storeLoader(t, fake, "")
	got, err := loadAndSeed(t, other)
	require.NoError(t, err)
	assert.Equal(t, "https://hooks.example/from-ui", got.Webhook.URL)
}

const secretLocal = seedYAML + `webhook:
  enabled: true
  url: https://hooks.example/file-token
database:
  url: postgres://u:file-pass@db/lmon
`

func TestStore_FallbackSaveKeepsLocalSecretsOut(t *testing.T) {
	fake := objstoretest.New(t)
	fake.SetObject("config.yaml", []byte("monitoring: [\n")) // unusable: runs on the local file
	l := storeLoader(t, fake, secretLocal)
	cfg, err := l.Load()
	require.NoError(t, err)
	require.Equal(t, "https://hooks.example/file-token", cfg.Webhook.URL)

	cfg.Monitoring.Interval = 9
	require.NoError(t, l.Save(cfg))
	stored := string(mustObject(t, fake))
	assert.Contains(t, stored, "interval: 9")
	assert.NotContains(t, stored, "file-token")
	assert.NotContains(t, stored, "file-pass")
}

func TestStore_EmptyStoredURLUsesLocalValue(t *testing.T) {
	fake := objstoretest.New(t)
	fake.SetObject("config.yaml", []byte("webhook:\n  enabled: true\n  url: \"\"\n"))
	l := storeLoader(t, fake, secretLocal)
	cfg, err := l.Load()
	require.NoError(t, err)
	assert.Equal(t, "https://hooks.example/file-token", cfg.Webhook.URL)
	require.NoError(t, l.Save(cfg))
	stored := string(mustObject(t, fake))
	assert.NotContains(t, stored, "url:", "neither the local nor an empty URL is written")
}

func TestStore_UseLocalFileNeedsAStoreRead(t *testing.T) {
	fake := objstoretest.New(t)
	fake.Fail(http.StatusServiceUnavailable)
	l := storeLoader(t, fake, seedYAML)
	_, err := l.Load() // unreachable: falls back, not loaded
	require.NoError(t, err)
	_, err = l.UseLocalFile(errors.New("rejected"))
	assert.Error(t, err, "nothing was read from the store, so nothing is unusable")
	assert.ErrorIs(t, l.Ready(), ErrNotLoaded, "still refuses changes")
}

func TestStore_SeedThatFailsDecodeIsNotWritten(t *testing.T) {
	fake := objstoretest.New(t)
	l := storeLoader(t, fake, "monitoring:\n  interval: not-a-number\n") // parses, can't decode
	_, err := l.Load()
	assert.Error(t, err)
	_, ok := fake.Object("config.yaml")
	assert.False(t, ok, "a seed this node can't decode never reaches the store")
}

func TestStore_SeedIsWrittenOnlyBySeed(t *testing.T) {
	fake := objstoretest.New(t)
	l := storeLoader(t, fake, seedYAML)
	cfg, err := l.Load()
	require.NoError(t, err)
	assert.Equal(t, 42, cfg.Monitoring.Interval)
	_, ok := fake.Object("config.yaml")
	assert.False(t, ok, "Load does not write: the caller has not applied the seed yet")

	theirs, err := l.Seed(t.Context())
	require.NoError(t, err)
	assert.Nil(t, theirs)
	assert.Contains(t, string(mustObject(t, fake)), "interval: 42")
	changed, err := l.Changed(t.Context())
	require.NoError(t, err)
	assert.False(t, changed)
	theirs, err = l.Seed(t.Context())
	require.NoError(t, err)
	assert.Nil(t, theirs, "nothing pending any more")
}

// loadAndSeed loads as lmon starts: Load, then Seed once the config runs.
// If another instance seeded first, it returns that config.
func loadAndSeed(t *testing.T, l *Loader) (*Config, error) {
	t.Helper()
	cfg, err := l.Load()
	if err != nil {
		return nil, err
	}
	theirs, err := l.Seed(t.Context())
	if err != nil {
		return nil, err
	}
	if theirs != nil {
		return theirs, nil
	}
	return cfg, nil
}

func TestStore_SetFromUI(t *testing.T) {
	fake := objstoretest.New(t)
	l := storeLoader(t, fake, secretLocal)
	cfg, err := loadAndSeed(t, l)
	require.NoError(t, err)

	// Equal to the local file's URL, but set in the UI: written.
	l.SetFromUI("webhook.url", cfg.Webhook.URL)
	require.NoError(t, l.Save(cfg))
	assert.Contains(t, string(mustObject(t, fake)), "file-token")

	// The mark stays after a Save, so a retried change still writes it over
	// what another instance stored, until the change ends.
	assert.Equal(t, cfg.Webhook.URL, l.storedSecret("webhook.url", cfg.Webhook.URL, "https://hooks.example/other"))
	l.ClearFromUI()
	assert.Equal(t, "https://hooks.example/other", l.storedSecret("webhook.url", cfg.Webhook.URL, "https://hooks.example/other"),
		"after the change the local file value is not written")

	// A value from the environment is never written, even if set in the UI.
	t.Setenv("LMON_WEBHOOK_URL", "https://hooks.example/env-token")
	cfg.Webhook.URL = "https://hooks.example/env-token"
	l.SetFromUI("webhook.url", cfg.Webhook.URL)
	require.NoError(t, l.Save(cfg))
	stored := string(mustObject(t, fake))
	assert.NotContains(t, stored, "env-token")
	assert.Contains(t, stored, "file-token", "the store keeps its own value")
}

func TestStore_DefaultURLWrittenOnlyFromUI(t *testing.T) {
	fake := objstoretest.New(t)
	l := storeLoader(t, fake, secretLocal)
	cfg, err := loadAndSeed(t, l)
	require.NoError(t, err)
	cfg.Webhook.URL = defaultWebhookURL
	require.NoError(t, l.Save(cfg))
	assert.NotContains(t, string(mustObject(t, fake)), defaultWebhookURL, "a default nobody set is not written")

	l.SetFromUI("webhook.url", cfg.Webhook.URL)
	require.NoError(t, l.Save(cfg))
	assert.Contains(t, string(mustObject(t, fake)), defaultWebhookURL, "set in the UI: written")
}
