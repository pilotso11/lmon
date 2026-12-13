// Package aggregator provides cluster-wide monitoring by discovering and scraping
// lmon node agents running as a DaemonSet in Kubernetes.
package aggregator

import (
	"context"
	"fmt"
	"log"
	"sync"
	"time"

	"github.com/puzpuzpuz/xsync/v4"
)

// NodeEndpoint represents a discovered lmon node agent.
type NodeEndpoint struct {
	Name    string
	Address string
	Port    int
}

// ScrapedMetric represents a single monitor metric scraped from a node.
type ScrapedMetric struct {
	ID          string `json:"id"`
	Type        string `json:"type"`
	DisplayName string `json:"display_name,omitempty"`
	Status      string `json:"status"`
	Value       string `json:"value"`
	Message     string `json:"message"`
}

// ScrapedPayload is the result of scraping a node's /metrics endpoint.
type ScrapedPayload struct {
	Node      string          `json:"node"`
	Timestamp time.Time       `json:"timestamp"`
	Monitors  []ScrapedMetric `json:"monitors"`
}

// NodeResult holds the scraped metrics from a single node.
type NodeResult struct {
	Node      string
	Timestamp time.Time
	Metrics   *ScrapedPayload
	Error     string
	Available bool
}

// Provider abstracts node discovery and metrics scraping for testability.
type Provider interface {
	DiscoverNodes(ctx context.Context, label string) ([]NodeEndpoint, error)
	ScrapeMetrics(ctx context.Context, endpoint string) (*ScrapedPayload, error)
}

// PushFunc is called when a node's availability state changes.
type PushFunc func(node string, available bool, message string)

// MetricPushFunc is called when a scraped metric's status differs from the
// previous successful scrape of the same node, or when a metric is first seen
// in a non-Green status. prevStatus is empty on first sighting.
type MetricPushFunc func(node string, metric ScrapedMetric, prevStatus string)

// Aggregator discovers lmon nodes and scrapes their /metrics endpoints.
type Aggregator struct {
	results        *xsync.Map[string, NodeResult]
	provider       Provider
	nodeLabel      string
	nodePort       int
	metricsPath    string
	scrapeInterval time.Duration
	push           PushFunc
	metricPush     MetricPushFunc
	// lastStatus maps node name to metric ID to the last status seen in a
	// successful scrape. Each node is scraped by one goroutine at a time.
	// Entries are kept when a node drops out of discovery so a rollout gap
	// does not re-alert; node names are stable, so the map stays bounded.
	lastStatus *xsync.Map[string, map[string]string]
	cancel     context.CancelFunc
	wg         sync.WaitGroup
	startOnce  sync.Once
}

// NewAggregator creates a new Aggregator with the given configuration.
func NewAggregator(provider Provider, nodeLabel string, nodePort int, metricsPath string, scrapeInterval time.Duration, push PushFunc) *Aggregator {
	if metricsPath == "" {
		metricsPath = "/metrics"
	}
	if nodePort == 0 {
		nodePort = 8080
	}
	return &Aggregator{
		results:        xsync.NewMap[string, NodeResult](),
		provider:       provider,
		nodeLabel:      nodeLabel,
		nodePort:       nodePort,
		metricsPath:    metricsPath,
		scrapeInterval: scrapeInterval,
		push:           push,
		lastStatus:     xsync.NewMap[string, map[string]string](),
	}
}

// SetMetricPush sets the callback for scraped metric status changes.
// Call it before Start.
func (a *Aggregator) SetMetricPush(push MetricPushFunc) {
	a.metricPush = push
}

// Start begins the aggregator's discovery and scrape loop.
// Safe to call only once; subsequent calls are no-ops. Thread-safe.
func (a *Aggregator) Start(ctx context.Context) {
	a.startOnce.Do(func() {
		ctx, a.cancel = context.WithCancel(ctx)
		a.wg.Add(1)
		go a.loop(ctx)
	})
}

// Stop stops the aggregator and waits for the loop to finish.
func (a *Aggregator) Stop() {
	if a.cancel != nil {
		a.cancel()
	}
	a.wg.Wait()
}

// Results returns a snapshot of all node results.
func (a *Aggregator) Results() map[string]NodeResult {
	return xsync.ToPlainMap(a.results)
}

func (a *Aggregator) loop(ctx context.Context) {
	defer a.wg.Done()

	// Initial scrape
	a.scrapeAll(ctx)

	ticker := time.NewTicker(a.scrapeInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			a.scrapeAll(ctx)
		}
	}
}

func (a *Aggregator) scrapeAll(ctx context.Context) {
	nodes, err := a.provider.DiscoverNodes(ctx, a.nodeLabel)
	if err != nil {
		log.Printf("Aggregator: discovery error: %v", err)
		return
	}

	// Scrape all nodes in parallel
	var wg sync.WaitGroup
	for _, node := range nodes {
		wg.Add(1)
		go func(n NodeEndpoint) {
			defer wg.Done()
			a.scrapeNode(ctx, n)
		}(node)
	}
	wg.Wait()

	// Mark nodes that disappeared as unavailable
	a.results.Range(func(name string, result NodeResult) bool {
		found := false
		for _, n := range nodes {
			if n.Name == name {
				found = true
				break
			}
		}
		if !found {
			if result.Available {
				a.results.Store(name, NodeResult{
					Node:      name,
					Timestamp: time.Now(),
					Available: false,
					Error:     "node no longer discovered",
				})
				if a.push != nil {
					a.push(name, false, "node no longer discovered")
				}
			}
		}
		return true
	})
}

func (a *Aggregator) scrapeNode(ctx context.Context, node NodeEndpoint) {
	endpoint := fmt.Sprintf("http://%s:%d%s", node.Address, a.nodePort, a.metricsPath)
	metrics, err := a.provider.ScrapeMetrics(ctx, endpoint)

	prev, hasPrev := a.results.Load(node.Name)

	if err != nil {
		result := NodeResult{
			Node:      node.Name,
			Timestamp: time.Now(),
			Available: false,
			Error:     err.Error(),
		}
		a.results.Store(node.Name, result)

		// Fire webhook if state changed
		if a.push != nil && (!hasPrev || prev.Available) {
			a.push(node.Name, false, err.Error())
		}
		return
	}

	result := NodeResult{
		Node:      node.Name,
		Timestamp: time.Now(),
		Metrics:   metrics,
		Available: true,
	}
	a.results.Store(node.Name, result)

	// Fire webhook on recovery
	if a.push != nil && hasPrev && !prev.Available {
		a.push(node.Name, true, "node recovered")
	}

	a.pushMetricChanges(node.Name, metrics.Monitors)
}

func (a *Aggregator) pushMetricChanges(node string, metrics []ScrapedMetric) {
	prevStatuses, _ := a.lastStatus.Load(node)
	// Merge into a copy so a metric missing from one scrape keeps its last
	// status and does not re-alert as a first sighting when it returns.
	statuses := make(map[string]string, len(prevStatuses)+len(metrics))
	for id, status := range prevStatuses {
		statuses[id] = status
	}
	for _, m := range metrics {
		statuses[m.ID] = m.Status
		if a.metricPush == nil {
			continue
		}
		prevStatus, seen := prevStatuses[m.ID]
		// A node that is already broken when first scraped must still alert.
		if (seen && prevStatus != m.Status) || (!seen && m.Status != "Green") {
			a.metricPush(node, m, prevStatus)
		}
	}
	a.lastStatus.Store(node, statuses)
}
