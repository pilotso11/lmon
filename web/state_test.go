package web

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"lmon/auth"
	"lmon/common"
	"lmon/config"
	"lmon/monitors"
	"lmon/monitors/mapper"
	"lmon/objstore/objstoretest"
)

const stateSeed = `monitoring:
  interval: 60
  disk:
    root:
      path: /
      threshold: 80
`

// startStateServer starts a server whose config lives in fake.
func startStateServer(ctx context.Context, t *testing.T, fake *objstoretest.Server) *Server {
	t.Helper()
	t.Setenv("LMON_WEB_PORT", "0")
	t.Setenv("LMON_WEB_HOST", "127.0.0.1")
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(stateSeed), 0o600))
	l := config.NewLoader("config.yaml", []string{dir})
	l.SetStore(fake.Client().Object("config.yaml"))
	cfg, err := l.Load()
	require.NoError(t, err)
	mon := monitors.NewService(ctx, 10*time.Millisecond, 10*time.Millisecond, monitors.NewMockPush().Push)
	s, err := NewServerWithContext(ctx, cfg, l, mon, mapper.NewMapper(NewMockImplementations(&MockWebhookHandler{})))
	require.NoError(t, err)
	return s
}

// otherInstance loads the shared config, changes it and saves it, as a second lmon would.
func otherInstance(t *testing.T, fake *objstoretest.Server, change func(*config.Config)) {
	t.Helper()
	l := config.NewLoader("config.yaml", []string{t.TempDir()})
	l.SetStore(fake.Client().Object("config.yaml"))
	cfg, err := l.Load()
	require.NoError(t, err)
	change(cfg)
	require.NoError(t, l.Save(cfg))
}

func TestRefreshAppliesOtherInstanceChange(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	fake := objstoretest.New(t)
	s := startStateServer(ctx, t, fake)
	require.NotNil(t, s.monitor.Get("disk_root"))

	otherInstance(t, fake, func(c *config.Config) {
		delete(c.Monitoring.Disk, "root")
		c.Monitoring.Disk["data"] = config.DiskConfig{Path: "/data", Threshold: 70}
	})

	s.refreshState(ctx)
	assert.Nil(t, s.monitor.Get("disk_root"), "removed monitor is removed")
	assert.NotNil(t, s.monitor.Get("disk_data"))
	s.mu.Lock()
	assert.Contains(t, s.config.Monitoring.Disk, "data")
	s.mu.Unlock()
}

func TestStateRefreshLoop(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	fake := objstoretest.New(t)
	s := startStateServer(ctx, t, fake)
	s.StartStateRefresh(ctx, 10*time.Millisecond)

	otherInstance(t, fake, func(c *config.Config) {
		c.Monitoring.Disk["data"] = config.DiskConfig{Path: "/data", Threshold: 70}
	})
	assert.Eventually(t, func() bool { return s.monitor.Get("disk_data") != nil }, 2*time.Second, 10*time.Millisecond)
}

func TestUIChangeRetriedAfterConflict(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	fake := objstoretest.New(t)
	s := startStateServer(ctx, t, fake)
	s.Start(ctx)

	otherInstance(t, fake, func(c *config.Config) {
		c.Monitoring.Disk["other"] = config.DiskConfig{Path: "/other", Threshold: 70}
	})

	res, body := PostTestRequest(ctx, t, s, "/api/config/disk/mine", config.DiskConfig{Path: "/mine", Threshold: 75})
	require.Equal(t, http.StatusOK, res.StatusCode, body)

	assert.NotNil(t, s.monitor.Get("disk_other"), "the other instance's change was applied")
	assert.NotNil(t, s.monitor.Get("disk_mine"))
	stored, _ := fake.Object("config.yaml")
	assert.Contains(t, string(stored), "/other")
	assert.Contains(t, string(stored), "/mine")
}

func TestUIChangeSecondConflictIs409(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	fake := objstoretest.New(t)
	s := startStateServer(ctx, t, fake)
	s.Start(ctx)

	fake.ConflictNext(2)
	res, _ := PostTestRequest(ctx, t, s, "/api/config/interval", map[string]int{"Interval": 30})
	assert.Equal(t, http.StatusConflict, res.StatusCode)
}

func TestUIChangeRefusedWhenStoreNotLoaded(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	fake := objstoretest.New(t)
	fake.Fail(http.StatusServiceUnavailable)
	s := startStateServer(ctx, t, fake)
	s.Start(ctx)

	res, body := PostTestRequest(ctx, t, s, "/api/config/disk/mine", config.DiskConfig{Path: "/mine", Threshold: 75})
	assert.Equal(t, http.StatusServiceUnavailable, res.StatusCode)
	assert.Contains(t, body, "state store is unavailable")
	assert.Nil(t, s.monitor.Get("disk_mine"), "refused before it was applied")

	fake.Fail(0)
	s.refreshState(ctx)
	res, _ = PostTestRequest(ctx, t, s, "/api/config/disk/mine", config.DiskConfig{Path: "/mine", Threshold: 75})
	assert.Equal(t, http.StatusOK, res.StatusCode)
}

func TestUIDeleteRetriedAfterConflict(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	fake := objstoretest.New(t)
	s := startStateServer(ctx, t, fake)
	s.Start(ctx)

	otherInstance(t, fake, func(c *config.Config) { c.Monitoring.Interval = 15 })
	res, body := DeleteTestRequest(ctx, t, s, "/api/config/disk/root")
	require.Equal(t, http.StatusOK, res.StatusCode, body)
	stored, _ := fake.Object("config.yaml")
	assert.NotContains(t, string(stored), "root")
	assert.Contains(t, string(stored), "interval: 15")
}

func TestUIWebhookRetriedAfterConflict(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	fake := objstoretest.New(t)
	s := startStateServer(ctx, t, fake)
	s.Start(ctx)

	otherInstance(t, fake, func(c *config.Config) { c.Webhook.URL = "https://hooks.example/new" })
	res, body := PostTestRequest(ctx, t, s, "/api/config/webhook", config.WebhookConfig{Enabled: false})
	require.Equal(t, http.StatusOK, res.StatusCode, body)
	stored, _ := fake.Object("config.yaml")
	assert.Contains(t, string(stored), "https://hooks.example/new", "kept the other instance's URL")
}

func TestUIWebhookLocalURLRetriedAfterConflict(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	const local, other = "https://hooks.example/local", "https://hooks.example/other"
	fake := objstoretest.New(t)
	fake.SetObject("config.yaml", []byte(stateSeed))
	s, err := startStateServerWith(ctx, t, fake, stateSeed+"webhook:\n  url: "+local+"\n", nil)
	require.NoError(t, err)
	s.Start(ctx)

	otherInstance(t, fake, func(c *config.Config) { c.Webhook.URL = other })
	res, body := PostTestRequest(ctx, t, s, "/api/config/webhook", config.WebhookConfig{Enabled: true, URL: local})
	require.Equal(t, http.StatusOK, res.StatusCode, body)
	stored := string(mustStored(t, fake))
	assert.Contains(t, stored, "url: "+local, "the retried save still writes the URL set in the UI")
	assert.NotContains(t, stored, other)
}

func TestUIDefaultWebhookURLStoredAfterConflict(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	fake := objstoretest.New(t)
	s := startStateServer(ctx, t, fake)
	s.Start(ctx)
	s.mu.Lock()
	defaultURL := s.config.Webhook.URL // stateSeed sets no URL, so this is the default
	s.mu.Unlock()
	require.NotEmpty(t, defaultURL)

	otherInstance(t, fake, func(c *config.Config) { c.Webhook.URL = "https://hooks.example/other" })
	res, body := PostTestRequest(ctx, t, s, "/api/config/webhook", config.WebhookConfig{Enabled: true, URL: defaultURL})
	require.Equal(t, http.StatusOK, res.StatusCode, body)
	assert.Contains(t, string(mustStored(t, fake)), "url: "+defaultURL)
}

func TestRefreshReloadsUsers(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	fake := objstoretest.New(t)
	s := startStateServer(ctx, t, fake)
	a, err := auth.NewObjectStore(ctx, fake.Client().Object("users.json"), "users.json", testAdmin, "")
	require.NoError(t, err)
	b, err := auth.NewObjectStore(ctx, fake.Client().Object("users.json"), "users.json", testAdmin, "")
	require.NoError(t, err)
	s.SetAuth(b)

	require.NoError(t, a.Create("new@example.com", auth.RoleView))
	s.refreshState(ctx)
	_, ok := b.Lookup("new@example.com")
	assert.True(t, ok)
}

func TestRefreshErrorsKeepRunningConfig(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	fake := objstoretest.New(t)
	s := startStateServer(ctx, t, fake)

	s.refreshState(ctx) // unchanged: nothing to do
	require.NotNil(t, s.monitor.Get("disk_root"))

	fake.Fail(http.StatusServiceUnavailable)
	s.refreshState(ctx)
	assert.NotNil(t, s.monitor.Get("disk_root"))

	// A stored config the server can't apply is logged and not used.
	fake.Fail(0)
	fake.SetObject("config.yaml", []byte("monitoring: [\n"))
	s.refreshState(ctx)
	assert.NotNil(t, s.monitor.Get("disk_root"))
}

func TestRefreshWebAddressChangeNeedsRestart(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	fake := objstoretest.New(t)
	s := startStateServer(ctx, t, fake)
	t.Setenv("LMON_WEB_PORT", "")
	t.Setenv("LMON_WEB_HOST", "")
	otherInstance(t, fake, func(c *config.Config) { c.Web.Port = 9999 })
	s.refreshState(ctx)
	s.mu.Lock()
	defer s.mu.Unlock()
	assert.Equal(t, 0, s.config.Web.Port, "startup value kept until a restart")
}

func TestUIChangeReloadFailsAfterConflict(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	fake := objstoretest.New(t)
	s := startStateServer(ctx, t, fake)
	s.Start(ctx)

	fake.ConflictNext(1)
	fake.FailMethod(http.MethodGet, http.StatusServiceUnavailable) // the reload can't read the store
	res, _ := PostTestRequest(ctx, t, s, "/api/config/interval", map[string]int{"Interval": 30})
	assert.Equal(t, http.StatusInternalServerError, res.StatusCode)
	fake.Fail(0)
	cfg := s.runningConfig()
	assert.Equal(t, 60, cfg.Monitoring.Interval, "change undone")
}

func TestRefreshRejectedConfigLeavesNodeUnchanged(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	fake := objstoretest.New(t)
	s := startStateServer(ctx, t, fake)

	otherInstance(t, fake, func(c *config.Config) {
		delete(c.Monitoring.Disk, "root")
		c.Monitoring.Disk["new"] = config.DiskConfig{Path: "/new", Threshold: 70}
		c.Monitoring.Ping["bad"] = config.PingConfig{Address: "10.0.0.1"} // no amberThreshold: rejected
	})

	var buf common.AtomicWriter
	prev := log.Writer()
	log.SetOutput(&buf)
	for range 3 { // the rejected version is tried once, not every tick
		s.refreshState(ctx)
		assert.NotNil(t, s.monitor.Get("disk_root"), "old monitors kept")
		assert.Nil(t, s.monitor.Get("disk_new"), "nothing from the rejected config applied")
		s.mu.Lock()
		assert.Contains(t, s.config.Monitoring.Disk, "root")
		assert.NotContains(t, s.config.Monitoring.Ping, "bad")
		s.mu.Unlock()
		changed, err := s.loader.Changed(ctx)
		require.NoError(t, err)
		assert.False(t, changed, "the rejected version is remembered")
	}
	log.SetOutput(prev)
	assert.Equal(t, 1, strings.Count(buf.String(), "missing required amberThreshold"), "logged once: %s", buf.String())

	// Once the stored config is fixed, the next refresh applies it.
	otherInstance(t, fake, func(c *config.Config) { delete(c.Monitoring.Ping, "bad") })
	s.refreshState(ctx)
	assert.Nil(t, s.monitor.Get("disk_root"))
	assert.NotNil(t, s.monitor.Get("disk_new"))
}

// TestSlowStoreDoesNotBlockReads checks that no store request is made while
// s.mu is held: reads and webhooks must not wait for a slow save or refresh.
func TestSlowStoreDoesNotBlockReads(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	fake := objstoretest.New(t)
	s := startStateServer(ctx, t, fake)
	s.Start(ctx)
	s.mu.Lock()
	s.config.Webhook.Enabled = false // SendWebhook only takes the lock
	s.mu.Unlock()

	const delay = 600 * time.Millisecond
	fast := func(name string) {
		t.Helper()
		start := time.Now()
		res, _ := GetTestRequest(ctx, t, s, "/api/items")
		assert.Equal(t, http.StatusOK, res.StatusCode)
		start2 := time.Now()
		s.SendWebhook("test")
		assert.Less(t, time.Since(start2), delay/3, "%s: SendWebhook waited", name)
		assert.Less(t, time.Since(start), delay/2, "%s: GET /api/items waited", name)
	}
	waitForRequest := func(want int) {
		t.Helper()
		require.Eventually(t, func() bool { return fake.Requests() >= want }, 2*time.Second, time.Millisecond)
	}

	// A UI save in flight.
	fake.Delay(delay)
	done := make(chan struct{})
	before := fake.Requests()
	go func() {
		defer close(done)
		body := bytes.NewBufferString(`{"Interval":30}`)
		res, err := http.Post(s.ServerUrl+"/api/config/interval", "application/json", body)
		if err == nil {
			_ = res.Body.Close()
		}
	}()
	waitForRequest(before + 1) // the PUT
	fast("save")
	<-done

	// A refresh in flight.
	fake.Delay(0)
	otherInstance(t, fake, func(c *config.Config) { c.Monitoring.Interval = 20 })
	fake.Delay(delay)
	done = make(chan struct{})
	before = fake.Requests()
	go func() {
		defer close(done)
		s.refreshState(ctx)
	}()
	waitForRequest(before + 2) // Changed's GET, then Reload's GET
	fast("refresh")
	<-done
}

func TestUIChangeRevertedWhenSaveFails(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	fake := objstoretest.New(t)
	s := startStateServer(ctx, t, fake)
	s.Start(ctx)
	storedBefore, _ := fake.Object("config.yaml")

	fake.Fail(http.StatusInternalServerError)
	res, _ := PostTestRequest(ctx, t, s, "/api/config/disk/mine", config.DiskConfig{Path: "/mine", Threshold: 75})
	assert.Equal(t, http.StatusInternalServerError, res.StatusCode)
	res, _ = DeleteTestRequest(ctx, t, s, "/api/config/disk/root")
	assert.Equal(t, http.StatusInternalServerError, res.StatusCode)
	res, _ = PostTestRequest(ctx, t, s, "/api/config/interval", map[string]int{"Interval": 7})
	assert.Equal(t, http.StatusInternalServerError, res.StatusCode)
	fake.Fail(0)

	assert.Nil(t, s.monitor.Get("disk_mine"), "unsaved add reverted")
	assert.NotNil(t, s.monitor.Get("disk_root"), "unsaved delete reverted")
	s.mu.Lock()
	assert.NotContains(t, s.config.Monitoring.Disk, "mine")
	assert.Contains(t, s.config.Monitoring.Disk, "root")
	s.mu.Unlock()
	cfg := &config.Config{}
	require.NoError(t, s.monitor.Save(cfg))
	assert.Equal(t, 60, cfg.Monitoring.Interval, "unsaved interval reverted")
	stored, _ := fake.Object("config.yaml")
	assert.Equal(t, string(storedBefore), string(stored))
}

func TestUIChangeSecondConflictKeepsStoredConfig(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	fake := objstoretest.New(t)
	s := startStateServer(ctx, t, fake)
	s.Start(ctx)

	otherInstance(t, fake, func(c *config.Config) {
		c.Monitoring.Disk["other"] = config.DiskConfig{Path: "/other", Threshold: 70}
	})
	fake.ConflictNext(2)
	res, _ := PostTestRequest(ctx, t, s, "/api/config/disk/mine", config.DiskConfig{Path: "/mine", Threshold: 75})
	assert.Equal(t, http.StatusConflict, res.StatusCode)
	assert.Nil(t, s.monitor.Get("disk_mine"), "unsaved change reverted")
	assert.NotNil(t, s.monitor.Get("disk_other"), "but the reloaded config stays")
}

func TestRestartOnlyChanges(t *testing.T) {
	base := config.Config{
		Web:        config.WebConfig{Host: "h", Port: 1},
		Kubernetes: config.KubernetesConfig{Namespace: "n"},
		Aggregator: config.AggregatorConfig{NodePort: 8080},
		Database:   config.DatabaseConfig{RetentionDays: 7},
	}
	cases := []struct {
		name   string
		change func(*config.Config)
		want   []string
	}{
		{"none", func(*config.Config) {}, nil},
		{"monitors only", func(c *config.Config) { c.Monitoring.Interval = 5 }, nil},
		{"web", func(c *config.Config) { c.Web.Port = 2 }, []string{"web"}},
		{"several", func(c *config.Config) {
			c.Kubernetes.Enabled = true
			c.Aggregator.NodePort = 9
			c.Database.RetentionDays = 1
		}, []string{"kubernetes", "aggregator", "database"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			next := base
			c.change(&next)
			assert.Equal(t, c.want, restartOnlyChanges(&base, &next))
		})
	}
}

func TestRefreshLogsRestartOnlyChanges(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	fake := objstoretest.New(t)
	s := startStateServer(ctx, t, fake)

	var buf common.AtomicWriter
	prev := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(prev)

	otherInstance(t, fake, func(c *config.Config) { c.Aggregator.ScrapeInterval = 99 })
	s.refreshState(ctx)
	otherInstance(t, fake, func(c *config.Config) { c.Monitoring.Interval = 15 })
	s.refreshState(ctx)

	// The node keeps its startup values, so each refresh that applies a
	// change still sees the difference and says so once.
	assert.Equal(t, 2, strings.Count(buf.String(), "restart lmon"), buf.String())
	assert.Contains(t, buf.String(), "config: aggregator settings changed in the state store; restart lmon to use them")
}

func TestUIChangeRevertedWhenApplyFailsPartway(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	fake := objstoretest.New(t)
	s := startStateServer(ctx, t, fake)
	s.Start(ctx)
	before := s.runningConfig()

	// CPU and title are applied before the memory block is rejected.
	res, _ := PostTestRequest(ctx, t, s, "/api/config/system", config.SystemConfig{
		Title:  "changed",
		CPU:    config.SystemItem{Threshold: 50},
		Memory: config.SystemItem{Threshold: 50, Maintenance: config.MaintenanceConfig{Cron: "bad", Duration: 1}},
	})
	assert.Equal(t, http.StatusBadRequest, res.StatusCode)
	after := s.runningConfig()
	assert.Equal(t, before.Monitoring.System, after.Monitoring.System, "title and CPU reverted")
}

func TestUIChangeRevertedWhenRetryApplyFails(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	fake := objstoretest.New(t)
	s := startStateServer(ctx, t, fake)
	otherInstance(t, fake, func(c *config.Config) {
		c.Monitoring.Disk["other"] = config.DiskConfig{Path: "/other", Threshold: 70}
	})

	calls := 0
	rec := httptest.NewRecorder()
	s.change(ctx, rec, http.StatusTeapot, func() error {
		calls++
		d, err := s.mapper.NewDisk(ctx, fmt.Sprintf("mine%d", calls), config.DiskConfig{Path: "/mine"})
		require.NoError(t, err)
		s.monitor.Add(ctx, d)
		if calls == 2 {
			return errors.New("fails on the retry")
		}
		return nil
	})
	assert.Equal(t, 2, calls)
	assert.Equal(t, http.StatusTeapot, rec.Code)
	assert.Nil(t, s.monitor.Get("disk_mine1"))
	assert.Nil(t, s.monitor.Get("disk_mine2"), "partial retry reverted")
	assert.NotNil(t, s.monitor.Get("disk_other"), "reloaded config kept")
}

// otherInstanceFrom saves s's running config, changed by change, as another
// lmon with the same monitors would: entries are in the form monitors save.
func otherInstanceFrom(t *testing.T, fake *objstoretest.Server, s *Server, change func(*config.Config)) {
	t.Helper()
	cfg := s.runningConfig()
	change(cfg)
	l := config.NewLoader("config.yaml", []string{t.TempDir()})
	l.SetStore(fake.Client().Object("config.yaml"))
	_, err := l.Load()
	require.NoError(t, err)
	require.NoError(t, l.Save(cfg))
}

func TestRefreshRebuildsOnlyChangedMonitors(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	fake := objstoretest.New(t)
	s := startStateServer(ctx, t, fake)

	otherInstanceFrom(t, fake, s, func(c *config.Config) {
		c.Monitoring.Disk["data"] = config.DiskConfig{Path: "/data", Threshold: 70, Icon: "hdd", AlertThreshold: 1}
		c.Monitoring.Docker["app"] = config.DockerConfig{Containers: "app", Threshold: 1}
	})
	s.refreshState(ctx)
	require.NotNil(t, s.monitor.Get("disk_data"))
	require.NotNil(t, s.monitor.Get("docker_app"))
	dockerMock := s.mapper.Impls.Docker
	dockerMock.CloseCalled = false

	var buf common.AtomicWriter
	prev := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(prev)

	otherInstanceFrom(t, fake, s, func(c *config.Config) { c.Monitoring.System.Title = "new title" })
	s.refreshState(ctx)
	assert.NotContains(t, buf.String(), "Added ", "title-only change rebuilt a monitor")
	assert.NotContains(t, buf.String(), "Removed ")
	assert.False(t, dockerMock.CloseCalled, "no Docker monitor closed")
	s.mu.Lock()
	assert.Equal(t, "new title", s.config.Monitoring.System.Title)
	s.mu.Unlock()

	otherInstanceFrom(t, fake, s, func(c *config.Config) {
		d := c.Monitoring.Disk["data"]
		d.Threshold = 60
		c.Monitoring.Disk["data"] = d
	})
	s.refreshState(ctx)
	assert.Equal(t, 1, strings.Count(buf.String(), "Added "), buf.String())
	assert.Contains(t, buf.String(), "Added disk_data")
	assert.False(t, dockerMock.CloseCalled)
	out := &config.Config{Monitoring: config.MonitoringConfig{}}
	require.NoError(t, s.monitor.Save(out))
	assert.Equal(t, 60, out.Monitoring.Disk["data"].Threshold)

	// A changed allowed-containers list rebuilds the Docker monitor.
	otherInstanceFrom(t, fake, s, func(c *config.Config) { c.Monitoring.AllowedRestartContainers = []string{"app"} })
	s.refreshState(ctx)
	assert.Contains(t, buf.String(), "Added docker_app")
	assert.True(t, dockerMock.CloseCalled, "replaced Docker monitor closed")
}

func TestRefreshKeepsStartupOnlySettings(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	fake := objstoretest.New(t)
	s := startStateServer(ctx, t, fake)
	before := s.runningConfig()
	require.False(t, before.Kubernetes.Enabled)

	otherInstance(t, fake, func(c *config.Config) {
		c.Kubernetes.Enabled = true
		c.Monitoring.K8sNodes["nodes"] = config.K8sNodesConfig{}
		c.Aggregator.ScrapeInterval = 99
		c.Database.RetentionDays = 1
		c.Monitoring.Interval = 15
	})
	s.refreshState(ctx)

	after := s.runningConfig()
	assert.Equal(t, before.Web, after.Web)
	assert.Equal(t, before.Kubernetes, after.Kubernetes)
	assert.Equal(t, before.Aggregator, after.Aggregator)
	assert.Equal(t, before.Database, after.Database)
	assert.Nil(t, s.monitor.Get("k8snodes_nodes"), "no k8s monitor on a node started without k8s")
	assert.Equal(t, 15, after.Monitoring.Interval, "the rest of the change is applied")
}

func TestStoredConfigDeletedWhileRunning(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	fake := objstoretest.New(t)
	s := startStateServer(ctx, t, fake)
	s.Start(ctx)

	res, body := PostTestRequest(ctx, t, s, "/api/config/disk/mine", config.DiskConfig{Path: "/mine", Threshold: 75})
	require.Equal(t, http.StatusOK, res.StatusCode, body)

	// Deleted, then a UI change before any refresh noticed.
	fake.DeleteObject("config.yaml")
	res, body = PostTestRequest(ctx, t, s, "/api/config/disk/mine2", config.DiskConfig{Path: "/mine2", Threshold: 75})
	require.Equal(t, http.StatusOK, res.StatusCode, body)
	stored, ok := fake.Object("config.yaml")
	require.True(t, ok, "recreated from the running config")
	for _, want := range []string{"/mine", "/mine2", "path: /\n"} {
		assert.Contains(t, string(stored), want)
	}

	// Deleted, then a refresh.
	fake.DeleteObject("config.yaml")
	s.refreshState(ctx)
	assert.NotNil(t, s.monitor.Get("disk_mine"), "UI-added monitors survive")
	assert.NotNil(t, s.monitor.Get("disk_mine2"))
	_, ok = fake.Object("config.yaml")
	assert.False(t, ok, "not reseeded from the local file")
	res, body = PostTestRequest(ctx, t, s, "/api/config/disk/mine3", config.DiskConfig{Path: "/mine3", Threshold: 75})
	require.Equal(t, http.StatusOK, res.StatusCode, body)
	stored, _ = fake.Object("config.yaml")
	for _, want := range []string{"/mine\n", "/mine2", "/mine3", "path: /\n"} {
		assert.Contains(t, string(stored), want)
	}

	// Deleted, then another instance recreates it just before this node's
	// create. The create-only save conflicts: the change is undone and 409
	// returned; the other instance's object is kept and a refresh applies it.
	fake.DeleteObject("config.yaml")
	theirs := "monitoring:\n  interval: 60\n  disk:\n    other:\n      path: /other\n      threshold: 70\n"
	fake.CreateBeforePut(2, "config.yaml", []byte(theirs)) // PUT 1: If-Match on the deleted object; PUT 2: the create
	res, _ = PostTestRequest(ctx, t, s, "/api/config/disk/mine4", config.DiskConfig{Path: "/mine4", Threshold: 75})
	assert.Equal(t, http.StatusConflict, res.StatusCode)
	assert.Nil(t, s.monitor.Get("disk_mine4"), "the unsaved change is undone")
	assert.Equal(t, theirs, string(mustStored(t, fake)), "the other instance's object is not overwritten")
	s.refreshState(ctx)
	assert.NotNil(t, s.monitor.Get("disk_other"), "a refresh applies the other instance's config")
}

func TestUIChangeReplacesUnusableStoredConfig(t *testing.T) {
	cases := map[string]func(t *testing.T, fake *objstoretest.Server){
		"rejected by the mapper": func(t *testing.T, fake *objstoretest.Server) {
			otherInstance(t, fake, func(c *config.Config) {
				c.Monitoring.Ping["bad"] = config.PingConfig{Address: "10.0.0.1"} // no amberThreshold
			})
		},
		"not YAML": func(t *testing.T, fake *objstoretest.Server) {
			fake.SetObject("config.yaml", []byte("monitoring: [\n"))
		},
	}
	for name, breakStore := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			fake := objstoretest.New(t)
			s := startStateServer(ctx, t, fake)
			s.Start(ctx)
			breakStore(t, fake)

			s.refreshState(ctx) // keeps retrying and logging; the node is unchanged
			require.NotNil(t, s.monitor.Get("disk_root"))

			res, body := PostTestRequest(ctx, t, s, "/api/config/disk/mine", config.DiskConfig{Path: "/mine", Threshold: 75})
			require.Equal(t, http.StatusOK, res.StatusCode, body)
			stored, _ := fake.Object("config.yaml")
			assert.Contains(t, string(stored), "/mine")
			assert.Contains(t, string(stored), "path: /\n")
			assert.NotContains(t, string(stored), "bad")

			// Another instance can load what is stored now.
			l := config.NewLoader("config.yaml", []string{t.TempDir()})
			l.SetStore(fake.Client().Object("config.yaml"))
			_, err := l.Load()
			require.NoError(t, err)
			require.NoError(t, l.Ready())
		})
	}
}

// TestDeleteBuildsNoMonitor: delete only needs the name. With no Docker
// provider and an unusable DOCKER_HOST, building a Docker monitor fails, so
// this passes only if delete builds nothing.
func TestDeleteBuildsNoMonitor(t *testing.T) {
	t.Setenv("DOCKER_HOST", "::not a docker host::")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s, _ := StartTestServer(ctx, t, "")
	s.Start(ctx)
	d, err := s.mapper.NewDocker(ctx, "app", config.DockerConfig{Containers: "app", Threshold: 1})
	require.NoError(t, err)
	s.monitor.Add(ctx, d)
	s.mu.Lock()
	s.mapper.Impls.Docker = nil
	s.mu.Unlock()
	_, err = s.mapper.NewDocker(ctx, "probe", config.DockerConfig{Containers: "x", Threshold: 1})
	require.Error(t, err, "test setup: building a Docker monitor must fail")

	res, body := DeleteTestRequest(ctx, t, s, "/api/config/docker/app")
	assert.Equal(t, http.StatusOK, res.StatusCode, body)
	assert.Nil(t, s.monitor.Get("docker_app"))
}

// Viper lowercases map keys, so the stored config has "data" for a monitor
// the UI added as "Data". The running monitor keeps its name until restart.
func TestRefreshMatchesMixedCaseIDs(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	fake := objstoretest.New(t)
	s := startStateServer(ctx, t, fake)
	s.Start(ctx)
	res, body := PostTestRequest(ctx, t, s, "/api/config/disk/Data", config.DiskConfig{Path: "/data", Threshold: 70})
	require.Equal(t, http.StatusOK, res.StatusCode, body)
	stored, _ := fake.Object("config.yaml")
	require.Contains(t, string(stored), "data:", "test setup: key stored lowercase")

	var buf common.AtomicWriter
	prev := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(prev)

	otherInstanceFrom(t, fake, s, func(c *config.Config) { c.Monitoring.System.Title = "t" })
	s.refreshState(ctx)
	assert.NotContains(t, buf.String(), "Added ")
	assert.NotContains(t, buf.String(), "Removed ")
	assert.NotNil(t, s.monitor.Get("disk_Data"))
	assert.Nil(t, s.monitor.Get("disk_data"))

	otherInstanceFrom(t, fake, s, func(c *config.Config) {
		for k, d := range c.Monitoring.Disk {
			if strings.EqualFold(k, "data") {
				d.Threshold = 60
				c.Monitoring.Disk[k] = d
			}
		}
	})
	s.refreshState(ctx)
	assert.Contains(t, buf.String(), "Added disk_Data", "rebuilt under the running name")
	assert.NotContains(t, buf.String(), "Removed ")
	assert.Nil(t, s.monitor.Get("disk_data"))
}

func TestUIChangeReplacesStoredConfigUnusableAtStartup(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	fake := objstoretest.New(t)
	fake.SetObject("config.yaml", []byte("monitoring: [\n"))
	s := startStateServer(ctx, t, fake)
	s.Start(ctx)
	require.NotNil(t, s.monitor.Get("disk_root"), "running on the local file")

	s.refreshState(ctx) // still unusable: logged, node unchanged
	require.NotNil(t, s.monitor.Get("disk_root"))

	res, body := PostTestRequest(ctx, t, s, "/api/config/disk/mine", config.DiskConfig{Path: "/mine", Threshold: 75})
	require.Equal(t, http.StatusOK, res.StatusCode, body)
	stored, _ := fake.Object("config.yaml")
	assert.Contains(t, string(stored), "/mine")
	assert.Contains(t, string(stored), "path: /\n")
}

func TestStartupWithStoredConfigTheMapperRejects(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	fake := objstoretest.New(t)
	rejected := "monitoring:\n  ping:\n    bad:\n      address: 10.0.0.1\n" // no amberthreshold
	fake.SetObject("config.yaml", []byte(rejected))

	s := startStateServer(ctx, t, fake) // must not fail
	s.Start(ctx)
	assert.NotNil(t, s.monitor.Get("disk_root"), "running on the local file")
	assert.Nil(t, s.monitor.Get("ping_bad"))
	changed, err := s.loader.Changed(ctx)
	require.NoError(t, err)
	assert.False(t, changed, "the same rejected config is not retried every tick")

	var buf common.AtomicWriter
	prev := log.Writer()
	log.SetOutput(&buf)
	s.refreshState(ctx)
	log.SetOutput(prev)
	assert.NotContains(t, buf.String(), "Added ", "a refresh of the same version rebuilds nothing")
	assert.NotNil(t, s.monitor.Get("disk_root"))

	res, body := PostTestRequest(ctx, t, s, "/api/config/disk/mine", config.DiskConfig{Path: "/mine", Threshold: 75})
	require.Equal(t, http.StatusOK, res.StatusCode, body)
	stored, _ := fake.Object("config.yaml")
	assert.NotContains(t, string(stored), "bad")
	assert.Contains(t, string(stored), "/mine")
}

func TestStartupFailsWhenLocalConfigIsRejectedToo(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	t.Setenv("LMON_WEB_PORT", "0")
	t.Setenv("LMON_WEB_HOST", "127.0.0.1")
	l := config.NewLoader("config.yaml", []string{t.TempDir()})
	cfg, err := l.Load()
	require.NoError(t, err)
	cfg.Monitoring.Ping["bad"] = config.PingConfig{Address: "10.0.0.1"}
	mon := monitors.NewService(ctx, time.Hour, time.Second, nil)
	_, err = NewServerWithContext(ctx, cfg, l, mon, mapper.NewMapper(NewMockImplementations(&MockWebhookHandler{})))
	assert.Error(t, err, "file mode keeps failing at startup")
}

func TestSeededConfigLeavesWebhookURLLocalButWorking(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	got := make(chan struct{}, 1)
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case got <- struct{}{}:
		default:
		}
	}))
	defer hook.Close()

	t.Setenv("LMON_WEB_PORT", "0")
	t.Setenv("LMON_WEB_HOST", "127.0.0.1")
	dir := t.TempDir()
	local := stateSeed + "webhook:\n  enabled: true\n  url: " + hook.URL + "/secret-path\n"
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(local), 0o600))
	fake := objstoretest.New(t)
	l := config.NewLoader("config.yaml", []string{dir})
	l.SetStore(fake.Client().Object("config.yaml"))
	cfg, err := l.Load()
	require.NoError(t, err)
	mon := monitors.NewService(ctx, time.Hour, time.Second, nil)
	s, err := NewServerWithContext(ctx, cfg, l, mon, mapper.NewMapper(NewMockImplementations(&MockWebhookHandler{})))
	require.NoError(t, err)

	stored, _ := fake.Object("config.yaml")
	assert.NotContains(t, string(stored), "secret-path")
	assert.NotContains(t, string(stored), "url:")

	s.SendWebhook("test")
	select {
	case <-got:
	case <-time.After(2 * time.Second):
		t.Fatal("webhook not sent to the URL from the local file")
	}
}

func TestLocalWebhookURLSurvivesSaveAndReload(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	hits := make(chan string, 10)
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits <- r.URL.Path }))
	defer hook.Close()
	expectHit := func(path string) {
		t.Helper()
		select {
		case got := <-hits:
			assert.Equal(t, path, got)
		case <-time.After(2 * time.Second):
			t.Fatalf("no webhook to %s", path)
		}
	}

	t.Setenv("LMON_WEB_PORT", "0")
	t.Setenv("LMON_WEB_HOST", "127.0.0.1")
	dir := t.TempDir()
	local := stateSeed + "webhook:\n  enabled: true\n  url: " + hook.URL + "/local\n"
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(local), 0o600))
	fake := objstoretest.New(t)
	l := config.NewLoader("config.yaml", []string{dir})
	l.SetStore(fake.Client().Object("config.yaml"))
	cfg, err := l.Load()
	require.NoError(t, err)
	mon := monitors.NewService(ctx, time.Hour, time.Second, nil)
	s, err := NewServerWithContext(ctx, cfg, l, mon, mapper.NewMapper(NewMockImplementations(&MockWebhookHandler{})))
	require.NoError(t, err)
	s.Start(ctx)

	res, body := PostTestRequest(ctx, t, s, "/api/config/interval", map[string]int{"Interval": 30})
	require.Equal(t, http.StatusOK, res.StatusCode, body)
	otherInstance(t, fake, func(c *config.Config) { c.Monitoring.Interval = 45 })
	s.refreshState(ctx)

	stored := string(mustStored(t, fake))
	assert.Contains(t, stored, "interval: 45", "the other instance's change was applied")
	assert.NotContains(t, stored, hook.URL)
	assert.NotContains(t, stored, "url:", "no empty or default URL written either")
	s.mu.Lock()
	assert.Equal(t, hook.URL+"/local", s.config.Webhook.URL)
	s.mu.Unlock()
	s.SendWebhook("after reload")
	expectHit("/local")

	// A URL set in the UI is stored and survives a reload here and elsewhere.
	res, body = PostTestRequest(ctx, t, s, "/api/config/webhook", config.WebhookConfig{Enabled: true, URL: hook.URL + "/ui"})
	require.Equal(t, http.StatusOK, res.StatusCode, body)
	assert.Contains(t, string(mustStored(t, fake)), hook.URL+"/ui")
	otherInstance(t, fake, func(c *config.Config) {
		assert.Equal(t, hook.URL+"/ui", c.Webhook.URL)
		c.Monitoring.Interval = 50
	})
	s.refreshState(ctx)
	s.SendWebhook("ui url")
	expectHit("/ui")
}

func mustStored(t *testing.T, fake *objstoretest.Server) []byte {
	t.Helper()
	data, ok := fake.Object("config.yaml")
	require.True(t, ok)
	return data
}

func TestUnusableStoredConfigTriedOncePerVersion(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	fake := objstoretest.New(t)
	fake.SetObject("config.yaml", []byte("monitoring: [\n"))
	s := startStateServer(ctx, t, fake)

	cases := map[string][]byte{
		"not YAML":       []byte("monitoring: [ again\n"),
		"mapper rejects": []byte("monitoring:\n  ping:\n    bad:\n      address: 10.0.0.1\n"),
	}
	for name, next := range cases {
		fake.SetObject("config.yaml", next)
		changed, err := s.loader.Changed(ctx)
		require.NoError(t, err)
		require.True(t, changed, name)
		s.refreshState(ctx) // tries the new version and fails
		changed, err = s.loader.Changed(ctx)
		require.NoError(t, err)
		assert.False(t, changed, "%s: the failed version is not retried every tick", name)
		assert.NotNil(t, s.monitor.Get("disk_root"))
	}
}

func TestStartupUnreachableStoreAndRejectedLocalConfigStaysNotLoaded(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	t.Setenv("LMON_WEB_PORT", "0")
	t.Setenv("LMON_WEB_HOST", "127.0.0.1")
	fake := objstoretest.New(t)
	fake.Fail(http.StatusServiceUnavailable)
	dir := t.TempDir()
	rejected := "monitoring:\n  ping:\n    bad:\n      address: 10.0.0.1\n"
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(rejected), 0o600))
	l := config.NewLoader("config.yaml", []string{dir})
	l.SetStore(fake.Client().Object("config.yaml"))
	cfg, err := l.Load()
	require.NoError(t, err)

	mon := monitors.NewService(ctx, time.Hour, time.Second, nil)
	_, err = NewServerWithContext(ctx, cfg, l, mon, mapper.NewMapper(NewMockImplementations(&MockWebhookHandler{})))
	assert.Error(t, err, "the local config is what was rejected")
	assert.ErrorIs(t, l.Ready(), config.ErrNotLoaded, "the store was never read")
	assert.False(t, l.Unusable())
}

func TestUnusableThenDeletedKeepsRunningConfig(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	fake := objstoretest.New(t)
	fake.SetObject("config.yaml", []byte("monitoring: [\n")) // unusable: runs on the local file
	s := startStateServer(ctx, t, fake)
	s.Start(ctx)
	require.NotNil(t, s.monitor.Get("disk_root"))
	before := s.runningConfig()

	fake.DeleteObject("config.yaml")
	s.refreshState(ctx)
	assert.NotNil(t, s.monitor.Get("disk_root"), "monitors unchanged")
	assert.Equal(t, before.Monitoring, s.runningConfig().Monitoring)
	_, ok := fake.Object("config.yaml")
	assert.False(t, ok, "nothing written by a refresh")

	res, body := PostTestRequest(ctx, t, s, "/api/config/disk/mine", config.DiskConfig{Path: "/mine", Threshold: 75})
	require.Equal(t, http.StatusOK, res.StatusCode, body)
	stored := string(mustStored(t, fake))
	assert.Contains(t, stored, "path: /\n", "recreated with the running monitors")
	assert.Contains(t, stored, "/mine")
}

// The object is deleted, so the save conflicts; the create that follows
// fails. The change must be undone, not kept in memory.
func TestUIChangeUndoneWhenRecreatingDeletedObjectFails(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	fake := objstoretest.New(t)
	s := startStateServer(ctx, t, fake)
	s.Start(ctx)

	fake.DeleteObject("config.yaml")
	fake.FailPutsAfter(1, http.StatusInternalServerError) // If-Match PUT -> 404 conflict; create -> 500
	res, _ := PostTestRequest(ctx, t, s, "/api/config/disk/mine", config.DiskConfig{Path: "/mine", Threshold: 75})
	assert.Equal(t, http.StatusInternalServerError, res.StatusCode)
	assert.Nil(t, s.monitor.Get("disk_mine"), "the unsaved change is undone")
	s.mu.Lock()
	assert.NotContains(t, s.config.Monitoring.Disk, "mine")
	s.mu.Unlock()
	_, ok := fake.Object("config.yaml")
	assert.False(t, ok)

	fake.FailPutsAfter(0, 0)
	res, body := PostTestRequest(ctx, t, s, "/api/config/disk/mine", config.DiskConfig{Path: "/mine", Threshold: 75})
	require.Equal(t, http.StatusOK, res.StatusCode, body)
	assert.Contains(t, string(mustStored(t, fake)), "/mine")
}

func TestSeedTheMapperRejectsIsNotWritten(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	t.Setenv("LMON_WEB_PORT", "0")
	t.Setenv("LMON_WEB_HOST", "127.0.0.1")
	fake := objstoretest.New(t)
	dir := t.TempDir()
	rejected := "monitoring:\n  ping:\n    bad:\n      address: 10.0.0.1\n" // decodes; no amberthreshold
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(rejected), 0o600))
	l := config.NewLoader("config.yaml", []string{dir})
	l.SetStore(fake.Client().Object("config.yaml"))
	cfg, err := l.Load()
	require.NoError(t, err)

	mon := monitors.NewService(ctx, time.Hour, time.Second, nil)
	_, err = NewServerWithContext(ctx, cfg, l, mon, mapper.NewMapper(NewMockImplementations(&MockWebhookHandler{})))
	assert.Error(t, err)
	_, ok := fake.Object("config.yaml")
	assert.False(t, ok, "a seed this node can't apply never reaches the store")
}

func TestSeedLosesRaceToAnotherInstance(t *testing.T) {
	cases := map[string]struct {
		theirs       string
		wantDisk     string
		wantUnusable bool
	}{
		"theirs applies":  {"monitoring:\n  interval: 60\n  disk:\n    theirs:\n      path: /theirs\n      threshold: 70\n", "disk_theirs", false},
		"theirs rejected": {"monitoring:\n  ping:\n    bad:\n      address: 10.0.0.1\n", "disk_root", true},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			t.Setenv("LMON_WEB_PORT", "0")
			t.Setenv("LMON_WEB_HOST", "127.0.0.1")
			fake := objstoretest.New(t)
			dir := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(stateSeed), 0o600))
			l := config.NewLoader("config.yaml", []string{dir})
			l.SetStore(fake.Client().Object("config.yaml"))
			cfg, err := l.Load()
			require.NoError(t, err)

			fake.SetObject("config.yaml", []byte(c.theirs)) // another instance seeds first
			mon := monitors.NewService(ctx, time.Hour, time.Second, nil)
			s, err := NewServerWithContext(ctx, cfg, l, mon, mapper.NewMapper(NewMockImplementations(&MockWebhookHandler{})))
			require.NoError(t, err)
			assert.NotNil(t, s.monitor.Get(c.wantDisk))
			assert.Equal(t, c.wantUnusable, l.Unusable())
			assert.Equal(t, c.theirs, string(mustStored(t, fake)), "their seed is not overwritten")
		})
	}
}

// startStateServerWith is startStateServer with local config content and a
// hook that runs after Load, before the server is built.
func startStateServerWith(ctx context.Context, t *testing.T, fake *objstoretest.Server, local string, afterLoad func()) (*Server, error) {
	t.Helper()
	t.Setenv("LMON_WEB_PORT", "0")
	t.Setenv("LMON_WEB_HOST", "127.0.0.1")
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(local), 0o600))
	l := config.NewLoader("config.yaml", []string{dir})
	l.SetStore(fake.Client().Object("config.yaml"))
	cfg, err := l.Load()
	require.NoError(t, err)
	if afterLoad != nil {
		afterLoad()
	}
	mon := monitors.NewService(ctx, time.Hour, time.Second, nil)
	return NewServerWithContext(ctx, cfg, l, mon, mapper.NewMapper(NewMockImplementations(&MockWebhookHandler{})))
}

func TestFailedSeedIsRetriedByRefresh(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	fake := objstoretest.New(t)
	fake.FailPutsAfter(0, http.StatusInternalServerError) // the seed PUT fails
	s, err := startStateServerWith(ctx, t, fake, stateSeed, nil)
	require.NoError(t, err)
	_, ok := fake.Object("config.yaml")
	require.False(t, ok)

	fake.FailPutsAfter(0, 0)
	s.refreshState(ctx)
	assert.Contains(t, string(mustStored(t, fake)), "path: /", "a refresh writes the pending seed")
	assert.NotNil(t, s.monitor.Get("disk_root"))
}

func TestSeedLosesRaceToUnreadableObject(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	fake := objstoretest.New(t)
	garbage := []byte("monitoring: [\n")
	s, err := startStateServerWith(ctx, t, fake, stateSeed, func() {
		fake.SetObject("config.yaml", garbage) // another instance wins the seed with garbage
	})
	require.NoError(t, err)
	s.Start(ctx)
	assert.NotNil(t, s.monitor.Get("disk_root"), "on the local file")
	assert.True(t, s.loader.Unusable())
	assert.Equal(t, objstoretest.ETag(garbage), s.loader.Version())

	res, body := PostTestRequest(ctx, t, s, "/api/config/disk/mine", config.DiskConfig{Path: "/mine", Threshold: 75})
	require.Equal(t, http.StatusOK, res.StatusCode, body)
	stored := string(mustStored(t, fake))
	assert.Contains(t, stored, "/mine")
	assert.Contains(t, stored, "path: /\n")
}

// Recovering from an unreachable start: the refresh applies what it reloaded,
// then writes the seed as a separate step.
func TestRecoveryRefreshAppliesThenSeeds(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	fake := objstoretest.New(t)
	fake.Fail(http.StatusServiceUnavailable)
	s, err := startStateServerWith(ctx, t, fake, stateSeed, nil)
	require.NoError(t, err)
	require.ErrorIs(t, s.loader.Ready(), config.ErrNotLoaded)

	fake.Fail(0)
	var buf common.AtomicWriter
	prev := log.Writer()
	log.SetOutput(&buf)
	s.refreshState(ctx)
	log.SetOutput(prev)

	out := buf.String()
	applied := strings.Index(out, "config: applied a change from the state store")
	seeded := strings.Index(out, "config: seeded the state store")
	require.GreaterOrEqual(t, applied, 0, out)
	require.GreaterOrEqual(t, seeded, 0, out)
	assert.Less(t, applied, seeded, "the seed is written after the reloaded config is applied, as its own step")
	assert.Contains(t, string(mustStored(t, fake)), "path: /")
	require.NoError(t, s.loader.Ready())
}

// A delete is not idempotent: after the first save conflicts with a stored
// config that can't be used, it must not be applied a second time.
func TestUIDeleteReplacesUnusableStoredConfig(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	fake := objstoretest.New(t)
	s := startStateServer(ctx, t, fake)
	s.Start(ctx)
	fake.SetObject("config.yaml", []byte("monitoring: [\n")) // garbage, written after this node loaded

	res, body := DeleteTestRequest(ctx, t, s, "/api/config/disk/root")
	require.Equal(t, http.StatusOK, res.StatusCode, body)
	assert.Nil(t, s.monitor.Get("disk_root"))
	stored := string(mustStored(t, fake))
	assert.NotContains(t, stored, "path: /\n", "the store holds the running config, without root")
	assert.Contains(t, stored, "monitoring:")
	l := config.NewLoader("config.yaml", []string{t.TempDir()})
	l.SetStore(fake.Client().Object("config.yaml"))
	_, err := l.Load()
	require.NoError(t, err)
	require.NoError(t, l.Ready(), "the stored config is usable again")
}

// After the save conflicts with a stored config that can't be used, the
// running config already holds the change: it is saved, not applied again.
func TestChangeNotReappliedOverUnusableStoredConfig(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	fake := objstoretest.New(t)
	s := startStateServer(ctx, t, fake)
	fake.SetObject("config.yaml", []byte("monitoring: [\n"))

	calls := 0
	rec := httptest.NewRecorder()
	s.change(ctx, rec, http.StatusInternalServerError, func() error {
		calls++
		s.config.Monitoring.System.Title = "changed"
		return nil
	})
	assert.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, 1, calls, "applied once")
	assert.Contains(t, string(mustStored(t, fake)), "title: changed")
}

// A URL set in the UI is written as requested, even when it equals this
// node's local file value.
func TestUIWebhookURLEqualToLocalValueIsStored(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	const local, stored = "https://hooks.example/local", "https://hooks.example/stored"
	fake := objstoretest.New(t)
	fake.SetObject("config.yaml", []byte(stateSeed+"webhook:\n  enabled: true\n  url: "+stored+"\n"))
	s, err := startStateServerWith(ctx, t, fake, stateSeed+"webhook:\n  url: "+local+"\n", nil)
	require.NoError(t, err)
	s.Start(ctx)
	s.mu.Lock()
	require.Equal(t, stored, s.config.Webhook.URL, "the stored URL wins over the local one")
	s.mu.Unlock()

	res, body := PostTestRequest(ctx, t, s, "/api/config/webhook", config.WebhookConfig{Enabled: true, URL: local})
	require.Equal(t, http.StatusOK, res.StatusCode, body)
	assert.Contains(t, string(mustStored(t, fake)), "url: "+local, "written as requested")

	otherInstance(t, fake, func(c *config.Config) { c.Monitoring.Interval = 45 })
	s.refreshState(ctx)
	s.mu.Lock()
	assert.Equal(t, local, s.config.Webhook.URL, "kept after a reload")
	s.mu.Unlock()
	assert.Contains(t, string(mustStored(t, fake)), "url: "+local)
}

func TestSettingsWarnsWhenUsersNotLoaded(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	fake := objstoretest.New(t)
	s := startStateServer(ctx, t, fake)
	fake.SetObject("users.json", []byte("{"))
	store, err := auth.NewObjectStore(ctx, fake.Client().Object("users.json"), "users.json", testAdmin, "")
	require.NoError(t, err, "a bad users object does not stop lmon")
	s.SetAuth(store)

	rec := do(t, s, http.MethodGet, "/config", testAdmin, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Body.String(), `id="users-load-error"`)
	assert.Regexp(t, `id="add-user-fields"[^>]* disabled`, rec.Body.String())

	fake.SetObject("users.json", []byte(`{"users":[]}`))
	s.refreshState(ctx)
	rec = do(t, s, http.MethodGet, "/config", testAdmin, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	body := rec.Body.String()
	assert.NotContains(t, body, `id="users-load-error"`)
	assert.NotContains(t, body, `id="users-refresh-error"`)
	assert.NotRegexp(t, `id="add-user-fields"[^>]* disabled`, body)

	// Loaded, then a refresh fails: a lighter warning, and the form stays on.
	fake.SetObject("users.json", []byte("{"))
	s.refreshState(ctx)
	rec = do(t, s, http.MethodGet, "/config", testAdmin, nil)
	body = rec.Body.String()
	assert.Contains(t, body, `id="users-refresh-error"`)
	assert.NotRegexp(t, `id="add-user-fields"[^>]* disabled`, body)
}

func TestFailedUIWebhookChangeDoesNotLeakLocalURL(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	const local = "https://hooks.example/local"
	fake := objstoretest.New(t)
	fake.SetObject("config.yaml", []byte(stateSeed))
	s, err := startStateServerWith(ctx, t, fake, stateSeed+"webhook:\n  url: "+local+"\n", nil)
	require.NoError(t, err)
	s.Start(ctx)

	fake.FailMethod(http.MethodPut, http.StatusServiceUnavailable)
	res, body := PostTestRequest(ctx, t, s, "/api/config/webhook", config.WebhookConfig{Enabled: true, URL: local})
	require.NotEqual(t, http.StatusOK, res.StatusCode, body)
	fake.FailMethod(http.MethodPut, 0)

	// An unrelated change later must not write this node's local URL.
	res, body = PostTestRequest(ctx, t, s, "/api/config/webhook", config.WebhookConfig{Enabled: false})
	require.Equal(t, http.StatusOK, res.StatusCode, body)
	assert.NotContains(t, string(mustStored(t, fake)), local)
}
