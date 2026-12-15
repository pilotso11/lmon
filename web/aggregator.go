package web

import (
	"html/template"
	"log"
	"maps"
	"net/http"
	"sort"
	"time"

	"lmon/aggregator"
	"lmon/monitors/disk"
	"lmon/monitors/healthcheck"
	"lmon/monitors/ping"
)

// AggregatorNodeData holds the display data for a single node in the aggregator view.
type AggregatorNodeData struct {
	Name      string
	Available bool
	Error     string
	Monitors  []aggregator.ScrapedMetric
	Timestamp string
}

// handleAggregator returns a handler that renders the aggregator dashboard.
func (s *Server) handleAggregator(agg *aggregator.Aggregator) http.HandlerFunc {
	// Parse templates once
	templ, err := template.ParseFS(templateFS, "templates/*.html")
	if err != nil {
		log.Printf("handleAggregator (Parse Error): %v", err)
		return func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "Internal Server Error: template parse issue", http.StatusInternalServerError)
		}
	}

	return func(w http.ResponseWriter, r *http.Request) {
		// Copy config values under lock, then release before I/O
		s.mu.Lock()
		title := s.config.Monitoring.System.Title
		interval := s.config.Monitoring.Interval
		s.mu.Unlock()

		results := agg.Results()
		nodes := make([]AggregatorNodeData, 0, len(results))

		for name, result := range results {
			nodeData := AggregatorNodeData{
				Name:      name,
				Available: result.Available,
				Error:     result.Error,
				Timestamp: result.Timestamp.Format("15:04:05 UTC"),
			}
			if result.Metrics != nil {
				nodeData.Monitors = result.Metrics.Monitors
			}
			nodes = append(nodes, nodeData)
		}

		// Sort nodes by name for consistent display
		sort.Slice(nodes, func(i, j int) bool {
			return nodes[i].Name < nodes[j].Name
		})

		data := map[string]any{
			"title":            title,
			"dashboard_title":  title,
			"refresh_interval": interval,
			"Nodes":            nodes,
			"ActivePage":       "aggregator",
			// header.html and footer.html print these for every page.
			"default_disk_icon":   disk.Icon,
			"default_health_icon": healthcheck.Icon,
			"default_ping_icon":   ping.Icon,
			"default_docker_icon": "box",
			"UpdateAt":            time.Now().Format("2006-01-02 15:04:05Z"),
		}
		maps.Copy(data, s.pageAuthData(r))

		t := templ.Lookup("aggregator.html")
		if t == nil {
			http.Error(w, "Template not found", http.StatusNotFound)
			return
		}

		if err := templ.ExecuteTemplate(w, "aggregator.html", data); err != nil {
			log.Printf("handleAggregator template error: %v", err)
			http.Error(w, "Template error", http.StatusInternalServerError)
		}
	}
}

// SetupAggregatorRoutes makes "/" and "/index.html" serve the aggregator view.
// The routes are already registered by setupRoutes; registering them again
// would make http.ServeMux panic, so only the handler is swapped.
func (s *Server) SetupAggregatorRoutes(agg *aggregator.Aggregator) {
	h := s.handleAggregator(agg)
	s.dashboard.Store(&h)
}
