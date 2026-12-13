package main

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"lmon/aggregator"
	"lmon/common"
	"lmon/config"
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
