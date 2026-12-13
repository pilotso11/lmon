package aggregator

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAggregatorDiscoveryAndScrape(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	nodes := []NodeEndpoint{
		{Name: "node-1", Address: "10.0.0.1", Port: 8080},
		{Name: "node-2", Address: "10.0.0.2", Port: 8080},
	}

	metrics := map[string]*ScrapedPayload{
		"http://10.0.0.1:8080/metrics": {
			Node:      "node-1",
			Timestamp: time.Now(),
			Monitors:  []ScrapedMetric{{ID: "cpu", Type: "system", Status: "Green", Value: "50%"}},
		},
		"http://10.0.0.2:8080/metrics": {
			Node:      "node-2",
			Timestamp: time.Now(),
			Monitors:  []ScrapedMetric{{ID: "cpu", Type: "system", Status: "Amber", Value: "85%"}},
		},
	}

	provider := NewMockProvider(nodes, metrics)
	agg := NewAggregator(provider, "app=lmon-node", 8080, "/metrics", 100*time.Millisecond, nil)
	agg.Start(ctx)
	defer agg.Stop()

	assert.Eventually(t, func() bool {
		results := agg.Results()
		return len(results) == 2 && results["node-1"].Available && results["node-2"].Available
	}, time.Second, 10*time.Millisecond, "should discover and scrape both nodes")

	results := agg.Results()
	assert.Equal(t, "node-1", results["node-1"].Node)
	assert.NotNil(t, results["node-1"].Metrics)
	assert.Equal(t, 1, len(results["node-1"].Metrics.Monitors))
}

func TestAggregatorUnreachableNode(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	nodes := []NodeEndpoint{
		{Name: "node-1", Address: "10.0.0.1", Port: 8080},
	}

	provider := NewMockProvider(nodes, nil)
	provider.SetScrapeError("http://10.0.0.1:8080/metrics", fmt.Errorf("connection refused"))

	var pushCalled atomic.Int32
	push := func(_ string, _ bool, _ string) {
		pushCalled.Add(1)
	}

	agg := NewAggregator(provider, "app=lmon-node", 8080, "/metrics", 100*time.Millisecond, push)
	agg.Start(ctx)
	defer agg.Stop()

	assert.Eventually(t, func() bool {
		results := agg.Results()
		r, ok := results["node-1"]
		return ok && !r.Available && r.Error != ""
	}, time.Second, 10*time.Millisecond, "node should be marked unavailable")

	assert.Greater(t, pushCalled.Load(), int32(0), "push should be called for unavailable node")
}

func TestAggregatorWebhookOnStateChange(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	nodes := []NodeEndpoint{
		{Name: "node-1", Address: "10.0.0.1", Port: 8080},
	}

	provider := NewMockProvider(nodes, map[string]*ScrapedPayload{
		"http://10.0.0.1:8080/metrics": {Node: "node-1", Monitors: []ScrapedMetric{}},
	})

	var pushCount atomic.Int32
	push := func(_ string, _ bool, _ string) {
		pushCount.Add(1)
	}

	agg := NewAggregator(provider, "app=lmon-node", 8080, "/metrics", 50*time.Millisecond, push)
	agg.Start(ctx)

	// Wait for initial scrape (should be available, no push for initial available state)
	assert.Eventually(t, func() bool {
		results := agg.Results()
		r, ok := results["node-1"]
		return ok && r.Available
	}, time.Second, 10*time.Millisecond)

	// Make node fail
	provider.SetScrapeError("http://10.0.0.1:8080/metrics", fmt.Errorf("timeout"))

	// Wait for failure detection
	assert.Eventually(t, func() bool {
		results := agg.Results()
		r, ok := results["node-1"]
		return ok && !r.Available
	}, time.Second, 10*time.Millisecond, "node should become unavailable")

	// Recover the node
	provider.SetScrapeError("http://10.0.0.1:8080/metrics", nil)

	assert.Eventually(t, func() bool {
		results := agg.Results()
		r, ok := results["node-1"]
		return ok && r.Available
	}, time.Second, 10*time.Millisecond, "node should recover")

	agg.Stop()

	// Should have at least failure and recovery pushes
	assert.GreaterOrEqual(t, pushCount.Load(), int32(2), "should have push for failure and recovery")
}

func TestAggregatorNodeDisappears(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	nodes := []NodeEndpoint{
		{Name: "node-1", Address: "10.0.0.1", Port: 8080},
		{Name: "node-2", Address: "10.0.0.2", Port: 8080},
	}

	provider := NewMockProvider(nodes, map[string]*ScrapedPayload{
		"http://10.0.0.1:8080/metrics": {Node: "node-1"},
		"http://10.0.0.2:8080/metrics": {Node: "node-2"},
	})

	agg := NewAggregator(provider, "app=lmon-node", 8080, "/metrics", 50*time.Millisecond, nil)
	agg.Start(ctx)
	defer agg.Stop()

	// Wait for both nodes
	assert.Eventually(t, func() bool {
		results := agg.Results()
		return len(results) == 2
	}, time.Second, 10*time.Millisecond)

	// Remove node-2
	provider.SetNodes([]NodeEndpoint{
		{Name: "node-1", Address: "10.0.0.1", Port: 8080},
	})

	assert.Eventually(t, func() bool {
		results := agg.Results()
		r, ok := results["node-2"]
		return ok && !r.Available
	}, time.Second, 10*time.Millisecond, "disappeared node should be marked unavailable")
}

func TestAggregatorParallelScraping(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	// Create many nodes to verify parallel scraping
	nodes := make([]NodeEndpoint, 10)
	metrics := make(map[string]*ScrapedPayload)
	for i := 0; i < 10; i++ {
		name := fmt.Sprintf("node-%d", i)
		addr := fmt.Sprintf("10.0.0.%d", i+1)
		nodes[i] = NodeEndpoint{Name: name, Address: addr, Port: 8080}
		endpoint := fmt.Sprintf("http://%s:8080/metrics", addr)
		metrics[endpoint] = &ScrapedPayload{Node: name, Monitors: []ScrapedMetric{}}
	}

	provider := NewMockProvider(nodes, metrics)
	agg := NewAggregator(provider, "app=lmon-node", 8080, "/metrics", 100*time.Millisecond, nil)
	agg.Start(ctx)
	defer agg.Stop()

	assert.Eventually(t, func() bool {
		results := agg.Results()
		if len(results) != 10 {
			return false
		}
		for _, r := range results {
			if !r.Available {
				return false
			}
		}
		return true
	}, 2*time.Second, 10*time.Millisecond, "all 10 nodes should be scraped")
}

func TestAggregatorDefaults(t *testing.T) {
	provider := NewMockProvider(nil, nil)
	agg := NewAggregator(provider, "app=lmon", 0, "", 100*time.Millisecond, nil)
	require.Equal(t, 8080, agg.nodePort)
	require.Equal(t, "/metrics", agg.metricsPath)
}

type metricPushCall struct {
	node       string
	metric     ScrapedMetric
	prevStatus string
}

type metricPushRecorder struct {
	mu    sync.Mutex
	calls []metricPushCall
}

func (r *metricPushRecorder) push(node string, m ScrapedMetric, prevStatus string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, metricPushCall{node: node, metric: m, prevStatus: prevStatus})
}

func (r *metricPushRecorder) take() []metricPushCall {
	r.mu.Lock()
	defer r.mu.Unlock()
	calls := r.calls
	r.calls = nil
	return calls
}

const node1Endpoint = "http://10.0.0.1:8080/metrics"

func newMetricTestAggregator(monitors ...ScrapedMetric) (*Aggregator, *MockProvider, *metricPushRecorder) {
	nodes := []NodeEndpoint{{Name: "node-1", Address: "10.0.0.1", Port: 8080}}
	provider := NewMockProvider(nodes, map[string]*ScrapedPayload{
		node1Endpoint: {Node: "node-1", Monitors: monitors},
	})
	rec := &metricPushRecorder{}
	agg := NewAggregator(provider, "app=lmon-node", 8080, "/metrics", time.Minute, nil)
	agg.SetMetricPush(rec.push)
	return agg, provider, rec
}

func TestAggregatorMetricFirstSeenGreenNoAlert(t *testing.T) {
	agg, _, rec := newMetricTestAggregator(ScrapedMetric{ID: "disk_data", Status: "Green", Value: "40%"})

	agg.scrapeAll(t.Context())

	assert.Empty(t, rec.take(), "first sighting of a Green metric should not alert")
}

func TestAggregatorMetricFirstSeenNonGreenAlerts(t *testing.T) {
	agg, _, rec := newMetricTestAggregator(
		ScrapedMetric{ID: "cpu", Status: "Green", Value: "10%"},
		ScrapedMetric{ID: "disk_data", Status: "Red", Value: "92%"},
	)

	agg.scrapeAll(t.Context())

	calls := rec.take()
	require.Len(t, calls, 1)
	assert.Equal(t, "node-1", calls[0].node)
	assert.Equal(t, "disk_data", calls[0].metric.ID)
	assert.Equal(t, "Red", calls[0].metric.Status)
	assert.Equal(t, "", calls[0].prevStatus, "first sighting has no previous status")
}

func TestAggregatorMetricStatusChangeAlerts(t *testing.T) {
	agg, provider, rec := newMetricTestAggregator(ScrapedMetric{ID: "disk_data", Status: "Green", Value: "40%"})
	agg.scrapeAll(t.Context())
	require.Empty(t, rec.take())

	provider.SetMetrics(node1Endpoint, &ScrapedPayload{Node: "node-1", Monitors: []ScrapedMetric{
		{ID: "disk_data", Status: "Red", Value: "92%"},
	}})
	agg.scrapeAll(t.Context())

	calls := rec.take()
	require.Len(t, calls, 1)
	assert.Equal(t, "Red", calls[0].metric.Status)
	assert.Equal(t, "92%", calls[0].metric.Value)
	assert.Equal(t, "Green", calls[0].prevStatus)

	provider.SetMetrics(node1Endpoint, &ScrapedPayload{Node: "node-1", Monitors: []ScrapedMetric{
		{ID: "disk_data", Status: "Green", Value: "50%"},
	}})
	agg.scrapeAll(t.Context())

	calls = rec.take()
	require.Len(t, calls, 1, "recovery to Green should alert")
	assert.Equal(t, "Green", calls[0].metric.Status)
	assert.Equal(t, "Red", calls[0].prevStatus)
}

func TestAggregatorMetricNoChangeNoAlert(t *testing.T) {
	agg, provider, rec := newMetricTestAggregator(ScrapedMetric{ID: "disk_data", Status: "Red", Value: "92%"})
	agg.scrapeAll(t.Context())
	require.Len(t, rec.take(), 1)

	// Same status with a different value is not a status change.
	provider.SetMetrics(node1Endpoint, &ScrapedPayload{Node: "node-1", Monitors: []ScrapedMetric{
		{ID: "disk_data", Status: "Red", Value: "93%"},
	}})
	agg.scrapeAll(t.Context())

	assert.Empty(t, rec.take())
}

func TestAggregatorMetricComparesWithLastSuccessfulScrape(t *testing.T) {
	agg, provider, rec := newMetricTestAggregator(ScrapedMetric{ID: "disk_data", Status: "Red", Value: "92%"})
	agg.scrapeAll(t.Context())
	require.Len(t, rec.take(), 1)

	provider.SetScrapeError(node1Endpoint, fmt.Errorf("timeout"))
	agg.scrapeAll(t.Context())
	provider.SetScrapeError(node1Endpoint, nil)
	agg.scrapeAll(t.Context())

	assert.Empty(t, rec.take(), "a failed scrape in between should not reset metric history")
}

func TestAggregatorNodeDownAndRecoveryPush(t *testing.T) {
	nodes := []NodeEndpoint{{Name: "node-1", Address: "10.0.0.1", Port: 8080}}
	provider := NewMockProvider(nodes, map[string]*ScrapedPayload{node1Endpoint: {Node: "node-1"}})

	type availCall struct {
		node      string
		available bool
		message   string
	}
	var mu sync.Mutex
	var calls []availCall
	push := func(node string, available bool, message string) {
		mu.Lock()
		defer mu.Unlock()
		calls = append(calls, availCall{node, available, message})
	}
	agg := NewAggregator(provider, "app=lmon-node", 8080, "/metrics", time.Minute, push)

	agg.scrapeAll(t.Context())
	provider.SetScrapeError(node1Endpoint, fmt.Errorf("connection refused"))
	agg.scrapeAll(t.Context())
	agg.scrapeAll(t.Context()) // still down: no repeat
	provider.SetScrapeError(node1Endpoint, nil)
	agg.scrapeAll(t.Context())

	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, []availCall{
		{"node-1", false, "connection refused"},
		{"node-1", true, "node recovered"},
	}, calls)
}

func TestAggregatorMetricMissingFromOneScrapeKeepsStatus(t *testing.T) {
	agg, provider, rec := newMetricTestAggregator(
		ScrapedMetric{ID: "cpu", Status: "Green"},
		ScrapedMetric{ID: "disk_data", Status: "Red", Value: "92%"},
	)
	agg.scrapeAll(t.Context())
	require.Len(t, rec.take(), 1)

	provider.SetMetrics(node1Endpoint, &ScrapedPayload{Node: "node-1", Monitors: []ScrapedMetric{{ID: "cpu", Status: "Green"}}})
	agg.scrapeAll(t.Context())
	provider.SetMetrics(node1Endpoint, &ScrapedPayload{Node: "node-1", Monitors: []ScrapedMetric{
		{ID: "cpu", Status: "Green"},
		{ID: "disk_data", Status: "Red", Value: "92%"},
	}})
	agg.scrapeAll(t.Context())

	assert.Empty(t, rec.take(), "a metric that returns with the same status is not a first sighting")
}

func TestAggregatorKeepsHistoryOfUndiscoveredNode(t *testing.T) {
	agg, provider, rec := newMetricTestAggregator(ScrapedMetric{ID: "disk_data", Status: "Red", Value: "92%"})
	agg.scrapeAll(t.Context())
	require.Len(t, rec.take(), 1)

	// A rollout gap: the node drops out of discovery for one scrape.
	provider.SetNodes(nil)
	agg.scrapeAll(t.Context())
	_, ok := agg.lastStatus.Load("node-1")
	assert.True(t, ok, "history survives a missed discovery")

	provider.SetNodes([]NodeEndpoint{{Name: "node-1", Address: "10.0.0.1", Port: 8080}})
	agg.scrapeAll(t.Context())
	assert.Empty(t, rec.take(), "a returning node does not re-alert unchanged metrics")
}
