package k8scnpg

import (
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"lmon/config"
	"lmon/monitors"
)

func healthyCluster(namespace, name string) ClusterStatus {
	return ClusterStatus{
		Namespace:         namespace,
		Name:              name,
		Phase:             HealthyPhase,
		Instances:         2,
		ReadyInstances:    2,
		CreatedAt:         time.Now().Add(-100 * time.Hour),
		BackupsConfigured: true,
		LastBackupAt:      time.Now().Add(-time.Hour),
		Pods: []PodStatus{
			{Name: name + "-1", Restarts: 0},
			{Name: name + "-2", Restarts: 3},
		},
	}
}

func modified(c ClusterStatus, f func(c *ClusterStatus)) ClusterStatus {
	f(&c)
	return c
}

func TestCheck(t *testing.T) {
	tests := []struct {
		name         string
		clusters     []ClusterStatus
		maxBackupAge int
		wantStatus   monitors.RAG
		wantValue    string // exact match when set
		wantContains []string
	}{
		{
			name:       "all healthy",
			clusters:   []ClusterStatus{healthyCluster("backstage", "backstage-db"), healthyCluster("mailbot", "mailbot-db")},
			wantStatus: monitors.RAGGreen,
			wantValue:  "2 clusters healthy",
		},
		{
			name:       "no clusters",
			wantStatus: monitors.RAGGreen,
			wantValue:  "0 clusters healthy",
		},
		{
			name: "unhealthy phase",
			clusters: []ClusterStatus{modified(healthyCluster("backstage", "backstage-db"), func(c *ClusterStatus) {
				c.Phase = "Failing over"
			})},
			wantStatus: monitors.RAGRed,
			wantValue:  "backstage/backstage-db: phase: Failing over",
		},
		{
			name: "missing phase",
			clusters: []ClusterStatus{modified(healthyCluster("backstage", "backstage-db"), func(c *ClusterStatus) {
				c.Phase = ""
			})},
			wantStatus: monitors.RAGRed,
			wantValue:  "backstage/backstage-db: phase: unknown",
		},
		{
			name: "not all instances ready",
			clusters: []ClusterStatus{modified(healthyCluster("backstage", "backstage-db"), func(c *ClusterStatus) {
				c.ReadyInstances = 1
			})},
			wantStatus: monitors.RAGRed,
			wantValue:  "backstage/backstage-db: 1/2 ready",
		},
		{
			name: "archiving failing",
			clusters: []ClusterStatus{modified(healthyCluster("mailbot", "mailbot-db"), func(c *ClusterStatus) {
				c.ArchivingFailed = true
				c.ArchivingMessage = "unexpected failure invoking barman-cloud-wal-archive"
			})},
			wantStatus: monitors.RAGRed,
			wantValue:  "mailbot/mailbot-db: archiving failing: unexpected failure invoking barman-cloud-wal-archive",
		},
		{
			name: "last backup failed",
			clusters: []ClusterStatus{modified(healthyCluster("mailbot", "mailbot-db"), func(c *ClusterStatus) {
				c.LastBackupFailed = true
				c.LastBackupMessage = "bucket not found"
			})},
			wantStatus: monitors.RAGRed,
			wantValue:  "mailbot/mailbot-db: last backup failed: bucket not found",
		},
		{
			name: "backup too old",
			clusters: []ClusterStatus{modified(healthyCluster("mailbot", "mailbot-db"), func(c *ClusterStatus) {
				c.LastBackupAt = time.Now().Add(-50*time.Hour - time.Minute)
			})},
			wantStatus: monitors.RAGRed,
			wantValue:  "mailbot/mailbot-db: last backup 50h ago (max 36h)",
		},
		{
			name: "backup age respects configured max",
			clusters: []ClusterStatus{modified(healthyCluster("mailbot", "mailbot-db"), func(c *ClusterStatus) {
				c.LastBackupAt = time.Now().Add(-50 * time.Hour)
			})},
			maxBackupAge: 72,
			wantStatus:   monitors.RAGGreen,
		},
		{
			name: "no backup on an old cluster",
			clusters: []ClusterStatus{modified(healthyCluster("mailbot", "mailbot-db"), func(c *ClusterStatus) {
				c.LastBackupAt = time.Time{}
			})},
			wantStatus: monitors.RAGRed,
			wantValue:  "mailbot/mailbot-db: no completed backup (max 36h)",
		},
		{
			name: "no backups configured",
			clusters: []ClusterStatus{modified(healthyCluster("mailbot", "mailbot-db"), func(c *ClusterStatus) {
				c.BackupsConfigured = false
				c.LastBackupAt = time.Time{}
			})},
			wantStatus: monitors.RAGGreen,
		},
		{
			name: "no backup on a new cluster",
			clusters: []ClusterStatus{modified(healthyCluster("mailbot", "mailbot-db"), func(c *ClusterStatus) {
				c.LastBackupAt = time.Time{}
				c.CreatedAt = time.Now().Add(-time.Hour)
			})},
			wantStatus: monitors.RAGGreen,
		},
		{
			name: "backup age check disabled",
			clusters: []ClusterStatus{modified(healthyCluster("mailbot", "mailbot-db"), func(c *ClusterStatus) {
				c.LastBackupAt = time.Time{}
			})},
			maxBackupAge: -1,
			wantStatus:   monitors.RAGGreen,
		},
		{
			name: "crash looping pod",
			clusters: []ClusterStatus{modified(healthyCluster("backstage", "backstage-db"), func(c *ClusterStatus) {
				c.Pods = []PodStatus{{Name: "backstage-db-1"}, {Name: "backstage-db-2", CrashLooping: true}}
			})},
			wantStatus: monitors.RAGRed,
			wantValue:  "backstage/backstage-db: pod backstage-db-2 CrashLoopBackOff",
		},
		{
			name: "several problems across clusters",
			clusters: []ClusterStatus{
				modified(healthyCluster("backstage", "backstage-db"), func(c *ClusterStatus) {
					c.ReadyInstances = 1
					c.Pods = []PodStatus{{Name: "backstage-db-1"}, {Name: "backstage-db-2", CrashLooping: true}}
				}),
				healthyCluster("ok", "ok-db"),
				modified(healthyCluster("mailbot", "mailbot-db"), func(c *ClusterStatus) {
					c.ArchivingFailed = true
					c.ArchivingMessage = "wal archive failed"
				}),
			},
			wantStatus: monitors.RAGRed,
			wantValue:  "backstage/backstage-db: 1/2 ready, pod backstage-db-2 CrashLoopBackOff; mailbot/mailbot-db: archiving failing: wal archive failed",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := NewMonitor("cnpg", "", tt.maxBackupAge, "", 0, NewMockProvider(tt.clusters, nil))
			result := m.Check(t.Context())
			assert.Equal(t, tt.wantStatus, result.Status, result.Value)
			if tt.wantValue != "" {
				assert.Equal(t, tt.wantValue, result.Value)
			}
			assert.Equal(t, Group, result.Group)
			assert.Equal(t, "K8s CNPG: cnpg", result.DisplayName)
		})
	}
}

func TestCheckProviderError(t *testing.T) {
	m := NewMonitor("cnpg", "", 0, "", 0, NewMockProvider(nil, errors.New("clusters.postgresql.cnpg.io is forbidden")))
	result := m.Check(t.Context())
	assert.Equal(t, monitors.RAGError, result.Status)
	assert.Contains(t, result.Value, "forbidden")
}

// fakeClock lets restart-window tests move time forward.
type fakeClock struct{ t time.Time }

func (c *fakeClock) now() time.Time          { return c.t }
func (c *fakeClock) advance(d time.Duration) { c.t = c.t.Add(d) }
func withPods(c ClusterStatus, pods ...PodStatus) ClusterStatus {
	c.Pods = pods
	return c
}

func TestCheckPodRestarts(t *testing.T) {
	cluster := healthyCluster("backstage", "backstage-db")
	provider := NewMockProvider([]ClusterStatus{cluster}, nil)
	m := NewMonitor("cnpg", "", 0, "", 0, provider)
	clock := &fakeClock{t: time.Now()}
	m.now = clock.now

	// The first check only records the counts, even though a pod has restarted before.
	result := m.Check(t.Context())
	require.Equal(t, monitors.RAGGreen, result.Status, result.Value)

	clock.advance(time.Minute)
	provider.SetClusters([]ClusterStatus{withPods(cluster, PodStatus{Name: "backstage-db-1"}, PodStatus{Name: "backstage-db-2", Restarts: 4})})
	result = m.Check(t.Context())
	assert.Equal(t, monitors.RAGRed, result.Status)
	assert.Equal(t, "backstage/backstage-db: pod backstage-db-2 restarted 1 times in last 15m", result.Value)

	// The problem stays active inside the window so alertthreshold > 1 can still fire.
	clock.advance(5 * time.Minute)
	result = m.Check(t.Context())
	assert.Equal(t, monitors.RAGRed, result.Status, "still inside the window")

	clock.advance(5 * time.Minute)
	provider.SetClusters([]ClusterStatus{withPods(cluster, PodStatus{Name: "backstage-db-1"}, PodStatus{Name: "backstage-db-2", Restarts: 6})})
	result = m.Check(t.Context())
	assert.Equal(t, "backstage/backstage-db: pod backstage-db-2 restarted 3 times in last 15m", result.Value)

	// 16 minutes after the first increase only the second one is in the window.
	clock.advance(6 * time.Minute)
	result = m.Check(t.Context())
	assert.Equal(t, "backstage/backstage-db: pod backstage-db-2 restarted 2 times in last 15m", result.Value)

	clock.advance(10 * time.Minute)
	result = m.Check(t.Context())
	assert.Equal(t, monitors.RAGGreen, result.Status, "window has passed: %s", result.Value)

	// A replacement pod has no history, so it is only recorded.
	provider.SetClusters([]ClusterStatus{withPods(cluster, PodStatus{Name: "backstage-db-1"}, PodStatus{Name: "backstage-db-3", Restarts: 1})})
	result = m.Check(t.Context())
	assert.Equal(t, monitors.RAGGreen, result.Status, result.Value)
}

func TestCheckPodRestartsKeptAcrossProviderErrors(t *testing.T) {
	cluster := healthyCluster("backstage", "backstage-db")
	provider := NewMockProvider([]ClusterStatus{cluster}, nil)
	m := NewMonitor("cnpg", "", 0, "", 0, provider)
	require.Equal(t, monitors.RAGGreen, m.Check(t.Context()).Status)

	provider.SetError(errors.New("timeout"))
	require.Equal(t, monitors.RAGError, m.Check(t.Context()).Status)

	provider.SetError(nil)
	provider.SetClusters([]ClusterStatus{withPods(cluster, PodStatus{Name: "backstage-db-1", Restarts: 1}, PodStatus{Name: "backstage-db-2", Restarts: 3})})
	result := m.Check(t.Context())
	assert.Equal(t, monitors.RAGRed, result.Status)
	assert.Equal(t, "backstage/backstage-db: pod backstage-db-1 restarted 1 times in last 15m", result.Value)
}

func TestNamespacesPassedToProvider(t *testing.T) {
	provider := NewMockProvider(nil, nil)
	m := NewMonitor("cnpg", " backstage, mailbot ,,", 0, "", 0, provider)
	m.Check(t.Context())
	assert.Equal(t, []string{"backstage", "mailbot"}, provider.LastNamespaces())

	m = NewMonitor("cnpg", "", 0, "", 0, provider)
	m.Check(t.Context())
	assert.Empty(t, provider.LastNamespaces())
}

func TestMonitorDefaultsAndAccessors(t *testing.T) {
	m := NewMonitor("cnpg", "", 0, "", 0, nil)
	assert.Equal(t, "k8scnpg_cnpg", m.Name())
	assert.Equal(t, "K8s CNPG: cnpg", m.DisplayName())
	assert.Equal(t, Group, m.Group())
	assert.Equal(t, 1, m.AlertThreshold())
	result := m.Check(t.Context())
	assert.Equal(t, monitors.RAGError, result.Status, "no Kubernetes client is an error, not a healthy cluster")
	assert.Contains(t, result.Value, "kubernetes client unavailable")
}

func TestSave(t *testing.T) {
	cfg := &config.Config{}
	NewMonitor("cnpg", "backstage,mailbot", 0, "", 3, nil).Save(cfg)
	assert.Equal(t, config.K8sCNPGConfig{
		Namespaces:     "backstage,mailbot",
		MaxBackupAge:   DefaultMaxBackupAge,
		Icon:           Icon,
		AlertThreshold: 3,
	}, cfg.Monitoring.K8sCNPG["cnpg"])

	NewMonitor("nobackups", "", -1, "server", 0, nil).Save(cfg)
	assert.Equal(t, -1, cfg.Monitoring.K8sCNPG["nobackups"].MaxBackupAge)
	assert.Equal(t, "server", cfg.Monitoring.K8sCNPG["nobackups"].Icon)
	assert.Len(t, cfg.Monitoring.K8sCNPG, 2)
}
