package docker

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/moby/moby/client"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeDaemon struct {
	mu       sync.Mutex
	requests []string // "<METHOD> <path>?<query>" for non-ping requests
}

func (f *fakeDaemon) seen() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.requests...)
}

// newFakeDaemon serves the subset of the Docker Engine API used by
// DefaultDockerProvider and points DOCKER_HOST at it.
func newFakeDaemon(t *testing.T, apiVersion string, restartCounts map[string]int) (*DefaultDockerProvider, *fakeDaemon) {
	t.Helper()
	f := &fakeDaemon{}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/_ping") {
			w.Header().Set("Api-Version", apiVersion)
			w.WriteHeader(http.StatusOK)
			return
		}
		f.mu.Lock()
		f.requests = append(f.requests, r.Method+" "+r.URL.Path+"?"+r.URL.RawQuery)
		f.mu.Unlock()

		// Paths are /v<version>/containers/<name>/<action>.
		parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
		if len(parts) != 4 || parts[1] != "containers" {
			http.NotFound(w, r)
			return
		}
		name, action := parts[2], parts[3]
		count, ok := restartCounts[name]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]string{"message": "No such container: " + name})
			return
		}
		switch {
		case action == "json" && r.Method == http.MethodGet:
			_ = json.NewEncoder(w).Encode(map[string]any{"Id": name, "Name": "/" + name, "RestartCount": count})
		case action == "restart" && r.Method == http.MethodPost:
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	t.Setenv("DOCKER_HOST", "tcp://"+srv.Listener.Addr().String())
	t.Setenv("DOCKER_API_VERSION", "")
	t.Setenv("DOCKER_TLS_VERIFY", "")
	t.Setenv("DOCKER_CERT_PATH", "")
	p, err := NewDefaultDockerProvider()
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, p.Close()) })
	return p, f
}

func TestDefaultDockerProvider_GetRestartCounts(t *testing.T) {
	p, _ := newFakeDaemon(t, client.MaxAPIVersion, map[string]int{"web": 3, "db": 0})

	counts, err := p.GetRestartCounts(context.Background(), []string{"web", "db"})
	require.NoError(t, err)
	assert.Equal(t, map[string]int{"web": 3, "db": 0}, counts)

	_, err = p.GetRestartCounts(context.Background(), []string{"missing"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to inspect container missing")
}

func TestDefaultDockerProvider_NegotiatesOlderDaemonVersion(t *testing.T) {
	p, f := newFakeDaemon(t, "1.44", map[string]int{"web": 1})

	counts, err := p.GetRestartCounts(context.Background(), []string{"web"})
	require.NoError(t, err)
	assert.Equal(t, map[string]int{"web": 1}, counts)
	assert.Equal(t, []string{"GET /v1.44/containers/web/json?"}, f.seen())
}

func TestDefaultDockerProvider_RestartContainers(t *testing.T) {
	p, f := newFakeDaemon(t, client.MaxAPIVersion, map[string]int{"web": 0, "db": 0})

	require.NoError(t, p.RestartContainers(context.Background(), []string{"web", "db"}))
	v := "/v" + client.MaxAPIVersion
	assert.Equal(t, []string{
		"POST " + v + "/containers/web/restart?t=10",
		"POST " + v + "/containers/db/restart?t=10",
	}, f.seen())
}

func TestDefaultDockerProvider_RestartContainersStopsOnError(t *testing.T) {
	p, f := newFakeDaemon(t, client.MaxAPIVersion, map[string]int{"db": 0})

	err := p.RestartContainers(context.Background(), []string{"missing", "db"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to restart container missing")
	assert.Len(t, f.seen(), 1, "should not restart remaining containers after a failure")
}

func TestNewDefaultDockerProvider_InvalidHost(t *testing.T) {
	t.Setenv("DOCKER_HOST", "host-without-scheme")
	p, err := NewDefaultDockerProvider()
	require.Error(t, err)
	assert.Nil(t, p)
	assert.Contains(t, err.Error(), "failed to create Docker client")
}
