package web

import (
	"context"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"lmon/aggregator"
	"lmon/common"
	"lmon/config"
	"lmon/monitors"
	"lmon/monitors/disk"
)

// TestAggregatorHandler verifies the aggregator handler renders correctly with node data.
func TestAggregatorHandler(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	nodes := []aggregator.NodeEndpoint{
		{Name: "node-1", Address: "10.0.0.1", Port: 8080},
	}
	metrics := map[string]*aggregator.ScrapedPayload{
		"http://10.0.0.1:8080/metrics": {
			Node:      "node-1",
			Timestamp: time.Now(),
			Monitors:  []aggregator.ScrapedMetric{{ID: "cpu", Type: "system", Status: "Green", Value: "50%"}},
		},
	}

	provider := aggregator.NewMockProvider(nodes, metrics)
	agg := aggregator.NewAggregator(provider, "app=lmon", 8080, "/metrics", 50*time.Millisecond, nil)
	agg.Start(ctx)
	defer agg.Stop()

	// Wait for scrape
	assert.Eventually(t, func() bool {
		return len(agg.Results()) == 1
	}, time.Second, 10*time.Millisecond)

	s := &Server{config: &config.Config{}, router: http.NewServeMux()}
	handler := s.handleAggregator(agg)

	rec := httptest.NewRecorder()
	handler(rec, httptest.NewRequest("GET", "/", nil))
	assert.Equal(t, 200, rec.Code)
	assert.Contains(t, rec.Body.String(), "node-1")
	assert.Contains(t, rec.Body.String(), "Green")
}

// TestAggregatorHandlerEmptyResults verifies the aggregator handler renders with no nodes.
func TestAggregatorHandlerEmptyResults(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	provider := aggregator.NewMockProvider(nil, nil)
	agg := aggregator.NewAggregator(provider, "app=lmon", 8080, "/metrics", 50*time.Millisecond, nil)
	agg.Start(ctx)
	defer agg.Stop()

	s := &Server{config: &config.Config{}, router: http.NewServeMux()}
	handler := s.handleAggregator(agg)

	rec := httptest.NewRecorder()
	handler(rec, httptest.NewRequest("GET", "/", nil))
	assert.Equal(t, 200, rec.Code)
	assert.Contains(t, rec.Body.String(), "Cluster View")
	// header.html and footer.html need these keys; missing ones render empty.
	assert.Contains(t, rec.Body.String(), `default_disk_icon = "`+disk.Icon+`"`)
	assert.Regexp(t, `\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2}Z`, rec.Body.String())
}

// TestAggregatorHandlerUnavailableNode verifies the aggregator shows unavailable nodes.
func TestAggregatorHandlerUnavailableNode(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	nodes := []aggregator.NodeEndpoint{
		{Name: "node-1", Address: "10.0.0.1", Port: 8080},
	}
	provider := aggregator.NewMockProvider(nodes, nil)
	provider.SetScrapeError("http://10.0.0.1:8080/metrics", assert.AnError)

	agg := aggregator.NewAggregator(provider, "app=lmon", 8080, "/metrics", 50*time.Millisecond, nil)
	agg.Start(ctx)
	defer agg.Stop()

	assert.Eventually(t, func() bool {
		results := agg.Results()
		r, ok := results["node-1"]
		return ok && !r.Available
	}, time.Second, 10*time.Millisecond)

	s := &Server{config: &config.Config{}, router: http.NewServeMux()}
	handler := s.handleAggregator(agg)

	rec := httptest.NewRecorder()
	handler(rec, httptest.NewRequest("GET", "/", nil))
	assert.Equal(t, 200, rec.Code)
	assert.Contains(t, rec.Body.String(), "node-1")
	assert.Contains(t, rec.Body.String(), "Offline")
}

// TestAggregatorHandlerMultipleNodes verifies sorting and display of multiple nodes.
func TestAggregatorHandlerMultipleNodes(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	nodes := []aggregator.NodeEndpoint{
		{Name: "node-b", Address: "10.0.0.2", Port: 8080},
		{Name: "node-a", Address: "10.0.0.1", Port: 8080},
	}
	metrics := map[string]*aggregator.ScrapedPayload{
		"http://10.0.0.1:8080/metrics": {Node: "node-a", Monitors: []aggregator.ScrapedMetric{}},
		"http://10.0.0.2:8080/metrics": {Node: "node-b", Monitors: []aggregator.ScrapedMetric{}},
	}

	provider := aggregator.NewMockProvider(nodes, metrics)
	agg := aggregator.NewAggregator(provider, "app=lmon", 8080, "/metrics", 50*time.Millisecond, nil)
	agg.Start(ctx)
	defer agg.Stop()

	assert.Eventually(t, func() bool {
		return len(agg.Results()) == 2
	}, time.Second, 10*time.Millisecond)

	s := &Server{config: &config.Config{}, router: http.NewServeMux()}
	handler := s.handleAggregator(agg)

	rec := httptest.NewRecorder()
	handler(rec, httptest.NewRequest("GET", "/", nil))
	assert.Equal(t, 200, rec.Code)
	body := rec.Body.String()
	assert.Contains(t, body, "node-a")
	assert.Contains(t, body, "node-b")
}

// TestSetupAggregatorRoutes verifies that routes are registered without panic.
func TestSetupAggregatorRoutes(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	nodes := []aggregator.NodeEndpoint{{Name: "node-agg-1", Address: "10.0.0.1", Port: 8080}}
	provider := aggregator.NewMockProvider(nodes, nil)
	agg := aggregator.NewAggregator(provider, "app=lmon", 8080, "/metrics", time.Minute, nil)
	agg.Start(ctx)
	defer agg.Stop()

	// Build the server the way main does, so routes from setupRoutes already exist.
	s, _ := StartTestServer(ctx, t, "")
	assert.NotPanics(t, func() {
		s.SetupAggregatorRoutes(agg)
	})
	s.Start(ctx)

	assert.Eventually(t, func() bool { return len(agg.Results()) == 1 }, time.Second, 10*time.Millisecond)
	for _, path := range []string{"/", "/index.html"} {
		resp, body := GetTestRequest(ctx, t, s, path)
		assert.Equal(t, http.StatusOK, resp.StatusCode, path)
		assert.Contains(t, body, "node-agg-1", "%s serves the aggregator view", path)
	}
	// Other pages still use the normal templates.
	resp, _ := GetTestRequest(ctx, t, s, "/config")
	assert.Equal(t, http.StatusOK, resp.StatusCode)
}

func enableTestWebhook(ctx context.Context, t *testing.T, s *Server) {
	t.Helper()
	resp, _ := PostTestRequest(ctx, t, s, "/api/config/webhook", config.WebhookConfig{
		Enabled: true,
		URL:     s.ServerUrl + "/testhook",
	})
	assert.Equal(t, http.StatusOK, resp.StatusCode)
}

func TestPushNodeMetric(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s, hook := StartTestServer(ctx, t, "")
	s.Start(ctx)
	enableTestWebhook(ctx, t, s)

	s.PushNodeMetric("ubuntu-4gb-nbg1-2", aggregator.ScrapedMetric{
		ID:          "disk_data",
		DisplayName: "Disk: data (/hostroot/mnt/data)",
		Status:      "Red",
		Value:       "92%",
	}, "Green")

	assert.Eventually(t, func() bool {
		return strings.HasPrefix(hook.LastMessage.Load(), "ubuntu-4gb-nbg1-2: Disk: data (/hostroot/mnt/data): Red ↘ [ 92% ] (")
	}, time.Second, 10*time.Millisecond, "got %q", hook.LastMessage.Load())
}

func TestPushNodeMetricFallsBackToID(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s, hook := StartTestServer(ctx, t, "")
	s.Start(ctx)
	enableTestWebhook(ctx, t, s)

	// Older agents do not send a display name; first sighting has no arrow.
	s.PushNodeMetric("node-1", aggregator.ScrapedMetric{ID: "disk_data", Status: "Amber", Value: "85%"}, "")

	assert.Eventually(t, func() bool {
		return strings.HasPrefix(hook.LastMessage.Load(), "node-1: disk_data: Amber  [ 85% ] (")
	}, time.Second, 10*time.Millisecond, "got %q", hook.LastMessage.Load())
}

func TestPushNodeAvailability(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s, hook := StartTestServer(ctx, t, "")
	s.Start(ctx)
	enableTestWebhook(ctx, t, s)

	s.PushNodeAvailability("node-1", false, "connection refused")
	assert.Eventually(t, func() bool {
		return strings.HasPrefix(hook.LastMessage.Load(), "node-1: node unavailable: connection refused (")
	}, time.Second, 10*time.Millisecond, "got %q", hook.LastMessage.Load())

	s.PushNodeAvailability("node-1", true, "node recovered")
	assert.Eventually(t, func() bool {
		return strings.HasPrefix(hook.LastMessage.Load(), "node-1: node recovered (")
	}, time.Second, 10*time.Millisecond, "got %q", hook.LastMessage.Load())
}

func TestSendWebhookDisabled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s, hook := StartTestServer(ctx, t, "")
	s.Start(ctx)

	s.SendWebhook("should not be sent")
	time.Sleep(50 * time.Millisecond)
	assert.Equal(t, int32(0), hook.Cnt.Load())
}

func TestPushToWebhookUsesSharedSender(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s, hook := StartTestServer(ctx, t, "")
	s.Start(ctx)
	m, err := s.mapper.NewDisk(ctx, "data", config.DiskConfig{Path: "/mnt/data", Threshold: 80})
	require.NoError(t, err)

	s.pushToWebhook(ctx, m, monitors.Result{}, monitors.Result{Status: monitors.RAGRed, Value: "92%"})
	time.Sleep(50 * time.Millisecond)
	assert.Equal(t, int32(0), hook.Cnt.Load(), "disabled webhook sends nothing")

	enableTestWebhook(ctx, t, s)
	s.pushToWebhook(ctx, m, monitors.Result{Status: monitors.RAGGreen}, monitors.Result{Status: monitors.RAGRed, Value: "92%"})
	assert.Eventually(t, func() bool {
		return strings.HasPrefix(hook.LastMessage.Load(), m.DisplayName()+": Red ↘ [ 92% ] (")
	}, time.Second, 10*time.Millisecond, "got %q", hook.LastMessage.Load())
}

// TestSendWebhookDoesNotLogURL verifies a failed send logs neither the URL nor an error containing it.
func TestSendWebhookDoesNotLogURL(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s, _ := StartTestServer(ctx, t, "")
	s.Start(ctx)
	defer s.Stop()

	logs := &common.AtomicWriter{}
	log.SetOutput(logs)
	defer log.SetOutput(os.Stderr)

	s.mu.Lock()
	s.config.Webhook = config.WebhookConfig{Enabled: true, URL: "http://127.0.0.1:1/services/T000/B000/secret"}
	s.mu.Unlock()
	s.SendWebhook("hello")

	assert.Eventually(t, func() bool {
		return strings.Contains(logs.String(), "SendWebhook")
	}, 2*time.Second, 10*time.Millisecond, "send failure is logged")
	assert.NotContains(t, logs.String(), "secret")
}
