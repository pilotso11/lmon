package main

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/runtime"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"

	"lmon/aggregator"
	"lmon/common"
	"lmon/config"
	"lmon/k8s"
	"lmon/objstore/objstoretest"
	"lmon/web"
)

func Test_Main(t *testing.T) {
	t.Setenv("LMON_WEB_PORT", "0")
	logWriter = &common.AtomicWriter{}

	go main()

	time.Sleep(200 * time.Millisecond) // Allow some time for the main function to start

	_ = syscall.Kill(syscall.Getpid(), syscall.SIGINT)

	time.Sleep(200 * time.Millisecond)

	logOutput := logWriter.String()
	assert.Contains(t, logOutput, "Starting lmon - Lightweight Monitoring Service")
	assert.Contains(t, logOutput, "Shutdown complete")
}

func Test_Main_WithCustomPort(t *testing.T) {
	t.Setenv("LMON_WEB_PORT", "0") // Use port 0 for testing
	t.Setenv("LMON_WEB_HOST", "127.0.0.1")
	logWriter = &common.AtomicWriter{}

	go main()

	time.Sleep(200 * time.Millisecond) // Allow some time for the main function to start

	_ = syscall.Kill(syscall.Getpid(), syscall.SIGTERM) // Test SIGTERM instead of SIGINT

	time.Sleep(200 * time.Millisecond)

	logOutput := logWriter.String()
	assert.Contains(t, logOutput, "Starting lmon - Lightweight Monitoring Service")
	assert.Contains(t, logOutput, "Shutdown complete")
}

func Test_Main_WithLogWriter(t *testing.T) {
	t.Setenv("LMON_WEB_PORT", "0")

	// Test the logWriter code path
	writer := &common.AtomicWriter{}
	logWriter = writer

	go main()

	time.Sleep(200 * time.Millisecond)

	_ = syscall.Kill(syscall.Getpid(), syscall.SIGINT)

	time.Sleep(200 * time.Millisecond)

	logOutput := writer.String()
	assert.Contains(t, logOutput, "Starting lmon - Lightweight Monitoring Service")
	assert.Contains(t, logOutput, "Shutdown complete")
}

func Test_Main_WithNilLogWriter(t *testing.T) {
	t.Setenv("LMON_WEB_PORT", "0")

	// Test the nil logWriter code path - should use os.Stdout
	logWriter = nil

	go main()

	time.Sleep(200 * time.Millisecond)

	_ = syscall.Kill(syscall.Getpid(), syscall.SIGINT)

	time.Sleep(200 * time.Millisecond)

	// Can't easily test stdout output, just ensure no panic occurred
}

func Test_NewAggregatorSendsWebhooks(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	server, hook := web.StartTestServer(ctx, t, "")
	server.Start(ctx)
	resp, _ := web.PostTestRequest(ctx, t, server, "/api/config/webhook", config.WebhookConfig{
		Enabled: true,
		URL:     server.ServerUrl + "/testhook",
	})
	assert.Equal(t, http.StatusOK, resp.StatusCode)

	nodes := []aggregator.NodeEndpoint{{Name: "node-1", Address: "10.0.0.1", Port: 8080}}
	provider := aggregator.NewMockProvider(nodes, map[string]*aggregator.ScrapedPayload{
		"http://10.0.0.1:8080/metrics": {Node: "node-1", Monitors: []aggregator.ScrapedMetric{
			{ID: "disk_data", DisplayName: "Disk: data", Status: "Red", Value: "92%"},
		}},
	})
	cfg := &config.Config{Aggregator: config.AggregatorConfig{ScrapeInterval: 1}}

	agg := newAggregator(cfg, provider, server)
	agg.Start(ctx)
	defer agg.Stop()

	assert.Eventually(t, func() bool {
		return strings.HasPrefix(hook.LastMessage.Load(), "node-1: Disk: data: Red")
	}, time.Second, 10*time.Millisecond, "metric alert, got %q", hook.LastMessage.Load())

	provider.SetScrapeError("http://10.0.0.1:8080/metrics", errors.New("connection refused"))

	assert.Eventually(t, func() bool {
		return strings.HasPrefix(hook.LastMessage.Load(), "node-1: node unavailable: connection refused")
	}, 3*time.Second, 10*time.Millisecond, "availability alert, got %q", hook.LastMessage.Load())
}

func Test_K8sMapperImpls(t *testing.T) {
	assert.Nil(t, k8sMapperImpls(nil))

	impls := k8sMapperImpls(&k8s.Clients{Clientset: fake.NewSimpleClientset(), Dynamic: dynamicfake.NewSimpleDynamicClient(runtime.NewScheme())})
	assert.NotNil(t, impls.K8sEvents)
	assert.NotNil(t, impls.K8sNodes)
	assert.NotNil(t, impls.K8sService)
	assert.NotNil(t, impls.K8sCNPG)
}

func Test_CreateK8sClientsDisabled(t *testing.T) {
	assert.Nil(t, createK8sClients(&config.Config{}))
	assert.Nil(t, createK8sClients(&config.Config{Kubernetes: config.KubernetesConfig{
		Enabled: true, Kubeconfig: "/nonexistent/kubeconfig",
	}}), "creation failure is not fatal")
}

func Test_Main_AggregatorMode(t *testing.T) {
	t.Setenv("LMON_WEB_PORT", "0")
	t.Setenv("LMON_MODE", "aggregator")
	logWriter = &common.AtomicWriter{}

	go main()

	time.Sleep(200 * time.Millisecond)

	_ = syscall.Kill(syscall.Getpid(), syscall.SIGINT)

	time.Sleep(200 * time.Millisecond)

	logOutput := logWriter.String()
	assert.Contains(t, logOutput, "Starting aggregator mode")
	assert.Contains(t, logOutput, "Aggregator shutdown complete")
}

func TestSetupAuth(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	t.Run("off without admin", func(t *testing.T) {
		t.Setenv("LMON_ADMIN_EMAIL", "")
		s, _ := web.StartTestServer(ctx, t, "")
		require.NoError(t, setupAuthState(ctx, s, nil))
	})

	t.Run("on with admin", func(t *testing.T) {
		t.Setenv("LMON_ADMIN_EMAIL", "admin@example.com")
		t.Setenv("LMON_USERS_FILE", filepath.Join(t.TempDir(), "users.json"))
		s, _ := web.StartTestServer(ctx, t, "")
		require.NoError(t, setupAuthState(ctx, s, nil))
		s.Start(ctx)
		res, _ := web.GetTestRequest(ctx, t, s, "/healthz")
		assert.Equal(t, http.StatusOK, res.StatusCode)
		res, _ = web.GetTestRequest(ctx, t, s, "/")
		assert.Equal(t, http.StatusUnauthorized, res.StatusCode, "no identity header")
	})

	t.Run("bad users file fails", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "users.json")
		require.NoError(t, os.WriteFile(path, []byte("{"), 0o600))
		t.Setenv("LMON_ADMIN_EMAIL", "admin@example.com")
		t.Setenv("LMON_USERS_FILE", path)
		s, _ := web.StartTestServer(ctx, t, "")
		assert.Error(t, setupAuthState(ctx, s, nil))
	})
}

func TestStateFromEnv(t *testing.T) {
	t.Setenv("LMON_STATE_S3_URL", "")
	st, err := stateFromEnv()
	require.NoError(t, err)
	assert.Nil(t, st)

	t.Setenv("LMON_STATE_S3_URL", "https://h/bk/lmon")
	t.Setenv("AWS_ACCESS_KEY_ID", "ak")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "sk")
	t.Setenv("LMON_STATE_REFRESH", "")
	st, err = stateFromEnv()
	require.NoError(t, err)
	assert.Equal(t, 30*time.Second, st.refresh)
	assert.Equal(t, "lmon/", st.client.Prefix)

	t.Setenv("LMON_STATE_REFRESH", "5s")
	st, err = stateFromEnv()
	require.NoError(t, err)
	assert.Equal(t, 5*time.Second, st.refresh)

	for _, bad := range []string{"soon", "0s", "-1s"} {
		t.Setenv("LMON_STATE_REFRESH", bad)
		_, err = stateFromEnv()
		assert.Error(t, err, bad)
	}

	t.Setenv("LMON_STATE_REFRESH", "")
	t.Setenv("AWS_ACCESS_KEY_ID", "")
	_, err = stateFromEnv()
	assert.Error(t, err)
}

func TestSetupAuthState(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	fake := objstoretest.New(t)
	st := &stateStore{client: fake.Client(), refresh: time.Hour}

	t.Setenv("LMON_ADMIN_EMAIL", "")
	s, _ := web.StartTestServer(ctx, t, "")
	require.NoError(t, setupAuthState(ctx, s, st))
	_, ok := fake.Object("users.json")
	assert.False(t, ok, "logins off: no users object")

	t.Setenv("LMON_ADMIN_EMAIL", "admin@example.com")
	s, _ = web.StartTestServer(ctx, t, "")
	require.NoError(t, setupAuthState(ctx, s, st))
	_, ok = fake.Object("users.json")
	assert.True(t, ok, "users object created in the store")

	// An unreachable store still starts, with only the env admin.
	fake.Fail(http.StatusServiceUnavailable)
	s, _ = web.StartTestServer(ctx, t, "")
	require.NoError(t, setupAuthState(ctx, s, st))

	t.Setenv("LMON_ADMIN_EMAIL", "not-an-email")
	s, _ = web.StartTestServer(ctx, t, "")
	assert.Error(t, setupAuthState(ctx, s, st))
}

func Test_Main_WithStateStore(t *testing.T) {
	fake := objstoretest.New(t)
	t.Setenv("LMON_STATE_S3_URL", fake.URL+"/"+objstoretest.Bucket+"/"+objstoretest.Prefix)
	t.Setenv("AWS_ACCESS_KEY_ID", objstoretest.AccessKey)
	t.Setenv("AWS_SECRET_ACCESS_KEY", "secret")
	t.Setenv("LMON_STATE_REFRESH", "20ms")
	t.Setenv("LMON_WEB_PORT", "0")
	cfgFile := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(cfgFile, []byte("monitoring:\n  interval: 60\n"), 0o600))
	t.Setenv("LMON_CONFIG_FILE", cfgFile)
	logWriter = &common.AtomicWriter{}

	go main()

	assert.Eventually(t, func() bool {
		_, ok := fake.Object("config.yaml")
		return ok && strings.Contains(logWriter.String(), "Starting webserver")
	}, 2*time.Second, 10*time.Millisecond, "config seeded and server started")

	_ = syscall.Kill(syscall.Getpid(), syscall.SIGINT)

	assert.Eventually(t, func() bool {
		return strings.Contains(logWriter.String(), "Shutdown complete")
	}, 2*time.Second, 10*time.Millisecond)
	assert.Contains(t, logWriter.String(), "State store: s3://bucket/lmon/ (refresh every 20ms)")
}

func TestSetupAuthStateSeedsUsersFromFile(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	fake := objstoretest.New(t)
	st := &stateStore{client: fake.Client(), refresh: time.Hour}
	path := filepath.Join(t.TempDir(), "users.json")
	require.NoError(t, os.WriteFile(path, []byte(`{"users":[{"email":"ops@example.com","role":"view"}]}`), 0o600))
	t.Setenv("LMON_ADMIN_EMAIL", "admin@example.com")
	t.Setenv("LMON_USERS_FILE", path)
	s, _ := web.StartTestServer(ctx, t, "")
	require.NoError(t, setupAuthState(ctx, s, st))
	stored, ok := fake.Object("users.json")
	require.True(t, ok)
	assert.Contains(t, string(stored), "ops@example.com")
}
