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
//   - If the cluster has a ScheduledBackup or any Backup, the newest completed
//     Backup must be younger than maxBackupAge.
//   - No instance pod may be in CrashLoopBackOff or have restarted in the
//     last 15 minutes. The first check only records restart counts.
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
	BackupsConfigured bool      // a ScheduledBackup or any Backup exists for the cluster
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

// restartWindow is how long a restart stays reported. A window, rather than
// one check, lets alertthreshold > 1 still fire for a single restart.
const restartWindow = 15 * time.Minute

// restartIncrease records n restarts first seen at a check.
type restartIncrease struct {
	at time.Time
	n  int
}

// podRestarts is the restart history of one pod.
type podRestarts struct {
	count     int
	increases []restartIncrease // only those inside restartWindow
}

// restartTracker holds pod restart history between checks. Monitor is passed
// by value, so it shares this through a pointer.
type restartTracker struct {
	mu   sync.Mutex
	pods map[string]podRestarts
}

// Monitor represents a CloudNativePG clusters monitor.
type Monitor struct {
	name           string
	namespaces     string
	maxBackupAge   int
	icon           string
	alertThreshold int
	impl           Provider
	restarts       *restartTracker
	now            func() time.Time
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
		restarts:       &restartTracker{},
		now:            time.Now,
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

	now := m.now()
	m.restarts.mu.Lock()
	prevRestarts := m.restarts.pods
	restarts := make(map[string]podRestarts)
	var issues []string
	for _, c := range clusters {
		problems := m.clusterProblems(c, now, prevRestarts, restarts)
		if len(problems) > 0 {
			issues = append(issues, fmt.Sprintf("%s/%s: %s", c.Namespace, c.Name, strings.Join(problems, ", ")))
		}
	}
	m.restarts.pods = restarts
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
// restart history in restarts. prevRestarts is nil on the first check.
func (m Monitor) clusterProblems(c ClusterStatus, now time.Time, prevRestarts, restarts map[string]podRestarts) []string {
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
	// Clusters without any backups set up are not expected to have one.
	if m.maxBackupAge > 0 && c.BackupsConfigured {
		maxAge := time.Duration(m.maxBackupAge) * time.Hour
		if !c.LastBackupAt.IsZero() {
			if age := now.Sub(c.LastBackupAt); age > maxAge {
				problems = append(problems, fmt.Sprintf("last backup %dh ago (max %dh)", int(age.Hours()), m.maxBackupAge))
			}
		} else if now.Sub(c.CreatedAt) > maxAge {
			problems = append(problems, fmt.Sprintf("no completed backup (max %dh)", m.maxBackupAge))
		}
	}
	for _, p := range c.Pods {
		key := c.Namespace + "/" + p.Name
		prev, known := prevRestarts[key]
		history := trackRestarts(prev, known, p.Restarts, now)
		restarts[key] = history
		if p.CrashLooping {
			problems = append(problems, fmt.Sprintf("pod %s CrashLoopBackOff", p.Name))
		} else if n := history.recent(); n > 0 {
			problems = append(problems, fmt.Sprintf("pod %s restarted %d times in last %s", p.Name, n, formatWindow(restartWindow)))
		}
	}
	return problems
}

// trackRestarts returns the pod's history updated with its current restart
// count. A pod seen for the first time, including every pod on the first
// check, only has its count recorded.
func trackRestarts(prev podRestarts, known bool, count int, now time.Time) podRestarts {
	history := podRestarts{count: count}
	if !known {
		return history
	}
	for _, inc := range prev.increases {
		if now.Sub(inc.at) < restartWindow {
			history.increases = append(history.increases, inc)
		}
	}
	if count > prev.count {
		history.increases = append(history.increases, restartIncrease{at: now, n: count - prev.count})
	}
	return history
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

func (p podRestarts) recent() int {
	n := 0
	for _, inc := range p.increases {
		n += inc.n
	}
	return n
}

func formatWindow(d time.Duration) string {
	return fmt.Sprintf("%dm", int(d.Minutes()))
}
