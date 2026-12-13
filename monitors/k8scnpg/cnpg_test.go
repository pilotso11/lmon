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
		Namespace:      namespace,
		Name:           name,
		Phase:          HealthyPhase,
		Instances:      2,
		ReadyInstances: 2,
		CreatedAt:      time.Now().Add(-100 * time.Hour),
		LastBackupAt:   time.Now().Add(-time.Hour),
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

func TestCheckPodRestarts(t *testing.T) {
	cluster := healthyCluster("backstage", "backstage-db")
	provider := NewMockProvider([]ClusterStatus{cluster}, nil)
	m := NewMonitor("cnpg", "", 0, "", 0, provider)

	// The first check only records the counts, even though a pod has restarted before.
	result := m.Check(t.Context())
	require.Equal(t, monitors.RAGGreen, result.Status, result.Value)

	restarted := modified(cluster, func(c *ClusterStatus) {
		c.Pods = []PodStatus{{Name: "backstage-db-1", Restarts: 0}, {Name: "backstage-db-2", Restarts: 4}}
	})
	provider.SetClusters([]ClusterStatus{restarted})
	result = m.Check(t.Context())
	assert.Equal(t, monitors.RAGRed, result.Status)
	assert.Equal(t, "backstage/backstage-db: pod backstage-db-2 restarted (3 -> 4)", result.Value)

	result = m.Check(t.Context())
	assert.Equal(t, monitors.RAGGreen, result.Status, "no further restarts")

	// A replacement pod has no history, so it is only recorded.
	replaced := modified(cluster, func(c *ClusterStatus) {
		c.Pods = []PodStatus{{Name: "backstage-db-1", Restarts: 0}, {Name: "backstage-db-3", Restarts: 1}}
	})
	provider.SetClusters([]ClusterStatus{replaced})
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
	provider.SetClusters([]ClusterStatus{modified(cluster, func(c *ClusterStatus) {
		c.Pods = []PodStatus{{Name: "backstage-db-1", Restarts: 1}, {Name: "backstage-db-2", Restarts: 3}}
	})})
	result := m.Check(t.Context())
	assert.Equal(t, monitors.RAGRed, result.Status)
	assert.Equal(t, "backstage/backstage-db: pod backstage-db-1 restarted (0 -> 1)", result.Value)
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
	assert.Equal(t, monitors.RAGGreen, m.Check(t.Context()).Status, "noop provider reports no clusters")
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
