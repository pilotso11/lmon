// Package k8scnpg provides a CloudNativePG cluster monitor implementation.
// It checks every CNPG Cluster in the configured namespaces and reports Red
// when any cluster is unhealthy, is failing to archive WAL, has a stale or
// failed backup, or has instance pods that are restarting.
//
// # K8s CNPG Monitor
//
// ## How it works:
//   - Uses a Provider interface to abstract Kubernetes API calls.
//   - Configured with:
//   - name: Logical name for the monitor.
//   - namespaces: Comma-separated namespaces to watch (empty for all).
//   - maxBackupAge: Maximum age in hours of the newest completed backup
//     (default 36, negative disables the check).
//   - icon: UI icon (optional, defaults to "database").
//   - On each check, for each cluster:
//   - Phase must be healthy and all instances ready.
//   - The ContinuousArchiving and LastBackupSucceeded conditions must not be False.
//   - The newest completed Backup must be younger than maxBackupAge.
//   - No instance pod may be in CrashLoopBackOff or have restarted since the
//     previous check. The first check only records restart counts.
//   - Status is:
//   - Green: No problems.
//   - Red: Any problem, listed in the value.
//   - Error: Provider returned an error.
package k8scnpg

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"lmon/config"
	"lmon/monitors"
)

// Default values
const Icon = "database"        // Default icon for CNPG monitors
const Group = "k8scnpg"        // Group name for CNPG monitors
const DefaultMaxBackupAge = 36 // Default maximum backup age in hours
const HealthyPhase = "Cluster in healthy state"

// ClusterStatus is the subset of a CNPG Cluster and its pods and backups that the monitor checks.
type ClusterStatus struct {
	Namespace         string
	Name              string
	Phase             string
	Instances         int
	ReadyInstances    int
	ArchivingFailed   bool
	ArchivingMessage  string
	LastBackupFailed  bool
	LastBackupMessage string
	CreatedAt         time.Time
	LastBackupAt      time.Time // stoppedAt of the newest completed Backup; zero if none
	Pods              []PodStatus
}

// PodStatus describes one instance pod of a cluster.
type PodStatus struct {
	Name         string
	Restarts     int // sum of container restart counts
	CrashLooping bool
}

// Provider is an interface for fetching CNPG cluster statuses.
type Provider interface {
	// GetClusters returns clusters in the given namespaces, or in all namespaces if none are given.
	GetClusters(ctx context.Context, namespaces []string) ([]ClusterStatus, error)
}

// NoopProvider is a no-op provider when no real k8s client is available.
type NoopProvider struct{}

// GetClusters returns no clusters and no error.
func (n *NoopProvider) GetClusters(_ context.Context, _ []string) ([]ClusterStatus, error) {
	return nil, nil
}

// restartCounts holds pod restart counts from the previous check. Monitor is
// passed by value, so it shares this through a pointer.
type restartCounts struct {
	mu     sync.Mutex
	counts map[string]int
}

// Monitor represents a CloudNativePG clusters monitor.
type Monitor struct {
	name           string
	namespaces     string
	maxBackupAge   int
	icon           string
	alertThreshold int
	impl           Provider
	restarts       *restartCounts
}

// NewMonitor constructs a new CNPG Monitor.
func NewMonitor(name, namespaces string, maxBackupAge int, icon string, alertThreshold int, impl Provider) Monitor {
	if icon == "" {
		icon = Icon
	}
	if maxBackupAge == 0 {
		maxBackupAge = DefaultMaxBackupAge
	}
	if alertThreshold <= 0 {
		alertThreshold = 1
	}
	if impl == nil {
		impl = &NoopProvider{}
	}
	return Monitor{
		name:           name,
		namespaces:     namespaces,
		maxBackupAge:   maxBackupAge,
		icon:           icon,
		alertThreshold: alertThreshold,
		impl:           impl,
		restarts:       &restartCounts{},
	}
}

func splitNamespaces(namespaces string) []string {
	var result []string
	for _, ns := range strings.Split(namespaces, ",") {
		if ns = strings.TrimSpace(ns); ns != "" {
			result = append(result, ns)
		}
	}
	return result
}

// Check checks all matching clusters and returns the monitor result.
func (m Monitor) Check(ctx context.Context) monitors.Result {
	clusters, err := m.impl.GetClusters(ctx, splitNamespaces(m.namespaces))
	if err != nil {
		return monitors.Result{
			Status:      monitors.RAGError,
			Value:       fmt.Sprintf("error: %v", err),
			Group:       Group,
			DisplayName: m.DisplayName(),
		}
	}

	m.restarts.mu.Lock()
	prevRestarts := m.restarts.counts
	restarts := make(map[string]int)
	var issues []string
	for _, c := range clusters {
		problems := m.clusterProblems(c, prevRestarts, restarts)
		if len(problems) > 0 {
			issues = append(issues, fmt.Sprintf("%s/%s: %s", c.Namespace, c.Name, strings.Join(problems, ", ")))
		}
	}
	m.restarts.counts = restarts
	m.restarts.mu.Unlock()

	if len(issues) > 0 {
		return monitors.Result{
			Status:      monitors.RAGRed,
			Value:       strings.Join(issues, "; "),
			Group:       Group,
			DisplayName: m.DisplayName(),
		}
	}
	return monitors.Result{
		Status:      monitors.RAGGreen,
		Value:       fmt.Sprintf("%d clusters healthy", len(clusters)),
		Group:       Group,
		DisplayName: m.DisplayName(),
	}
}

// clusterProblems returns the problems for one cluster and records its pod
// restart counts in restarts. prevRestarts is nil on the first check.
func (m Monitor) clusterProblems(c ClusterStatus, prevRestarts, restarts map[string]int) []string {
	var problems []string
	if c.Phase != HealthyPhase {
		phase := c.Phase
		if phase == "" {
			phase = "unknown"
		}
		problems = append(problems, "phase: "+phase)
	}
	if c.ReadyInstances < c.Instances {
		problems = append(problems, fmt.Sprintf("%d/%d ready", c.ReadyInstances, c.Instances))
	}
	if c.ArchivingFailed {
		problems = append(problems, "archiving failing: "+c.ArchivingMessage)
	}
	if c.LastBackupFailed {
		problems = append(problems, "last backup failed: "+c.LastBackupMessage)
	}
	if m.maxBackupAge > 0 {
		maxAge := time.Duration(m.maxBackupAge) * time.Hour
		if !c.LastBackupAt.IsZero() {
			if age := time.Since(c.LastBackupAt); age > maxAge {
				problems = append(problems, fmt.Sprintf("last backup %dh ago (max %dh)", int(age.Hours()), m.maxBackupAge))
			}
		} else if time.Since(c.CreatedAt) > maxAge {
			problems = append(problems, fmt.Sprintf("no completed backup (max %dh)", m.maxBackupAge))
		}
	}
	for _, p := range c.Pods {
		key := c.Namespace + "/" + p.Name
		restarts[key] = p.Restarts
		if p.CrashLooping {
			problems = append(problems, fmt.Sprintf("pod %s CrashLoopBackOff", p.Name))
		} else if prev, ok := prevRestarts[key]; ok && p.Restarts > prev {
			problems = append(problems, fmt.Sprintf("pod %s restarted (%d -> %d)", p.Name, prev, p.Restarts))
		}
	}
	return problems
}

// Name returns the unique name/ID of the monitor.
func (m Monitor) Name() string {
	return fmt.Sprintf("%s_%s", Group, m.name)
}

// DisplayName returns the human-readable name for display.
func (m Monitor) DisplayName() string {
	return fmt.Sprintf("K8s CNPG: %s", m.name)
}

// Group returns the group/category of the monitor.
func (m Monitor) Group() string {
	return Group
}

// AlertThreshold returns the number of consecutive failures before triggering an alert.
func (m Monitor) AlertThreshold() int {
	return m.alertThreshold
}

// Save persists the CNPG monitor configuration to the provided config struct.
func (m Monitor) Save(cfg *config.Config) {
	if cfg.Monitoring.K8sCNPG == nil {
		cfg.Monitoring.K8sCNPG = make(map[string]config.K8sCNPGConfig)
	}
	cfg.Monitoring.K8sCNPG[m.name] = config.K8sCNPGConfig{
		Namespaces:     m.namespaces,
		MaxBackupAge:   m.maxBackupAge,
		Icon:           m.icon,
		AlertThreshold: m.alertThreshold,
	}
}
