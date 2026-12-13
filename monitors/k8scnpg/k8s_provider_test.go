package k8scnpg

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

func makeCluster(namespace, name string, created time.Time, instances, ready int64, phase string, conditions ...map[string]any) *unstructured.Unstructured {
	conds := make([]any, 0, len(conditions))
	for _, c := range conditions {
		conds = append(conds, c)
	}
	u := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "postgresql.cnpg.io/v1",
		"kind":       "Cluster",
		"metadata": map[string]any{
			"name":      name,
			"namespace": namespace,
		},
		"spec": map[string]any{"instances": instances},
		"status": map[string]any{
			"phase":          phase,
			"readyInstances": ready,
			"conditions":     conds,
		},
	}}
	u.SetCreationTimestamp(metav1.NewTime(created))
	return u
}

func makeBackup(namespace, name, cluster, phase string, stopped time.Time) *unstructured.Unstructured {
	status := map[string]any{"phase": phase}
	if !stopped.IsZero() {
		status["stoppedAt"] = stopped.UTC().Format(time.RFC3339)
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "postgresql.cnpg.io/v1",
		"kind":       "Backup",
		"metadata": map[string]any{
			"name":      name,
			"namespace": namespace,
		},
		"spec":   map[string]any{"cluster": map[string]any{"name": cluster}},
		"status": status,
	}}
}

func makeScheduledBackup(namespace, name, cluster string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "postgresql.cnpg.io/v1",
		"kind":       "ScheduledBackup",
		"metadata": map[string]any{
			"name":      name,
			"namespace": namespace,
		},
		"spec": map[string]any{"cluster": map[string]any{"name": cluster}},
	}}
}

func condition(condType, status, message string) map[string]any {
	return map[string]any{"type": condType, "status": status, "message": message}
}

func makePod(namespace, name, cluster string, statuses ...corev1.ContainerStatus) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
			Labels:    map[string]string{"cnpg.io/cluster": cluster, "cnpg.io/podRole": "instance"},
		},
		Status: corev1.PodStatus{ContainerStatuses: statuses},
	}
}

func withLabels(pod *corev1.Pod, labels map[string]string) *corev1.Pod {
	pod.Labels = labels
	return pod
}

func withInit(pod *corev1.Pod, statuses ...corev1.ContainerStatus) *corev1.Pod {
	pod.Status.InitContainerStatuses = statuses
	return pod
}

func newFakeDynamic(objects ...runtime.Object) *dynamicfake.FakeDynamicClient {
	return dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		clustersGVR:         "ClusterList",
		backupsGVR:          "BackupList",
		scheduledBackupsGVR: "ScheduledBackupList",
	}, objects...)
}

func TestK8sProvider_GetClusters(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	created := now.Add(-200 * time.Hour)

	dyn := newFakeDynamic(
		makeCluster("backstage", "backstage-db", created, 2, 1, "Waiting for the instances to become active",
			condition("ContinuousArchiving", "True", ""),
			condition("LastBackupSucceeded", "True", "")),
		makeCluster("mailbot", "mailbot-db", created, 1, 1, HealthyPhase,
			condition("ContinuousArchiving", "False", "wal archive failed"),
			condition("LastBackupSucceeded", "False", "bucket not found")),
		// Newest completed backup wins; failed, running and other clusters' backups are ignored.
		makeBackup("backstage", "b1", "backstage-db", "completed", now.Add(-30*time.Hour)),
		makeBackup("backstage", "b2", "backstage-db", "completed", now.Add(-5*time.Hour)),
		makeBackup("backstage", "b3", "backstage-db", "failed", now.Add(-1*time.Hour)),
		makeBackup("backstage", "b4", "backstage-db", "running", time.Time{}),
		makeBackup("backstage", "b5", "other-db", "completed", now.Add(-1*time.Hour)),
		makeBackup("mailbot", "m1", "backstage-db", "completed", now.Add(-1*time.Hour)),
	)
	cs := fake.NewSimpleClientset(
		makePod("backstage", "backstage-db-1", "backstage-db",
			corev1.ContainerStatus{Name: "postgres", RestartCount: 2},
			corev1.ContainerStatus{Name: "sidecar", RestartCount: 1}),
		makePod("backstage", "backstage-db-2", "backstage-db",
			corev1.ContainerStatus{Name: "postgres", RestartCount: 7, State: corev1.ContainerState{
				Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"},
			}}),
		makePod("mailbot", "mailbot-db-1", "mailbot-db",
			corev1.ContainerStatus{Name: "postgres", RestartCount: 0}),
		withInit(makePod("mailbot", "mailbot-db-2", "mailbot-db",
			corev1.ContainerStatus{Name: "postgres", RestartCount: 1}),
			corev1.ContainerStatus{Name: "bootstrap-controller", RestartCount: 4, State: corev1.ContainerState{
				Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"},
			}}),
		// Pods without the cluster label, and job and pooler pods, are ignored.
		&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "backstage"}},
		withLabels(makePod("backstage", "backstage-db-1-initdb-xyz", "backstage-db",
			corev1.ContainerStatus{Name: "initdb", RestartCount: 9}), map[string]string{
			"cnpg.io/cluster": "backstage-db", "cnpg.io/jobRole": "initdb",
		}),
		withLabels(makePod("backstage", "backstage-db-pooler-abc", "backstage-db",
			corev1.ContainerStatus{Name: "pgbouncer", RestartCount: 9}), map[string]string{
			"cnpg.io/cluster": "backstage-db", "cnpg.io/podRole": "pooler",
		}),
		// An instance pod of a different cluster in the same namespace.
		makePod("backstage", "other-db-1", "other-db", corev1.ContainerStatus{Name: "postgres", RestartCount: 9}),
	)

	p := NewK8sProvider(cs, dyn)
	clusters, err := p.GetClusters(t.Context(), nil)
	require.NoError(t, err)
	require.Len(t, clusters, 2)

	byName := map[string]ClusterStatus{}
	for _, c := range clusters {
		byName[c.Namespace+"/"+c.Name] = c
	}

	b := byName["backstage/backstage-db"]
	assert.Equal(t, "Waiting for the instances to become active", b.Phase)
	assert.Equal(t, 2, b.Instances)
	assert.Equal(t, 1, b.ReadyInstances)
	assert.False(t, b.ArchivingFailed)
	assert.False(t, b.LastBackupFailed)
	assert.True(t, b.CreatedAt.Equal(created))
	assert.True(t, b.LastBackupAt.Equal(now.Add(-5*time.Hour)), "newest completed backup, got %v", b.LastBackupAt)
	assert.ElementsMatch(t, []PodStatus{
		{Name: "backstage-db-1", Restarts: 3},
		{Name: "backstage-db-2", Restarts: 7, CrashLooping: true},
	}, b.Pods)

	m := byName["mailbot/mailbot-db"]
	assert.Equal(t, HealthyPhase, m.Phase)
	assert.True(t, m.ArchivingFailed)
	assert.Equal(t, "wal archive failed", m.ArchivingMessage)
	assert.True(t, m.LastBackupFailed)
	assert.Equal(t, "bucket not found", m.LastBackupMessage)
	assert.True(t, m.LastBackupAt.IsZero(), "backup in another namespace must not count")
	assert.ElementsMatch(t, []PodStatus{
		{Name: "mailbot-db-1"},
		{Name: "mailbot-db-2", Restarts: 5, CrashLooping: true},
	}, m.Pods, "init container restarts and CrashLoopBackOff count")
}

func TestK8sProvider_GetClusters_BackupsConfigured(t *testing.T) {
	created := time.Now().Add(-100 * time.Hour)
	dyn := newFakeDynamic(
		makeCluster("a", "scheduled-db", created, 1, 1, HealthyPhase),
		makeCluster("a", "failed-backup-db", created, 1, 1, HealthyPhase),
		makeCluster("a", "no-backups-db", created, 1, 1, HealthyPhase),
		makeCluster("b", "scheduled-db", created, 1, 1, HealthyPhase),
		makeScheduledBackup("a", "daily", "scheduled-db"),
		makeBackup("a", "manual", "failed-backup-db", "failed", time.Time{}),
	)
	clusters, err := NewK8sProvider(fake.NewSimpleClientset(), dyn).GetClusters(t.Context(), nil)
	require.NoError(t, err)

	configured := map[string]bool{}
	for _, c := range clusters {
		configured[c.Namespace+"/"+c.Name] = c.BackupsConfigured
	}
	assert.Equal(t, map[string]bool{
		"a/scheduled-db":     true,
		"a/failed-backup-db": true,
		"a/no-backups-db":    false,
		"b/scheduled-db":     false, // the ScheduledBackup is in another namespace
	}, configured)
}

func TestK8sProvider_GetClusters_Namespaces(t *testing.T) {
	created := time.Now().Add(-time.Hour)
	dyn := newFakeDynamic(
		makeCluster("a", "a-db", created, 1, 1, HealthyPhase),
		makeCluster("b", "b-db", created, 1, 1, HealthyPhase),
		makeCluster("c", "c-db", created, 1, 1, HealthyPhase),
	)
	p := NewK8sProvider(fake.NewSimpleClientset(), dyn)

	clusters, err := p.GetClusters(t.Context(), []string{"a", "c"})
	require.NoError(t, err)
	names := []string{}
	for _, c := range clusters {
		names = append(names, c.Name)
	}
	assert.ElementsMatch(t, []string{"a-db", "c-db"}, names)
}

func TestK8sProvider_GetClusters_NoConditions(t *testing.T) {
	u := makeCluster("a", "a-db", time.Now(), 1, 1, HealthyPhase)
	unstructured.RemoveNestedField(u.Object, "status", "conditions")
	p := NewK8sProvider(fake.NewSimpleClientset(), newFakeDynamic(u))

	clusters, err := p.GetClusters(t.Context(), nil)
	require.NoError(t, err)
	require.Len(t, clusters, 1)
	assert.False(t, clusters[0].ArchivingFailed, "absent condition means archiving is not configured")
	assert.False(t, clusters[0].LastBackupFailed)
}

func TestK8sProvider_GetClusters_Errors(t *testing.T) {
	tests := []struct {
		name     string
		resource string
		dynamic  bool
		wantErr  string
	}{
		{name: "clusters", resource: "clusters", dynamic: true, wantErr: "list clusters"},
		{name: "backups", resource: "backups", dynamic: true, wantErr: "list backups"},
		{name: "scheduledbackups", resource: "scheduledbackups", dynamic: true, wantErr: "list scheduledbackups"},
		{name: "pods", resource: "pods", wantErr: "list pods"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dyn := newFakeDynamic(makeCluster("a", "a-db", time.Now(), 1, 1, HealthyPhase))
			cs := fake.NewSimpleClientset()
			reactor := func(k8stesting.Action) (bool, runtime.Object, error) {
				return true, nil, fmt.Errorf("forbidden")
			}
			if tt.dynamic {
				dyn.PrependReactor("list", tt.resource, reactor)
			} else {
				cs.PrependReactor("list", tt.resource, reactor)
			}

			_, err := NewK8sProvider(cs, dyn).GetClusters(t.Context(), nil)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
			assert.Contains(t, err.Error(), "forbidden")
		})
	}
}
