package web

import (
	"net/http"
	"os"
	"sort"
	"time"

	"lmon/monitors"
)

// MetricsPayload is the JSON response for the /metrics endpoint.
type MetricsPayload struct {
	Node      string          `json:"node"`
	Timestamp time.Time       `json:"timestamp"`
	Monitors  []MonitorMetric `json:"monitors"`
}

// MonitorMetric represents a single monitor's status in the metrics payload.
type MonitorMetric struct {
	ID          string `json:"id"`
	Type        string `json:"type"`
	DisplayName string `json:"display_name,omitempty"`
	Status      string `json:"status"`
	Value       string `json:"value"`
	Message     string `json:"message"`
}

// handleMetrics responds with JSON containing all monitor results.
func (s *Server) handleMetrics(w http.ResponseWriter, _ *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()

	metrics := buildMetrics(s.monitor.Results())

	payload := MetricsPayload{
		Node:      nodeName(),
		Timestamp: time.Now().UTC(),
		Monitors:  metrics,
	}

	s.writeJson(w, payload)
}

// nodeName identifies this lmon instance in /metrics and database snapshots.
// In Kubernetes the hostname is the pod name, which changes on every rollout,
// so LMON_NODE_NAME (set from spec.nodeName) is preferred when present.
func nodeName() string {
	if name := os.Getenv("LMON_NODE_NAME"); name != "" {
		return name
	}
	hostname, _ := os.Hostname()
	return hostname
}

// buildMetrics converts monitor results to metrics sorted by ID for deterministic output.
func buildMetrics(results map[string]monitors.Result) []MonitorMetric {
	metrics := make([]MonitorMetric, 0, len(results))
	for id, r := range results {
		metrics = append(metrics, MonitorMetric{
			ID:          id,
			Type:        r.Group,
			DisplayName: r.DisplayName,
			Status:      r.Status.String(),
			Value:       r.Value,
			Message:     r.Value2,
		})
	}
	sort.Slice(metrics, func(i, j int) bool {
		return metrics[i].ID < metrics[j].ID
	})
	return metrics
}
