// Package web provides the HTTP server and web interface for lmon,
// including API endpoints for monitoring, configuration, and static content.
package web

import (
	"context"
	"embed"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"log"
	"maps"
	"net"
	"net/http"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"lmon/aggregator"
	"lmon/config"
	"lmon/db"
	"lmon/monitors"
	"lmon/monitors/disk"
	"lmon/monitors/docker"
	"lmon/monitors/healthcheck"
	"lmon/monitors/k8scnpg"
	"lmon/monitors/k8sevents"
	"lmon/monitors/k8snodes"
	"lmon/monitors/k8sservice"
	"lmon/monitors/mapper"
	"lmon/monitors/ping"
	"lmon/monitors/system"
	"lmon/webhook"
)

type IconItem struct {
	Name string // Name of the Icon, used for display and identification.
	Icon string // Icon class Name, e.g., "bi-cpu" for Bootstrap Icons.
}

func defaultIconList() []IconItem {
	return []IconItem{
		{Name: "cpu", Icon: "bi-cpu"},
		{Name: "memory", Icon: "bi-memory"},
		{Name: "sd-card", Icon: "bi-sd-card"},
		{Name: "hdd", Icon: "bi-hdd"},
		{Name: "hdd-network", Icon: "bi-hdd-network"},
		{Name: "hdd-rack", Icon: "bi-hdd-rack"},
		{Name: "device-hdd", Icon: "bi-device-hdd"},
		{Name: "database", Icon: "bi-database"},
		{Name: "pc-horizontal", Icon: "bi-pc-horizontal"},
		{Name: "pc", Icon: "bi-pc"},
		{Name: "activity", Icon: "bi-activity"},
		{Name: "heart-pulse", Icon: "bi-heart-pulse"},
		{Name: "speedometer", Icon: "bi-speedometer"},
		{Name: "speedometer2", Icon: "bi-speedometer2"},
		{Name: "bar-chart", Icon: "bi-bar-chart"},
		{Name: "graph-up", Icon: "bi-graph-up"},
		{Name: "router", Icon: "bi-router"},
		{Name: "wifi", Icon: "bi-wifi"},
		{Name: "house", Icon: "bi-house"},
		{Name: "building", Icon: "bi-building"},
		{Name: "lightning", Icon: "bi-lightning"},
		{Name: "lightbulb", Icon: "bi-lightbulb"},
		{Name: "lamp", Icon: "bi-lamp"},
		{Name: "at", Icon: "bi-at"},
		{Name: "battery", Icon: "bi-battery"},
		{Name: "globe", Icon: "bi-globe"},
		{Name: "printer", Icon: "bi-printer"},
		{Name: "folder", Icon: "bi-folder"},
		{Name: "shield", Icon: "bi-shield"},
		{Name: "collection", Icon: "bi-collection"},
		{Name: "envelope", Icon: "bi-envelope"},
		{Name: "inbox", Icon: "bi-inbox"},
		{Name: "people", Icon: "bi-people"},
		{Name: "person-circle", Icon: "bi-person-circle"},
		{Name: "webcam", Icon: "bi-webcam"},
		{Name: "volume-up", Icon: "bi-volume-up"},
		{Name: "voicemail", Icon: "bi-voicemail"},
		{Name: "tv", Icon: "bi-tv"},
	}
}

type customResponseWriter struct {
	writer http.ResponseWriter // Pointer to the HTTP response writer for writing responses.
	code   int
	// api passes 404s through: JSON clients can't read the HTML 404 page.
	api bool
}

func (w *customResponseWriter) Write(data []byte) (int, error) {
	if w.code != http.StatusNotFound || w.api {
		return w.writer.Write(data)
	}
	// fake it if we're returning an error
	return len(data), nil
}

func (w *customResponseWriter) WriteHeader(status int) {
	w.code = status
	if w.code != http.StatusNotFound || w.api {
		w.writer.WriteHeader(status)
		return
	}
}

func (w *customResponseWriter) Header() http.Header {
	return w.writer.Header()
}

// Server encapsulates the HTTP server, configuration, and monitoring services.
// It manages the lifecycle of the web server, routes, and provides thread-safe access to configuration.
type Server struct {
	mu              sync.Mutex                // Mutex to protect concurrent access to config.
	changeMu        sync.Mutex                // Serialises config changes and refreshes, which call the store without holding mu.
	config          *config.Config            // Application configuration.
	loader          *config.Loader            // Configuration loader for persisting config changes.
	monitor         *monitors.Service         // Monitoring service for system and custom checks.
	httpServer      *http.Server              // Underlying HTTP server instance.
	ctx             context.Context           // Context for server lifecycle and cancellation.
	router          *http.ServeMux            // HTTP request router.
	ServerUrl       string                    // URL where the server is accessible.
	mapper          mapper.Mapper             // Mapper for creating monitor implementations from config.
	listener        net.Listener              // Network listener for incoming connections.
	store           db.Store                  // Optional database store for metrics persistence.
	auth            atomic.Pointer[authState] // Optional logins; nil means they are off.
	writer          *db.BufferedWriter        // Optional buffered writer for async DB writes.
	snapshotStarted bool                      // Guards against multiple startSnapshotWriter calls.
	wg              sync.WaitGroup            // Tracks background goroutines for clean shutdown.
	// dashboard serves "/" and "/index.html". It is swapped for the aggregator
	// view after routes are registered, while requests may be in flight.
	dashboard atomic.Pointer[http.HandlerFunc]
}

// NewServerWithContext creates a new Server instance using the provided context, configuration,
// configuration loader, monitoring service, and mapper implementation.
// If the port in the config is set to 0, the server will listen on a random available port.
// Returns the initialized Server or an error if setup fails.
// the server will listen on a random available port.
func NewServerWithContext(ctx context.Context, cfg *config.Config, loader *config.Loader, monitorService *monitors.Service, builder mapper.Mapper) (*Server, error) {
	// Create router
	router := http.NewServeMux()

	// Create server
	server := &Server{
		config:  cfg,
		monitor: monitorService,
		router:  router,
		ctx:     ctx,
		mapper:  builder,
		loader:  loader,
	}

	addr := fmt.Sprintf("%s:%d", server.config.Web.Host, server.config.Web.Port)
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}
	server.ServerUrl = "http://" + ln.Addr().String()
	server.listener = ln

	server.httpServer = &http.Server{
		Addr:              ln.Addr().String(),
		Handler:           LoggingHandler(http.HandlerFunc(server.serveWithAuth)),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	// Setup push to webhook callback
	server.monitor.SetPush(server.pushToWebhook)

	// Setup routes
	server.setupRoutes(ctx)

	err = server.SetConfig(ctx, cfg.Monitoring)
	if err != nil && loader.UsesStore() && loader.Ready() == nil {
		// A stored config that can't be applied must not stop lmon, or every
		// restart fails the same way. Run on the local file as when the store
		// is unreachable; the next change replaces it, a refresh retries it.
		var local *config.Config
		if local, err = loader.UseLocalFile(err); err == nil {
			// main already used these startup settings.
			local.Web, local.Kubernetes = cfg.Web, cfg.Kubernetes
			local.Aggregator, local.Database = cfg.Aggregator, cfg.Database
			server.config = local
			err = server.SetConfig(ctx, local.Monitoring)
		}
	}
	if err != nil {
		log.Printf("NewServerWithContext: %v", err)
		return nil, fmt.Errorf("failed to set initial configuration: %w", err)
	}
	server.seed(ctx)

	// Automatically stop the server when the context is cancelled.
	go func() {
		<-ctx.Done()
		log.Printf("Shutting down")
	}()

	return server, nil
}

// setFrameHeaders stops other sites framing lmon. The UI can delete monitors
// and restart containers, so it must not be clickjacked, logins or not.
func setFrameHeaders(w http.ResponseWriter) {
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Content-Security-Policy", "frame-ancestors 'none'")
}

func LoggingHandler(router http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		// Log the request

		cw := customResponseWriter{writer: w, api: strings.HasPrefix(r.URL.Path, "/api/")}
		// Call the actual handler
		router.ServeHTTP(&cw, r)

		if cw.code == http.StatusNotFound && !cw.api {
			http.Redirect(w, r, "/static/404.html", http.StatusFound)
		}

		elapsedTime := time.Since(start)
		log.Printf("[%v] (%d) %s %s %s %v", start.Format("2006-01-02 15:04:05.000"), cw.code, r.Method, r.URL.Path, r.RemoteAddr, elapsedTime)
	})
}

// Start launches the web server in a separate goroutine.
// Returns immediately after starting the server. The server will listen for incoming HTTP requests.
func (s *Server) Start(ctx context.Context) {
	rootUrl := "http://[::]"
	url := strings.Replace(s.ServerUrl, rootUrl, "http://localhost", 1)

	log.Printf("Starting webserver on: %v", url)
	go func() {
		_ = s.httpServer.Serve(s.listener)
	}()

	s.startSnapshotWriter(ctx)

	go func() {
		<-ctx.Done()
		log.Printf("Webserver stopping")
		if err := s.Stop(); err != nil {
			log.Printf("Error stopping webserver: %v", err)
		}
	}()
}

// startSnapshotWriter starts a background goroutine that periodically writes
// monitor results to the database via the buffered writer.
// Safe to call only once; subsequent calls are no-ops.
func (s *Server) startSnapshotWriter(ctx context.Context) {
	s.mu.Lock()
	if s.snapshotStarted {
		s.mu.Unlock()
		return
	}
	writer := s.writer
	interval := s.config.Monitoring.Interval
	if writer == nil {
		s.mu.Unlock()
		return
	}
	s.snapshotStarted = true
	s.mu.Unlock()

	if interval <= 0 {
		interval = 60
	}

	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		node := nodeName()
		ticker := time.NewTicker(time.Duration(interval) * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				results := s.monitor.Results()
				writer.Write(resultsToSnapshots(node, results))
			}
		}
	}()
}

// measuredValue matches values that start with a percentage or a millisecond
// time, such as "42.3% used", "85.5% (4 CPUs)" and "12 ms". Other values
// (pod counts, status codes, issue text) have no comparable number.
var measuredValue = regexp.MustCompile(`^(-?\d+(?:\.\d+)?)(?:%| ms\b)`)

// resultsToSnapshots converts monitor results to database snapshots.
func resultsToSnapshots(node string, results map[string]monitors.Result) []db.MonitorSnapshot {
	now := time.Now().UTC()
	snapshots := make([]db.MonitorSnapshot, 0, len(results))
	for id, r := range results {
		var val *float64
		if m := measuredValue.FindStringSubmatch(r.Value); m != nil {
			if v, err := strconv.ParseFloat(m[1], 64); err == nil {
				val = &v
			}
		}
		snapshots = append(snapshots, db.MonitorSnapshot{
			RecordedAt:  now,
			Node:        node,
			MonitorID:   id,
			MonitorType: r.Group,
			Status:      r.Status.String(),
			Value:       val,
			Message:     r.Value,
		})
	}
	return snapshots
}

// Stop gracefully shuts down the web server, waits for background goroutines
// (including the snapshot writer) to finish, then returns.
// Returns an error if shutdown fails.
func (s *Server) Stop() error {
	if s.httpServer != nil {
		log.Printf("Stopping webserver")
		// Create a timeout context for shutdown
		ctx, cancel := context.WithTimeout(s.ctx, 5*time.Second)
		defer cancel()
		err := s.httpServer.Shutdown(ctx)
		// Wait for background goroutines (snapshot writer) to exit
		s.wg.Wait()
		return err
	}
	return nil
}

// SetStore sets the optional database store for metrics persistence.
func (s *Server) SetStore(store db.Store) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.store = store
}

// SetWriter sets the optional buffered writer for async database writes.
func (s *Server) SetWriter(writer *db.BufferedWriter) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.writer = writer
}

func (s *Server) serveDashboard(w http.ResponseWriter, r *http.Request) {
	(*s.dashboard.Load())(w, r)
}

// setupRoutes registers all HTTP endpoints and their handlers for the web server.
// This includes static assets, health checks, dashboard pages, and API endpoints for monitoring and configuration.
func (s *Server) setupRoutes(ctx context.Context) {

	templateHandler := s.handleTemplate()

	// Serve static files (e.g., favicon)
	s.router.HandleFunc("GET /static/", s.handleStatic)

	// Health check endpoint for liveness/readiness probes
	s.router.HandleFunc("GET /healthz", s.handleHealthCheck)

	// Metrics endpoint for aggregator scraping
	s.router.HandleFunc("GET /metrics", s.handleMetrics)

	// Endpoint to test webhook integration
	s.router.HandleFunc("POST /testhook", s.handleTestWebhook(ctx))

	// Main dashboard and configuration pages
	dashboard := http.HandlerFunc(templateHandler)
	s.dashboard.Store(&dashboard)
	s.router.HandleFunc("GET /", s.serveDashboard)
	s.router.HandleFunc("GET /index.html", s.serveDashboard)
	s.router.HandleFunc("GET /config", templateHandler)
	s.router.HandleFunc("GET /mobile", templateHandler)

	// API endpoints for monitoring data and configuration management
	s.router.HandleFunc("GET /api/items", s.handleGetItems)
	s.router.HandleFunc("GET /api/items/{group}/{id}", s.handleGetItem)
	s.router.HandleFunc("GET /api/config", s.handleGetConfig)
	s.router.HandleFunc("POST /api/config/interval", s.handleIntervalUpdate(ctx))
	s.router.HandleFunc("POST /api/config/system", s.handleUpdateSystemConfig(ctx))
	s.router.HandleFunc("POST /api/config/disk/{id}", s.handleAddDiskMonitor(ctx))
	s.router.HandleFunc("POST /api/config/health/{id}", s.handleAddHealthCheck(ctx))
	s.router.HandleFunc("POST /api/config/ping/{id}", s.handleAddPingMonitor(ctx))
	s.router.HandleFunc("POST /api/config/docker/{id}", s.handleAddDockerMonitor(ctx))
	s.router.HandleFunc("POST /api/config/k8sevents/{id}", s.handleAddK8sEventsMonitor(ctx))
	s.router.HandleFunc("POST /api/config/k8snodes/{id}", s.handleAddK8sNodesMonitor(ctx))
	s.router.HandleFunc("POST /api/config/k8sservice/{id}", s.handleAddK8sServiceMonitor(ctx))
	s.router.HandleFunc("POST /api/config/k8scnpg/{id}", s.handleAddK8sCNPGMonitor(ctx))
	s.router.HandleFunc("POST /api/config/webhook", s.handleUpdateWebhook(ctx))
	s.router.HandleFunc("POST /api/action/docker/{id}/restart", s.handleRestartDockerContainers(ctx))
	s.router.HandleFunc("POST /api/action/healthcheck/{id}/restart", s.handleRestartHealthcheckContainers(ctx))
	s.router.HandleFunc("DELETE /api/config/{type}/{id}", s.handleDeleteMonitor(ctx))

	// Database history and summary API endpoints (optional, require database)
	s.router.HandleFunc("GET /api/history", s.handleGetHistory)
	s.router.HandleFunc("GET /api/summary", s.handleGetSummary)

	// History page (template-rendered)
	s.router.HandleFunc("GET /history", s.handleHistoryPage)

	// User management (admin only; 404 while logins are off)
	s.router.HandleFunc("GET /api/users", s.handleListUsers)
	s.router.HandleFunc("POST /api/users/{email}", s.handleCreateUser)
	s.router.HandleFunc("PUT /api/users/{email}", s.handleUpdateUser)
	s.router.HandleFunc("DELETE /api/users/{email}", s.handleDeleteUser)
}

// getResultArrow returns a unicode arrow indicating the trend of a monitor's status change.
func getResultArrow(prev monitors.Result, result monitors.Result) any {
	if prev.Status == monitors.RAGUnknown {
		return ""
	}
	if result.Status > prev.Status {
		return "\u2197" // trending up in health
	} else {
		return "\u2198" // trending down in health
	}
}

// pushToWebhook sends a notification to the configured webhook when a
// monitor's result changes. The message includes a timestamp.
func (s *Server) pushToWebhook(_ context.Context, m monitors.Monitor, prev monitors.Result, result monitors.Result) {
	s.SendWebhook(fmt.Sprintf("%s: %s %s [ %s ] (%s)", m.DisplayName(), result.Status.String(), getResultArrow(prev, result), result.Value, webhookTimestamp()))
}

func webhookTimestamp() string {
	return time.Now().UTC().Format("15:04:05 UTC")
}

// SendWebhook asynchronously sends msg to the configured webhook if it is enabled.
func (s *Server) SendWebhook(msg string) {
	s.mu.Lock()
	wh := s.config.Webhook
	s.mu.Unlock()
	if !wh.Enabled {
		return
	}
	go func() {
		err := webhook.Send(s.ctx, wh.URL, msg)
		if err != nil {
			// webhook.Send errors omit the URL, which is a credential.
			log.Printf("SendWebhook: %v", err)
		}
	}()
}

// PushNodeAvailability sends a webhook when a node agent becomes unavailable or recovers.
// It matches aggregator.PushFunc.
func (s *Server) PushNodeAvailability(node string, available bool, message string) {
	if available {
		s.SendWebhook(fmt.Sprintf("%s: %s (%s)", node, message, webhookTimestamp()))
		return
	}
	s.SendWebhook(fmt.Sprintf("%s: node unavailable: %s (%s)", node, message, webhookTimestamp()))
}

// PushNodeMetric sends a webhook when a scraped node metric changes status.
// It matches aggregator.MetricPushFunc.
func (s *Server) PushNodeMetric(node string, m aggregator.ScrapedMetric, prevStatus string) {
	name := m.DisplayName
	if name == "" {
		name = m.ID
	}
	arrow := getResultArrow(monitors.Result{Status: parseRAG(prevStatus)}, monitors.Result{Status: parseRAG(m.Status)})
	s.SendWebhook(fmt.Sprintf("%s: %s: %s %s [ %s ] (%s)", node, name, m.Status, arrow, m.Value, webhookTimestamp()))
}

// parseRAG reverses monitors.RAG.String for statuses received over /metrics.
func parseRAG(status string) monitors.RAG {
	for _, r := range []monitors.RAG{monitors.RAGGreen, monitors.RAGAmber, monitors.RAGRed, monitors.RAGError} {
		if r.String() == status {
			return r
		}
	}
	return monitors.RAGUnknown
}

// handleHealthCheck responds with HTTP 200 OK for health check probes.
// Used for liveness/readiness checks.
func (s *Server) handleHealthCheck(w http.ResponseWriter, _ *http.Request) {
	http.Error(w, http.StatusText(http.StatusOK), http.StatusOK)
}

// handleTestWebhook handles a POST request to test webhook integration.
// Expects a JSON body with a "text" field. Responds with HTTP 200 OK.
func (s *Server) handleTestWebhook(_ context.Context) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var hook webhook.Payload
		ok := s.unmarshallBody(w, r, &hook)
		if !ok {
			return
		}
		log.Printf("handleTestWebhook: %v", hook)
		if s.mapper.Impls.Webhook != nil {
			s.mapper.Impls.Webhook(hook.Text)
		}
		http.Error(w, http.StatusText(http.StatusOK), http.StatusOK)
	}
}

//go:embed static/*
var staticFS embed.FS

// handleStatic serves static files such as favicon or other assets under /static/.
// Uses Go's embed.FS for serving files. Returns 404 for missing files.
func (s *Server) handleStatic(w http.ResponseWriter, r *http.Request) {
	http.ServeFileFS(w, r, staticFS, r.URL.Path)
}

//go:embed templates/*
var templateFS embed.FS

// handleTemplate returns an HTTP handler function that renders the main dashboard or configuration page.
// Uses the embedded index.html and config.html templates and injects configuration values.
func (s *Server) handleTemplate() func(w http.ResponseWriter, r *http.Request) {
	// Load templates
	templ, err := template.ParseFS(templateFS, "templates/*.html")
	if err != nil {
		log.Printf("handleTemplate (Parse Error): %v", err)
		return func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "Internal Server Error: template parse issue, check logs", http.StatusInternalServerError)
		}
	}
	log.Printf("handleTemplate: templates loaded")

	// Handler
	return func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()

		// select the template based on the URL path
		page := "404.html"
		activeTemplate := "dashboard"
		switch r.URL.Path {
		case "/", "index.html":
			page = "index.html"
			activeTemplate = "dashboard"
		case "/config":
			page = "config.html"
			activeTemplate = "config"
		case "/mobile":
			page = "mobile.html"
			activeTemplate = "mobile"
		default:
			page = r.URL.Path[1:]
		}

		items := s.joinConfigToResults(s.monitor.Results())
		systemItems := make([]UIResult, 0, 2)
		diskItems := make([]UIResult, 0, len(items))
		healthItems := make([]UIResult, 0, len(items))
		mobileItems := make([]UIResult, 0, len(items))
		pingItems := make([]UIResult, 0, len(items))
		dockerItems := make([]UIResult, 0, len(items))
		k8sEventsItems := make([]UIResult, 0)
		k8sNodesItems := make([]UIResult, 0)
		k8sServiceItems := make([]UIResult, 0)
		k8sCNPGItems := make([]UIResult, 0)
		for _, item := range items {
			switch item.Group {
			case system.Group:
				systemItems = append(systemItems, item)
			case disk.Group:
				diskItems = append(diskItems, item)
			case healthcheck.Group:
				healthItems = append(healthItems, item)
			case docker.Group:
				dockerItems = append(dockerItems, item)
			case ping.Group:
				pingItems = append(pingItems, item)
			case k8sevents.Group:
				k8sEventsItems = append(k8sEventsItems, item)
			case k8snodes.Group:
				k8sNodesItems = append(k8sNodesItems, item)
			case k8sservice.Group:
				k8sServiceItems = append(k8sServiceItems, item)
			case k8scnpg.Group:
				k8sCNPGItems = append(k8sCNPGItems, item)
			}
			mobileItems = append(mobileItems, item)
		}

		// sort mobileItems by status
		slices.SortFunc(mobileItems, func(a, b UIResult) int {
			return int(a.Status - b.Status)
		})
		// sort systemItems by display Name
		slices.SortFunc(systemItems, displayNameSorter)
		// sort diskItems by display Name
		slices.SortFunc(diskItems, displayNameSorter)
		// sort healthItems by display Name
		slices.SortFunc(healthItems, displayNameSorter)
		// sort dockerItems by display Name
		slices.SortFunc(dockerItems, displayNameSorter)
		// sort pingItems by display Name
		slices.SortFunc(pingItems, displayNameSorter)
		// sort k8s items by display Name
		slices.SortFunc(k8sEventsItems, displayNameSorter)
		slices.SortFunc(k8sNodesItems, displayNameSorter)
		slices.SortFunc(k8sServiceItems, displayNameSorter)
		slices.SortFunc(k8sCNPGItems, displayNameSorter)

		// Set even row for styling in mobile view
		for i, item := range mobileItems {
			item.EvenRow = i%2 == 0
			mobileItems[i] = item
		}

		// Template data
		data := map[string]any{
			"title":               s.config.Monitoring.System.Title,
			"dashboard_title":     s.config.Monitoring.System.Title,
			"refresh_interval":    s.config.Monitoring.Interval,
			"default_disk_icon":   disk.Icon,        // from monitors/disk.icon
			"default_health_icon": healthcheck.Icon, // from monitors/healthcheck.icon
			"default_ping_icon":   ping.Icon,        // from monitors/ping.icon
			"default_docker_icon": "box",            // Docker icon
			"SystemItems":         systemItems,
			"DiskItems":           diskItems,
			"HealthItems":         healthItems,
			"DockerItems":         dockerItems,
			"PingItems":           pingItems,
			"K8sEventsItems":      k8sEventsItems,
			"K8sNodesItems":       k8sNodesItems,
			"K8sServiceItems":     k8sServiceItems,
			"K8sCNPGItems":        k8sCNPGItems,
			"K8sEnabled":          s.config.Kubernetes.Enabled,
			"MobileItems":         mobileItems,
			"ActivePage":          activeTemplate,
			"UpdateAt":            time.Now().Format("2006-01-02 15:04:05Z"),
			"Config":              redactedConfig(s.config),
			"IconChoices":         defaultIconList(), // health
		}
		maps.Copy(data, s.pageAuthData(r))

		// Execute the template
		t := templ.Lookup(page)
		if t == nil {
			log.Printf("handleTemplate %v: template not found", page)
			http.Error(w, http.StatusText(http.StatusNotFound), http.StatusNotFound)
			return
		}
		err = templ.ExecuteTemplate(w, page, data)
		if err != nil {
			log.Printf("handleTemplate %v: %v", r.URL, err)
			http.Error(w, "Template error - check logs", http.StatusInternalServerError)
			return
		}
	}
}

func displayNameSorter(a, b UIResult) int {
	return strings.Compare(a.DisplayName, b.DisplayName)
}

// writeJson serializes the given data as JSON and writes it to the HTTP response.
// Sets the Content-Type header to application/json. Returns 500 on error.
func (s *Server) writeJson(w http.ResponseWriter, data any) {
	payload, err := json.Marshal(data)
	if err != nil {
		log.Printf("writeJson %v: %v", reflect.TypeOf(data), err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, err = w.Write(payload)
	if err != nil {
		log.Printf("writeJson %v: %v", reflect.TypeOf(data), err)
	}
}

// handleGetItems responds with a JSON object containing all monitored items and their statuses.
// Route: GET /api/items
func (s *Server) handleGetItems(w http.ResponseWriter, _ *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()

	results := s.joinConfigToResults(s.monitor.Results())
	s.writeJson(w, results)
}

func (s *Server) joinConfigToResults(items map[string]monitors.Result) map[string]UIResult {
	results := make(map[string]UIResult)
	for id, item := range items {
		failureCount := s.monitor.GetFailureCount(id)
		results[id] = newUIResult(id, item, s.config, failureCount)
	}
	return results
}

// handleGetItem responds with a JSON object for a specific monitored item, identified by its group and ID.
// Returns 404 if the item is not found.
// Route: GET /api/items/{group}/{id}
func (s *Server) handleGetItem(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()

	id := r.PathValue("id")
	group := r.PathValue("group")
	items := s.monitor.Results()
	name := group + "_" + id
	item, ok := items[name]
	if !ok {
		http.Error(w, http.StatusText(http.StatusNotFound), http.StatusBadRequest)
		log.Printf("handleGetItem: item not found: %s", id)
		return
	}
	failureCount := s.monitor.GetFailureCount(name)
	s.writeJson(w, newUIResult(name, item, s.config, failureCount))
}

// redactedValue replaces secrets in config sent to clients.
const redactedValue = "***"

// redactedConfig returns a copy of cfg with secrets replaced. The database URL
// can hold a password and a Slack webhook URL is itself a credential.
func redactedConfig(cfg *config.Config) *config.Config {
	redacted := *cfg
	if redacted.Database.URL != "" {
		redacted.Database.URL = redactedValue
	}
	if redacted.Webhook.URL != "" {
		redacted.Webhook.URL = redactedValue
	}
	return &redacted
}

// handleGetConfig responds with the current server configuration as JSON.
// Sensitive fields (database and webhook URLs) are redacted in the response.
// Route: GET /api/config
func (s *Server) handleGetConfig(w http.ResponseWriter, _ *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.writeJson(w, redactedConfig(s.config))
}

// unmarshallBody reads and unmarshals the JSON request body into the provided data structure.
// Returns true on success, or writes an error response and returns false on failure.
// Request bodies are limited to 1MB to prevent abuse.
func (s *Server) unmarshallBody(w http.ResponseWriter, r *http.Request, data any) bool {
	const maxBodySize = 1 << 20 // 1MB
	r.Body = http.MaxBytesReader(w, r.Body, maxBodySize)

	body, err := io.ReadAll(r.Body)
	if err != nil {
		log.Printf("unmarshallBody %s: %v", r.URL, err)
		http.Error(w, "request body too large or unreadable", http.StatusBadRequest)
		return false
	}

	err = json.Unmarshal(body, data)
	if err != nil {
		log.Printf("unmarshallBody %s: %v", r.URL, err)
		http.Error(w, "invalid JSON", http.StatusBadRequest)
		return false
	}
	return true
}

// handleUpdateSystemConfig processes a request to update the system configuration.
// Expects a JSON body with the new configuration.
// Route: POST /api/config/system
func (s *Server) handleUpdateSystemConfig(ctx context.Context) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var cfg config.SystemConfig
		ok := s.unmarshallBody(w, r, &cfg)
		if !ok {
			return
		}

		s.change(ctx, w, http.StatusBadRequest, func() error {
			s.config.Monitoring.System.Title = cfg.Title
			cpu, err := s.mapper.NewCpu(ctx, cfg.CPU)
			if err != nil {
				return err
			}
			// Preserve existing maintenance windows — the system form doesn't include maintenance fields
			s.monitor.Add(ctx, cpu)
			mem, err := s.mapper.NewMem(ctx, cfg.Memory)
			if err != nil {
				return err
			}
			s.monitor.Add(ctx, mem)
			return nil
		})
	}
}

// statusError is an error from a change with the HTTP status to answer with.
type statusError struct {
	code int
	msg  string
}

func (e statusError) Error() string { return e.msg }

// change applies a UI change to the running config and saves it. If another
// instance saved first, it reloads the stored config, applies the change once
// more and saves again; a stored config that can't be used is replaced by
// this node's config with the change. If the change can't be applied or saved, the running
// config goes back to what was last loaded or saved. failCode is the status for an error
// from apply, unless it is a statusError. apply runs under s.mu; the store is
// only called without s.mu, so dashboards and webhooks never wait for it.
func (s *Server) change(ctx context.Context, w http.ResponseWriter, failCode int, apply func() error) {
	s.changeMu.Lock()
	defer s.changeMu.Unlock()
	// A secret apply marks as set in the UI counts for this change's Saves
	// only, so a change that fails can't get it written later.
	defer s.loader.ClearFromUI()
	if err := s.loader.Ready(); err != nil {
		writeSaveError(w, err)
		return
	}
	base := s.runningConfig()
	cfg, err := s.applyChange(apply)
	if err != nil {
		s.revert(ctx, base) // apply may have changed some monitors before it failed
		writeApplyError(w, failCode, err)
		return
	}
	err = s.loader.Save(cfg)
	if errors.Is(err, config.ErrConflict) {
		log.Printf("change: the stored config changed; reloading and applying the change again")
		err = s.reloadConfig(ctx)
		var bad *config.BadStoredError
		reapply := true
		switch {
		case errors.Is(err, config.ErrStoredMissing):
			// Deleted: nothing was reloaded, so the running config still has
			// the change and cfg is current. Saving it creates the object.
			// base stays the pre-change config, so a failed save undoes it.
			reapply = false
			err = s.loader.Save(cfg)
		case errors.As(err, &bad):
			// Refusing every change until someone fixes the store by hand
			// would leave the UI stuck, so replace it with what runs here.
			// Nothing was applied, so the running config still has the
			// change and cfg is current: save it rather than apply again.
			log.Printf("config: the stored config can't be used (%v); replacing it with this node's config and the change", bad.Err)
			s.loader.UseVersion(bad.Version)
			reapply = false
			err = s.loader.Save(cfg)
		case err == nil:
			base = s.runningConfig()
		}
		if err == nil && reapply {
			if cfg, err = s.applyChange(apply); err != nil {
				s.revert(ctx, base)
				writeApplyError(w, failCode, err)
				return
			}
			err = s.loader.Save(cfg)
		}
	}
	if err != nil {
		log.Printf("saveConfig: %v", err)
		s.revert(ctx, base)
		writeSaveError(w, err)
		return
	}
	http.Error(w, http.StatusText(http.StatusOK), http.StatusOK)
}

// applyChange runs apply under s.mu and returns a copy of the resulting
// config to save.
func (s *Server) applyChange(apply func() error) (*config.Config, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := apply(); err != nil {
		return nil, err
	}
	if err := s.monitor.Save(s.config); err != nil {
		return nil, err
	}
	return s.config.Clone(), nil
}

// runningConfig returns a copy of the running config, monitors included.
func (s *Server) runningConfig() *config.Config {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.runningConfigLocked()
}

// runningConfigLocked is runningConfig for a caller that holds s.mu.
func (s *Server) runningConfigLocked() *config.Config {
	cfg := s.config.Clone()
	_ = s.monitor.Save(cfg) // never fails
	return cfg
}

// revert makes base the running config again after a change was not saved,
// so memory never holds a change the store does not have.
func (s *Server) revert(ctx context.Context, base *config.Config) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.replaceConfigLocked(ctx, base); err != nil {
		log.Printf("change: can't undo the unsaved change: %v", err)
	}
}

func writeApplyError(w http.ResponseWriter, failCode int, err error) {
	log.Printf("change: %v", err)
	var se statusError
	if errors.As(err, &se) {
		failCode = se.code
	}
	http.Error(w, err.Error(), failCode)
}

func writeSaveError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, config.ErrNotLoaded):
		http.Error(w, "the state store is unavailable; try again later", http.StatusServiceUnavailable)
	case errors.Is(err, config.ErrConflict):
		http.Error(w, "the config was changed by another lmon instance; reload and try again", http.StatusConflict)
	default:
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

// handleIntervalUpdate processes an HTTP request to update the monitoring interval configuration dynamically.
// Expects a JSON body with an "Interval" field (seconds).
// Route: POST /api/config/interval
func (s *Server) handleIntervalUpdate(ctx context.Context) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var cfg struct {
			Interval int
		}
		ok := s.unmarshallBody(w, r, &cfg)
		if !ok {
			return
		}
		s.change(ctx, w, http.StatusInternalServerError, func() error {
			s.monitor.SetPeriod(ctx, time.Duration(cfg.Interval)*time.Second, 0)
			return nil
		})
	}
}

// handleAddDiskMonitor processes a request to add a new disk monitor.
// Expects a JSON body describing the disk monitor to add.
// Route: POST /api/config/disk/{id}
func (s *Server) handleAddDiskMonitor(ctx context.Context) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		var cfg config.DiskConfig
		ok := s.unmarshallBody(w, r, &cfg)
		if !ok {
			return
		}

		s.change(ctx, w, http.StatusInternalServerError, func() error {
			d, err := s.mapper.NewDisk(ctx, id, cfg)
			if err != nil {
				return err
			}
			s.monitor.AddWithMaintenance(ctx, d, config.MaintenancePtr(cfg.Maintenance))
			return nil
		})
	}
}

// handleAddHealthCheck processes a request to add a new health check monitor.
// Expects a JSON body describing the health check to add.
// Route: POST /api/config/health/{id}
func (s *Server) handleAddHealthCheck(ctx context.Context) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		var cfg config.HealthcheckConfig
		ok := s.unmarshallBody(w, r, &cfg)
		if !ok {
			return
		}

		s.change(ctx, w, http.StatusInternalServerError, func() error {
			d, err := s.mapper.NewHealthcheck(ctx, id, cfg)
			if err != nil {
				return err
			}
			s.monitor.AddWithMaintenance(ctx, d, config.MaintenancePtr(cfg.Maintenance))
			return nil
		})
	}
}

// handleUpdateWebhook processes a request to update the webhook configuration.
// Expects a JSON body with the new webhook settings.
// Route: POST /api/config/webhook
func (s *Server) handleUpdateWebhook(ctx context.Context) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var cfg config.WebhookConfig
		ok := s.unmarshallBody(w, r, &cfg)
		if !ok {
			return
		}

		// The config page never shows the stored URL and posts an empty field
		// when only enabling or disabling. API clients may echo the redacted
		// value. Both mean "keep the stored URL".
		keepURL := cfg.URL == "" || cfg.URL == redactedValue
		s.change(ctx, w, http.StatusInternalServerError, func() error {
			if !keepURL && cfg.URL != s.config.Webhook.URL && os.Getenv("LMON_WEBHOOK_URL") != "" {
				// Save never writes an env-supplied URL, so the change would be lost on restart.
				return statusError{http.StatusConflict, "webhook URL is set by LMON_WEBHOOK_URL"}
			}
			wh := cfg
			if keepURL {
				// Read at apply time: after a reload the stored URL may be new.
				wh.URL = s.config.Webhook.URL
			} else {
				// Stored as set, even if it equals this node's local value or
				// the default URL. Every instance on the prefix then uses it.
				s.loader.SetFromUI("webhook.url", wh.URL)
			}
			s.config.Webhook = wh
			return nil
		})
	}

}

// handleDeleteMonitor processes a request to delete a monitor by type and ID.
// Route: DELETE /api/config/{type}/{id}
func (s *Server) handleDeleteMonitor(ctx context.Context) http.HandlerFunc {
	groups := map[string]string{
		"disk":       disk.Group,
		"health":     healthcheck.Group,
		"ping":       ping.Group,
		"docker":     docker.Group,
		"k8sevents":  k8sevents.Group,
		"k8snodes":   k8snodes.Group,
		"k8sservice": k8sservice.Group,
		"k8scnpg":    k8scnpg.Group,
	}
	return func(w http.ResponseWriter, r *http.Request) {
		group, ok := groups[r.PathValue("type")]
		if !ok {
			log.Printf("handleDeleteMonitor invalid type: %s", r.URL.String())
			http.Error(w, http.StatusText(http.StatusBadRequest), http.StatusBadRequest)
			return
		}
		// Only the name is needed; building a monitor could open a Docker client.
		name := monitorName(group, r.PathValue("id"))
		first := true
		s.change(ctx, w, http.StatusInternalServerError, func() error {
			wasFirst := first
			first = false
			m := s.monitor.Get(name)
			if m == nil {
				// On the retry after a reload, another instance may have deleted it already.
				if wasFirst {
					return statusError{http.StatusBadRequest, http.StatusText(http.StatusNotFound)}
				}
				return nil
			}
			s.closeMonitor(name)
			return s.monitor.Remove(m)
		})
	}
}

// handleAddPingMonitor processes a request to add a new ping monitor.
// Expects a JSON body describing the ping monitor to add.
// Route: POST /api/config/ping/{id}
func (s *Server) handleAddPingMonitor(ctx context.Context) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		var cfg config.PingConfig
		ok := s.unmarshallBody(w, r, &cfg)
		if !ok {
			return
		}

		s.change(ctx, w, http.StatusInternalServerError, func() error {
			p, err := s.mapper.NewPing(ctx, id, cfg)
			if err != nil {
				return err
			}
			s.monitor.AddWithMaintenance(ctx, p, config.MaintenancePtr(cfg.Maintenance))
			return nil
		})
	}
}

// handleAddDockerMonitor processes a request to add a new Docker monitor.
// Expects a JSON body describing the Docker monitor to add.
// Route: POST /api/config/docker/{id}
func (s *Server) handleAddDockerMonitor(ctx context.Context) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		var cfg config.DockerConfig
		ok := s.unmarshallBody(w, r, &cfg)
		if !ok {
			return
		}

		s.change(ctx, w, http.StatusInternalServerError, func() error {
			d, err := s.mapper.NewDocker(ctx, id, cfg)
			if err != nil {
				return err
			}
			s.monitor.AddWithMaintenance(ctx, d, config.MaintenancePtr(cfg.Maintenance))
			return nil
		})
	}
}

// handleAddK8sEventsMonitor processes a request to add a new K8s events monitor.
// Expects a JSON body describing the K8s events monitor to add.
// Route: POST /api/config/k8sevents/{id}
func (s *Server) handleAddK8sEventsMonitor(ctx context.Context) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		var cfg config.K8sEventsConfig
		ok := s.unmarshallBody(w, r, &cfg)
		if !ok {
			return
		}

		s.change(ctx, w, http.StatusInternalServerError, func() error {
			if !s.config.Kubernetes.Enabled {
				return statusError{http.StatusBadRequest, "Kubernetes monitoring is not enabled"}
			}
			m, err := s.mapper.NewK8sEvents(ctx, id, cfg)
			if err != nil {
				return err
			}
			s.monitor.Add(ctx, m)
			return nil
		})
	}
}

// handleAddK8sNodesMonitor processes a request to add a new K8s nodes monitor.
// Expects a JSON body describing the K8s nodes monitor to add.
// Route: POST /api/config/k8snodes/{id}
func (s *Server) handleAddK8sNodesMonitor(ctx context.Context) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		var cfg config.K8sNodesConfig
		ok := s.unmarshallBody(w, r, &cfg)
		if !ok {
			return
		}

		s.change(ctx, w, http.StatusInternalServerError, func() error {
			if !s.config.Kubernetes.Enabled {
				return statusError{http.StatusBadRequest, "Kubernetes monitoring is not enabled"}
			}
			m, err := s.mapper.NewK8sNodes(ctx, id, cfg)
			if err != nil {
				return err
			}
			s.monitor.Add(ctx, m)
			return nil
		})
	}
}

// handleAddK8sServiceMonitor processes a request to add a new K8s service monitor.
// Expects a JSON body describing the K8s service monitor to add.
// Route: POST /api/config/k8sservice/{id}
func (s *Server) handleAddK8sServiceMonitor(ctx context.Context) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		var cfg config.K8sServiceConfig
		ok := s.unmarshallBody(w, r, &cfg)
		if !ok {
			return
		}

		s.change(ctx, w, http.StatusInternalServerError, func() error {
			if !s.config.Kubernetes.Enabled {
				return statusError{http.StatusBadRequest, "Kubernetes monitoring is not enabled"}
			}
			m, err := s.mapper.NewK8sService(ctx, id, cfg)
			if err != nil {
				return err
			}
			s.monitor.Add(ctx, m)
			return nil
		})
	}
}

// handleAddK8sCNPGMonitor processes a request to add a new CNPG clusters monitor.
// Expects a JSON body describing the CNPG monitor to add.
// Route: POST /api/config/k8scnpg/{id}
func (s *Server) handleAddK8sCNPGMonitor(ctx context.Context) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		var cfg config.K8sCNPGConfig
		ok := s.unmarshallBody(w, r, &cfg)
		if !ok {
			return
		}

		s.change(ctx, w, http.StatusInternalServerError, func() error {
			if !s.config.Kubernetes.Enabled {
				return statusError{http.StatusBadRequest, "Kubernetes monitoring is not enabled"}
			}
			m, err := s.mapper.NewK8sCNPG(ctx, id, cfg)
			if err != nil {
				return err
			}
			s.monitor.Add(ctx, m)
			return nil
		})
	}
}

// handleRestartDockerContainers processes a request to restart containers in a Docker monitor.
// Route: POST /api/action/docker/{id}/restart
func (s *Server) handleRestartDockerContainers(ctx context.Context) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()

		id := r.PathValue("id")

		// Find the Docker monitor
		monitorName := fmt.Sprintf("docker_%s", id)
		m := s.monitor.Get(monitorName)
		if m == nil {
			log.Printf("handleRestartDockerContainers monitor not found: %s", monitorName)
			http.Error(w, "Monitor not found", http.StatusNotFound)
			return
		}

		// Type assert to Docker monitor to access Restart method
		dockerMonitor, ok := m.(interface{ Restart(context.Context) error })
		if !ok {
			log.Printf("handleRestartDockerContainers monitor is not a Docker monitor: %s", monitorName)
			http.Error(w, "Not a Docker monitor", http.StatusBadRequest)
			return
		}

		// Restart the containers
		if err := dockerMonitor.Restart(ctx); err != nil {
			log.Printf("handleRestartDockerContainers error restarting containers: %v", err)
			http.Error(w, fmt.Sprintf("Failed to restart containers: %v", err), http.StatusInternalServerError)
			return
		}

		log.Printf("Successfully restarted containers for monitor: %s", monitorName)
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{"status":"success"}`))
	}
}

// handleRestartHealthcheckContainers processes a request to restart containers configured for a healthcheck monitor.
// Route: POST /api/action/healthcheck/{id}/restart
func (s *Server) handleRestartHealthcheckContainers(ctx context.Context) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()

		id := r.PathValue("id")

		// Find the healthcheck monitor
		monitorName := fmt.Sprintf("health_%s", id)
		m := s.monitor.Get(monitorName)
		if m == nil {
			log.Printf("handleRestartHealthcheckContainers monitor not found: %s", monitorName)
			http.Error(w, "Monitor not found", http.StatusNotFound)
			return
		}

		// Type assert to healthcheck monitor to access RestartContainers method
		healthcheckMonitor, ok := m.(interface{ RestartContainers(context.Context) error })
		if !ok {
			log.Printf("handleRestartHealthcheckContainers monitor is not a healthcheck monitor: %s", monitorName)
			http.Error(w, "Not a healthcheck monitor", http.StatusBadRequest)
			return
		}

		// Restart the containers
		if err := healthcheckMonitor.RestartContainers(ctx); err != nil {
			log.Printf("handleRestartHealthcheckContainers error restarting containers: %v", err)
			http.Error(w, fmt.Sprintf("Failed to restart containers: %v", err), http.StatusInternalServerError)
			return
		}

		log.Printf("Successfully restarted containers for healthcheck monitor: %s", monitorName)
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{"status":"success"}`))
	}
}

// SetConfig applies the provided monitoring configuration to the server and monitoring service.
// This includes system, disk, and healthcheck monitors, as well as the monitoring interval.
// Returns an error if any monitor fails to initialize; then nothing is changed.
func (s *Server) SetConfig(ctx context.Context, cfg config.MonitoringConfig) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.setConfigLocked(ctx, cfg, nil)
	return err
}

// setConfigLocked builds the monitors in cfg first and adds them only if all
// of them could be built, so a config the mapper rejects changes nothing.
// With running (the config the current monitors save), a monitor whose
// config did not change is kept rather than rebuilt; without it every
// monitor is rebuilt. It returns the names of the monitors cfg has. The
// caller holds s.mu.
func (s *Server) setConfigLocked(ctx context.Context, cfg config.MonitoringConfig, running *config.MonitoringConfig) (map[string]bool, error) {
	prevAllowed := s.mapper.AllowedRestartContainers
	// Docker and healthcheck monitors read the allowed list when built.
	s.mapper.AllowedRestartContainers = cfg.AllowedRestartContainers
	built, names, err := s.buildMonitors(ctx, cfg, running)
	if err != nil {
		s.mapper.AllowedRestartContainers = prevAllowed
		for _, b := range built {
			if closer, ok := b.m.(io.Closer); ok {
				_ = closer.Close()
			}
		}
		return nil, err
	}

	for _, b := range built {
		s.monitor.AddWithMaintenance(ctx, b.m, b.mc)
		names[b.m.Name()] = true
		log.Printf("Added %s", b.m.Name())
	}

	// Setting the period restarts every check, so only do it when it changed.
	if running == nil || running.Interval != cfg.Interval {
		s.monitor.SetPeriod(ctx, time.Duration(cfg.Interval)*time.Second, 0)
	}

	log.Printf("Configuration applied")
	return names, nil
}

// builtMonitor is a monitor made from config but not yet in the service.
type builtMonitor struct {
	m  monitors.Monitor
	mc *config.MaintenanceConfig
}

// monitorName is the service name of the monitor that config key in group makes.
func monitorName(group, key string) string {
	name, _ := config.SanitiseName(key)
	return group + "_" + name
}

// buildChanged calls build for each entry of next whose config differs from
// running (or for all of them when force is set). Entries it skips keep
// their running monitor; their names go into keep.
//
// Viper lowercases map keys, so a monitor added in the UI as "Data" is
// stored as "data". Entries match running monitors ignoring case and keep
// the running name, which becomes lowercase at the next restart, as it does
// with a config file.
func buildChanged[T any](s *Server, group string, next, running map[string]T, force bool, keep map[string]bool, build func(key string, c T) error) error {
	byLower := make(map[string]string, len(running))
	for key := range running {
		byLower[strings.ToLower(key)] = key
	}
	for key, c := range next {
		sanitised, _ := config.SanitiseName(key)
		if _, exact := running[sanitised]; !exact {
			if runningKey, ok := byLower[strings.ToLower(sanitised)]; ok {
				key, sanitised = runningKey, runningKey
			}
		}
		name := monitorName(group, key)
		if old, ok := running[sanitised]; ok && !force && reflect.DeepEqual(old, c) && s.monitor.Get(name) != nil {
			keep[name] = true
			continue
		}
		if err := build(key, c); err != nil {
			return err
		}
	}
	return nil
}

// section returns a step that builds the changed monitors of one config
// section with build, adding them to built with their maintenance window.
func section[T any](s *Server, group string, next, running map[string]T, force bool, keep map[string]bool, built *[]builtMonitor,
	build func(key string, c T) (monitors.Monitor, error), maintenance func(T) *config.MaintenanceConfig) func() error {
	return func() error {
		return buildChanged(s, group, next, running, force, keep, func(key string, c T) error {
			m, err := build(key, c)
			if err != nil {
				return err
			}
			*built = append(*built, builtMonitor{m: m, mc: maintenance(c)})
			return nil
		})
	}
}

// adapt turns a mapper constructor into a section build function.
func adapt[T any, M monitors.Monitor](ctx context.Context, newMonitor func(context.Context, string, T) (M, error)) func(string, T) (monitors.Monitor, error) {
	return func(key string, c T) (monitors.Monitor, error) {
		m, err := newMonitor(ctx, key, c)
		return m, err
	}
}

// noMaintenance is the maintenance window of monitors that have none.
func noMaintenance[T any](T) *config.MaintenanceConfig { return nil }

// buildMonitors makes the monitors in cfg that differ from running without
// touching the service, and returns the names of the running monitors that
// can stay. On error it returns the monitors built so far, for the caller to
// close. The caller holds s.mu.
func (s *Server) buildMonitors(ctx context.Context, cfg config.MonitoringConfig, running *config.MonitoringConfig) ([]builtMonitor, map[string]bool, error) {
	if running == nil {
		running = &config.MonitoringConfig{}
	}
	keep := map[string]bool{}
	var built []builtMonitor
	// Docker and healthcheck monitors are built with the allowed list.
	allowedChanged := !slices.Equal(running.AllowedRestartContainers, cfg.AllowedRestartContainers)
	systemItems := map[string]config.SystemItem{"cpu": cfg.System.CPU, "mem": cfg.System.Memory}
	runningSystem := map[string]config.SystemItem{}
	if running.System != (config.SystemConfig{}) {
		runningSystem = map[string]config.SystemItem{"cpu": running.System.CPU, "mem": running.System.Memory}
	}

	steps := []func() error{
		section(s, system.Group, systemItems, runningSystem, false, keep, &built, s.buildSystem(ctx),
			func(c config.SystemItem) *config.MaintenanceConfig { return config.MaintenancePtr(c.Maintenance) }),
		section(s, disk.Group, cfg.Disk, running.Disk, false, keep, &built, adapt(ctx, s.mapper.NewDisk),
			func(c config.DiskConfig) *config.MaintenanceConfig { return config.MaintenancePtr(c.Maintenance) }),
		section(s, healthcheck.Group, cfg.Healthcheck, running.Healthcheck, allowedChanged, keep, &built, adapt(ctx, s.mapper.NewHealthcheck),
			func(c config.HealthcheckConfig) *config.MaintenanceConfig {
				return config.MaintenancePtr(c.Maintenance)
			}),
		section(s, ping.Group, cfg.Ping, running.Ping, false, keep, &built, s.buildPing(ctx),
			func(c config.PingConfig) *config.MaintenanceConfig { return config.MaintenancePtr(c.Maintenance) }),
		section(s, docker.Group, cfg.Docker, running.Docker, allowedChanged, keep, &built, adapt(ctx, s.mapper.NewDocker),
			func(c config.DockerConfig) *config.MaintenanceConfig { return config.MaintenancePtr(c.Maintenance) }),
	}
	if s.config.Kubernetes.Enabled {
		steps = append(steps,
			section(s, k8sevents.Group, cfg.K8sEvents, running.K8sEvents, false, keep, &built, adapt(ctx, s.mapper.NewK8sEvents), noMaintenance[config.K8sEventsConfig]),
			section(s, k8snodes.Group, cfg.K8sNodes, running.K8sNodes, false, keep, &built, adapt(ctx, s.mapper.NewK8sNodes), noMaintenance[config.K8sNodesConfig]),
			section(s, k8sservice.Group, cfg.K8sService, running.K8sService, false, keep, &built, adapt(ctx, s.mapper.NewK8sService), noMaintenance[config.K8sServiceConfig]),
			section(s, k8scnpg.Group, cfg.K8sCNPG, running.K8sCNPG, false, keep, &built, adapt(ctx, s.mapper.NewK8sCNPG), noMaintenance[config.K8sCNPGConfig]),
		)
	}
	for _, step := range steps {
		if err := step(); err != nil {
			return built, keep, err
		}
	}
	return built, keep, nil
}

// buildSystem builds the CPU ("cpu") or memory ("mem") monitor.
func (s *Server) buildSystem(ctx context.Context) func(string, config.SystemItem) (monitors.Monitor, error) {
	return func(key string, c config.SystemItem) (monitors.Monitor, error) {
		if key == "cpu" {
			return s.mapper.NewCpu(ctx, c)
		}
		return s.mapper.NewMem(ctx, c)
	}
}

// buildPing builds a ping monitor, which needs an amber threshold.
func (s *Server) buildPing(ctx context.Context) func(string, config.PingConfig) (monitors.Monitor, error) {
	return func(key string, c config.PingConfig) (monitors.Monitor, error) {
		if c.AmberThreshold <= 0 {
			return nil, fmt.Errorf("Ping monitor '%s' missing required amberThreshold", key)
		}
		return s.mapper.NewPing(ctx, key, c)
	}
}

// closeMonitor releases a monitor's resources, e.g. Docker client connections.
func (s *Server) closeMonitor(name string) {
	if m := s.monitor.Get(name); m != nil {
		if closer, ok := m.(io.Closer); ok {
			if err := closer.Close(); err != nil {
				log.Printf("Error closing monitor %s: %v", name, err)
			}
		}
	}
}

// replaceConfigLocked makes cfg the running config with the same code as
// SetConfig, and removes the monitors cfg no longer has. Web, Kubernetes,
// aggregator and database settings keep their startup values. The caller
// holds s.mu.
func (s *Server) replaceConfigLocked(ctx context.Context, cfg *config.Config) error {
	if changed := restartOnlyChanges(s.config, cfg); len(changed) > 0 {
		log.Printf("config: %s settings changed in the state store; restart lmon to use them", strings.Join(changed, ", "))
	}
	// These only take effect at startup, so keep the values this node runs on.
	cfg.Web, cfg.Kubernetes = s.config.Web, s.config.Kubernetes
	cfg.Aggregator, cfg.Database = s.config.Aggregator, s.config.Database
	running := s.runningConfigLocked()
	old := s.config
	s.config = cfg // k8s monitors are built when cfg enables them
	keep, err := s.setConfigLocked(ctx, cfg.Monitoring, &running.Monitoring)
	if err != nil {
		s.config = old
		return err
	}
	for _, name := range s.monitor.Names() {
		if keep[name] {
			continue
		}
		m := s.monitor.Get(name)
		if m == nil {
			continue
		}
		s.closeMonitor(name)
		if err := s.monitor.Remove(m); err == nil {
			log.Printf("Removed %s", name)
		}
	}
	return nil
}

// restartOnlyChanges names the sections that differ between old and next and
// only take effect at startup.
func restartOnlyChanges(old, next *config.Config) []string {
	var changed []string
	if old.Web != next.Web {
		changed = append(changed, "web")
	}
	if old.Kubernetes != next.Kubernetes {
		changed = append(changed, "kubernetes")
	}
	if old.Aggregator != next.Aggregator {
		changed = append(changed, "aggregator")
	}
	if old.Database != next.Database {
		changed = append(changed, "database")
	}
	return changed
}

// reloadConfig reads the stored config without holding s.mu, then makes it
// the running one under s.mu. It returns nil only if it applied it. If the
// config can't be applied, the loader is put back, so the next refresh
// tries again. It never writes a seed. The caller holds s.changeMu.
func (s *Server) reloadConfig(ctx context.Context) error {
	snap := s.loader.Snapshot()
	cfg, err := s.loader.Reload(ctx)
	if err != nil {
		return err
	}
	s.mu.Lock()
	err = s.replaceConfigLocked(ctx, cfg)
	s.mu.Unlock()
	if err != nil {
		version := s.loader.Version()
		s.loader.Restore(snap)
		return &config.BadStoredError{Version: version, Err: fmt.Errorf("can't apply the stored config: %w", err)}
	}
	return nil
}

// seed writes the loader's pending seed, now that this node runs on it, so
// a local config this node can't run never reaches the store. If another
// instance seeded first, its config is applied instead; if that can't be
// applied, this node stays on the local file and treats it as unusable.
// The caller does not hold s.mu.
func (s *Server) seed(ctx context.Context) {
	theirs, err := s.loader.Seed(ctx)
	var bad *config.BadStoredError
	if errors.As(err, &bad) {
		// Another instance seeded something this node can't read: stay on
		// the local file, at that object's version, as when it can't apply it.
		s.loader.UseVersion(bad.Version)
		if _, err := s.loader.UseLocalFile(bad); err != nil {
			log.Printf("config: %v", err)
		}
		return
	}
	if err != nil {
		// Still pending; the next refresh tries again.
		log.Printf("config: %v", err)
		return
	}
	if theirs == nil {
		return
	}
	s.mu.Lock()
	err = s.replaceConfigLocked(ctx, theirs)
	s.mu.Unlock()
	if err != nil {
		if _, err := s.loader.UseLocalFile(err); err != nil {
			log.Printf("config: %v", err)
		}
	}
}

// StartStateRefresh checks the state store every interval for changes by
// other lmon instances: it reloads the users and applies a changed config.
func (s *Server) StartStateRefresh(ctx context.Context, every time.Duration) {
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		ticker := time.NewTicker(every)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				s.refreshState(ctx)
			}
		}
	}()
}

func (s *Server) refreshState(ctx context.Context) {
	if store := s.authStore(); store != nil {
		if err := store.Refresh(ctx); err != nil {
			log.Printf("refresh users: %v", err)
		}
	}
	s.changeMu.Lock()
	defer s.changeMu.Unlock()
	// A seed whose write failed stays pending; keep trying until it is
	// written or another instance's object appears.
	s.seed(ctx)
	changed, err := s.loader.Changed(ctx)
	if err != nil {
		log.Printf("refresh config: %v", err)
		return
	}
	if !changed {
		return
	}
	if err := s.reloadConfig(ctx); err != nil {
		if errors.Is(err, config.ErrStoredMissing) {
			return // the running config stays; the loader logged it
		}
		log.Printf("refresh config: %v", err)
		var bad *config.BadStoredError
		if errors.As(err, &bad) {
			// Try the store again when it changes, not on every tick. The
			// next change made here replaces the unusable stored config.
			log.Printf("config: keeping the running config until the stored config changes or a change made here replaces it")
			s.loader.UseVersion(bad.Version)
		}
		return
	}
	log.Printf("config: applied a change from the state store")
	// Recovering from an unreachable start, the reload may have found no
	// object and run on the local file: seed it now that it is applied.
	s.seed(ctx)
}
