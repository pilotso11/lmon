package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"os/signal"
	"syscall"
	"time"

	"lmon/aggregator"
	"lmon/auth"
	"lmon/common"
	"lmon/config"
	"lmon/db"
	"lmon/k8s"
	"lmon/monitors"
	"lmon/monitors/k8scnpg"
	"lmon/monitors/k8sevents"
	"lmon/monitors/k8snodes"
	"lmon/monitors/k8sservice"
	"lmon/monitors/mapper"
	"lmon/objstore"
	"lmon/web"
)

var logWriter *common.AtomicWriter

func main() {
	// subscribe to interrupts
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, os.Interrupt, syscall.SIGTERM)
	defer cancel()

	// Initialize logger
	if logWriter != nil {
		// for testing, redirect stdout to buffer
		log.SetOutput(logWriter)
	} else {
		log.SetOutput(os.Stdout)
	}
	log.Println("Starting lmon - Lightweight Monitoring Service")

	st, err := stateFromEnv()
	if err != nil {
		log.Fatalf("State store: %v", err)
	}

	// load config
	l := config.NewLoader("", nil)
	if st != nil {
		l.SetStore(st.client.Object("config.yaml"))
		log.Printf("State store: %s (refresh every %s)", st.client, st.refresh)
	}
	cfg, err := l.Load()
	if err != nil {
		log.Fatalf("Failed to load configuration: %v", err)
	}

	// Resolve operating mode
	mode := config.ResolveMode()
	log.Printf("Operating mode: %s", mode)

	switch mode {
	case config.ModeAggregator:
		startAggregator(ctx, cfg, l, st)
	default:
		startNode(ctx, cfg, l, st)
	}
}

// createK8sClients creates Kubernetes clients if kubernetes is enabled.
// Returns nil if kubernetes is not enabled or if creation fails (non-fatal).
func createK8sClients(cfg *config.Config) *k8s.Clients {
	if !cfg.Kubernetes.Enabled {
		return nil
	}
	c, err := k8s.NewClients(cfg.Kubernetes.InCluster, cfg.Kubernetes.Kubeconfig)
	if err != nil {
		log.Printf("WARNING: Failed to create Kubernetes clients: %v", err)
		return nil
	}
	log.Printf("Kubernetes clients created successfully")
	return c
}

// k8sMapperImpls returns mapper Implementations with real K8s providers if clients are available.
func k8sMapperImpls(c *k8s.Clients) *mapper.Implementations {
	if c == nil {
		return nil
	}
	return &mapper.Implementations{
		K8sEvents:  k8sevents.NewK8sProvider(c.Clientset),
		K8sNodes:   k8snodes.NewK8sProvider(c.Clientset),
		K8sService: k8sservice.NewK8sProvider(c.Clientset),
		K8sCNPG:    k8scnpg.NewK8sProvider(c.Clientset, c.Dynamic),
	}
}

func startNode(ctx context.Context, cfg *config.Config, l *config.Loader, st *stateStore) {
	// startup monitoring
	mon := monitors.NewService(ctx, time.Duration(cfg.Monitoring.Interval)*time.Second, 10*time.Second, nil)

	// Create K8s clients and mapper with allowed restart containers
	m := mapper.NewMapper(k8sMapperImpls(createK8sClients(cfg)))
	m.AllowedRestartContainers = cfg.Monitoring.AllowedRestartContainers

	// start server
	server, err := web.NewServerWithContext(ctx, cfg, l, mon, m)
	if err != nil {
		log.Fatalf("Failed to create server: %v", err)
	}
	if err := setupAuthState(ctx, server, st); err != nil {
		log.Fatalf("Failed to set up logins: %v", err)
	}

	// Wire up database if configured
	store, writer, retention := setupDatabase(ctx, cfg)
	if store != nil {
		server.SetStore(store)
	}
	if writer != nil {
		server.SetWriter(writer)
	}

	server.Start(ctx)
	if st != nil {
		server.StartStateRefresh(ctx, st.refresh)
	}

	// wait for interrupt
	<-ctx.Done()

	_ = server.Stop()
	if retention != nil {
		retention.Stop()
	}
	if writer != nil {
		writer.Close()
	}
	if store != nil {
		_ = store.Close()
	}

	log.Println("Shutdown complete")
}

// setupDatabase creates the database store, buffered writer, and retention manager
// if a database URL is configured. Returns nil values if no database is configured.
func setupDatabase(ctx context.Context, cfg *config.Config) (db.Store, *db.BufferedWriter, *db.RetentionManager) {
	if cfg.Database.URL == "" {
		return nil, nil, nil
	}

	// NewPostgresStore handles connection failure gracefully (non-fatal, store.IsAvailable() == false).
	store, _ := db.NewPostgresStore(ctx, cfg.Database.URL)

	writeInterval := time.Duration(cfg.Database.WriteInterval) * time.Second
	writer := db.NewBufferedWriter(store, cfg.Database.BatchSize, writeInterval)

	retention := db.NewRetentionManager(
		store,
		cfg.Database.RetentionDays,
		cfg.Database.BatchSize,
		cfg.Database.PruneInterval,
		cfg.Database.CompactAfter,
		cfg.Database.CompactInterval,
	)
	retention.Start(ctx)

	log.Printf("Database persistence enabled (retention=%dd, compact_after=%dm, compact_interval=%dm)",
		cfg.Database.RetentionDays, cfg.Database.CompactAfter, cfg.Database.CompactInterval)

	return store, writer, retention
}

// newAggregator creates an aggregator whose node availability and node metric
// status changes are sent to the server's webhook.
func newAggregator(cfg *config.Config, provider aggregator.Provider, server *web.Server) *aggregator.Aggregator {
	agg := aggregator.NewAggregator(
		provider,
		cfg.Aggregator.NodeLabel,
		cfg.Aggregator.NodePort,
		cfg.Aggregator.NodeMetricsPath,
		time.Duration(cfg.Aggregator.ScrapeInterval)*time.Second,
		server.PushNodeAvailability,
	)
	agg.SetMetricPush(server.PushNodeMetric)
	return agg
}

func startAggregator(ctx context.Context, cfg *config.Config, l *config.Loader, st *stateStore) {
	log.Printf("Starting aggregator mode")

	// startup monitoring service for local monitors (k8s events, nodes, etc.)
	mon := monitors.NewService(ctx, time.Duration(cfg.Monitoring.Interval)*time.Second, 10*time.Second, nil)

	// Create K8s clients and mapper
	clients := createK8sClients(cfg)
	m := mapper.NewMapper(k8sMapperImpls(clients))

	// start server
	server, err := web.NewServerWithContext(ctx, cfg, l, mon, m)
	if err != nil {
		log.Fatalf("Failed to create server: %v", err)
	}
	if err := setupAuthState(ctx, server, st); err != nil {
		log.Fatalf("Failed to set up logins: %v", err)
	}

	// Wire up database if configured
	store, writer, retention := setupDatabase(ctx, cfg)
	if store != nil {
		server.SetStore(store)
	}
	if writer != nil {
		server.SetWriter(writer)
	}

	// Create aggregator provider.
	var provider aggregator.Provider
	if clients != nil {
		lister := aggregator.NewK8sPodLister(clients.Clientset, cfg.Kubernetes.Namespace)
		provider = aggregator.NewK8sProvider(lister)
		log.Printf("Aggregator using Kubernetes provider (namespace=%q, label=%s)",
			cfg.Kubernetes.Namespace, cfg.Aggregator.NodeLabel)
	} else {
		log.Printf("Aggregator: no Kubernetes clientset; using mock provider (no node discovery)")
		provider = aggregator.NewMockProvider(nil, nil)
	}

	agg := newAggregator(cfg, provider, server)

	// Setup aggregator routes (overrides default dashboard with aggregator view)
	server.SetupAggregatorRoutes(agg)

	agg.Start(ctx)
	server.Start(ctx)
	if st != nil {
		server.StartStateRefresh(ctx, st.refresh)
	}

	// wait for interrupt
	<-ctx.Done()

	agg.Stop()
	_ = server.Stop()
	if retention != nil {
		retention.Stop()
	}
	if writer != nil {
		writer.Close()
	}
	if store != nil {
		_ = store.Close()
	}

	log.Println("Aggregator shutdown complete")
}

// defaultUsersFile is where the users file lives unless LMON_USERS_FILE says otherwise.
const defaultUsersFile = "/var/lib/lmon/users.json"

// setupAuth turns on logins when LMON_ADMIN_EMAIL is set, with users in a
// local file.
func setupAuth(server *web.Server) error {
	return setupAuthState(context.Background(), server, nil)
}

// setupAuthState turns on logins when LMON_ADMIN_EMAIL is set. Users live in
// the state store when there is one, else in LMON_USERS_FILE. A users file
// that can't be read is an error, so lmon doesn't start with nobody allowed
// in; a store that can't be read leaves only the env admin until it loads.
func setupAuthState(ctx context.Context, server *web.Server, st *stateStore) error {
	admin := os.Getenv("LMON_ADMIN_EMAIL")
	if admin == "" {
		return nil
	}
	if st != nil {
		obj := st.client.Object("users.json")
		store, err := auth.NewObjectStore(ctx, obj, obj.String(), admin)
		if err != nil {
			return err
		}
		server.SetAuth(store)
		log.Printf("Logins enforced: admin %s, users in %s", store.AdminEmail(), obj)
		return nil
	}
	path := os.Getenv("LMON_USERS_FILE")
	if path == "" {
		path = defaultUsersFile
	}
	store, err := auth.NewStore(path, admin)
	if err != nil {
		return err
	}
	server.SetAuth(store)
	log.Printf("Logins enforced: admin %s, users file %s", store.AdminEmail(), path)
	return nil
}

// stateStore is the optional object store for config and users.
type stateStore struct {
	client  *objstore.Client
	refresh time.Duration
}

const defaultStateRefresh = 30 * time.Second

// stateFromEnv returns nil when LMON_STATE_S3_URL is unset.
func stateFromEnv() (*stateStore, error) {
	client, ok, err := objstore.FromEnv()
	if err != nil || !ok {
		return nil, err
	}
	st := &stateStore{client: client, refresh: defaultStateRefresh}
	if raw := os.Getenv("LMON_STATE_REFRESH"); raw != "" {
		d, err := time.ParseDuration(raw)
		if err != nil || d <= 0 {
			return nil, fmt.Errorf("LMON_STATE_REFRESH %q: want a positive Go duration such as 30s", raw)
		}
		st.refresh = d
	}
	return st, nil
}
