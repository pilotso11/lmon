package aggregator

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

func TestK8sPodLister_RunningPodsReturned(t *testing.T) {
	client := fake.NewSimpleClientset(
		&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "pod-1", Namespace: "default", Labels: map[string]string{"app": "lmon"}},
			Status:     corev1.PodStatus{Phase: corev1.PodRunning, PodIP: "10.0.0.1"},
		},
		&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "pod-2", Namespace: "default", Labels: map[string]string{"app": "lmon"}},
			Status:     corev1.PodStatus{Phase: corev1.PodRunning, PodIP: "10.0.0.2"},
		},
	)

	lister := NewK8sPodLister(client, "default")
	endpoints, err := lister.ListPods(t.Context(), "app=lmon")
	require.NoError(t, err)
	assert.Len(t, endpoints, 2)
	assert.Equal(t, "pod-1", endpoints[0].Name)
	assert.Equal(t, "10.0.0.1", endpoints[0].Address)
	assert.Equal(t, "pod-2", endpoints[1].Name)
	assert.Equal(t, "10.0.0.2", endpoints[1].Address)
}

func TestK8sPodLister_PendingPodsFiltered(t *testing.T) {
	client := fake.NewSimpleClientset(
		&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "running", Namespace: "default", Labels: map[string]string{"app": "lmon"}},
			Status:     corev1.PodStatus{Phase: corev1.PodRunning, PodIP: "10.0.0.1"},
		},
		&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "pending", Namespace: "default", Labels: map[string]string{"app": "lmon"}},
			Status:     corev1.PodStatus{Phase: corev1.PodPending, PodIP: "10.0.0.2"},
		},
	)

	lister := NewK8sPodLister(client, "default")
	endpoints, err := lister.ListPods(t.Context(), "app=lmon")
	require.NoError(t, err)
	assert.Len(t, endpoints, 1)
	assert.Equal(t, "running", endpoints[0].Name)
}

func TestK8sPodLister_PodsWithoutIPFiltered(t *testing.T) {
	client := fake.NewSimpleClientset(
		&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "with-ip", Namespace: "default", Labels: map[string]string{"app": "lmon"}},
			Status:     corev1.PodStatus{Phase: corev1.PodRunning, PodIP: "10.0.0.1"},
		},
		&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "no-ip", Namespace: "default", Labels: map[string]string{"app": "lmon"}},
			Status:     corev1.PodStatus{Phase: corev1.PodRunning, PodIP: ""},
		},
	)

	lister := NewK8sPodLister(client, "default")
	endpoints, err := lister.ListPods(t.Context(), "app=lmon")
	require.NoError(t, err)
	assert.Len(t, endpoints, 1)
	assert.Equal(t, "with-ip", endpoints[0].Name)
}

func TestK8sPodLister_MixedPodStates(t *testing.T) {
	client := fake.NewSimpleClientset(
		&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "good-1", Namespace: "default", Labels: map[string]string{"app": "lmon"}},
			Status:     corev1.PodStatus{Phase: corev1.PodRunning, PodIP: "10.0.0.1"},
		},
		&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "pending", Namespace: "default", Labels: map[string]string{"app": "lmon"}},
			Status:     corev1.PodStatus{Phase: corev1.PodPending, PodIP: "10.0.0.2"},
		},
		&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "no-ip", Namespace: "default", Labels: map[string]string{"app": "lmon"}},
			Status:     corev1.PodStatus{Phase: corev1.PodRunning},
		},
		&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "good-2", Namespace: "default", Labels: map[string]string{"app": "lmon"}},
			Status:     corev1.PodStatus{Phase: corev1.PodRunning, PodIP: "10.0.0.3"},
		},
		&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "failed", Namespace: "default", Labels: map[string]string{"app": "lmon"}},
			Status:     corev1.PodStatus{Phase: corev1.PodFailed, PodIP: "10.0.0.4"},
		},
	)

	lister := NewK8sPodLister(client, "default")
	endpoints, err := lister.ListPods(t.Context(), "app=lmon")
	require.NoError(t, err)
	assert.Len(t, endpoints, 2)
	assert.Equal(t, "good-1", endpoints[0].Name)
	assert.Equal(t, "good-2", endpoints[1].Name)
}

func TestK8sPodLister_EmptyResult(t *testing.T) {
	client := fake.NewSimpleClientset()

	lister := NewK8sPodLister(client, "default")
	endpoints, err := lister.ListPods(t.Context(), "app=lmon")
	require.NoError(t, err)
	assert.Empty(t, endpoints)
	assert.NotNil(t, endpoints)
}

func TestK8sPodLister_APIErrorPropagated(t *testing.T) {
	client := fake.NewSimpleClientset()
	client.PrependReactor("list", "pods", func(_ k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, fmt.Errorf("api unavailable")
	})

	lister := NewK8sPodLister(client, "default")
	_, err := lister.ListPods(t.Context(), "app=lmon")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "list pods:")
	assert.Contains(t, err.Error(), "api unavailable")
}

func TestK8sPodLister_NamespaceScoping(t *testing.T) {
	client := fake.NewSimpleClientset(
		&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "pod-default", Namespace: "default", Labels: map[string]string{"app": "lmon"}},
			Status:     corev1.PodStatus{Phase: corev1.PodRunning, PodIP: "10.0.0.1"},
		},
		&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "pod-system", Namespace: "kube-system", Labels: map[string]string{"app": "lmon"}},
			Status:     corev1.PodStatus{Phase: corev1.PodRunning, PodIP: "10.0.0.2"},
		},
	)

	lister := NewK8sPodLister(client, "kube-system")
	endpoints, err := lister.ListPods(t.Context(), "app=lmon")
	require.NoError(t, err)
	assert.Len(t, endpoints, 1)
	assert.Equal(t, "pod-system", endpoints[0].Name)
}

func TestK8sPodLister_AllNamespaces(t *testing.T) {
	client := fake.NewSimpleClientset(
		&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "pod-default", Namespace: "default", Labels: map[string]string{"app": "lmon"}},
			Status:     corev1.PodStatus{Phase: corev1.PodRunning, PodIP: "10.0.0.1"},
		},
		&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "pod-system", Namespace: "kube-system", Labels: map[string]string{"app": "lmon"}},
			Status:     corev1.PodStatus{Phase: corev1.PodRunning, PodIP: "10.0.0.2"},
		},
	)

	// Empty namespace means all namespaces
	lister := NewK8sPodLister(client, "")
	endpoints, err := lister.ListPods(context.Background(), "app=lmon")
	require.NoError(t, err)
	assert.Len(t, endpoints, 2)
}

func TestK8sPodLister_NamesByNode(t *testing.T) {
	client := fake.NewSimpleClientset(
		&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "lmon-node-abcde", Namespace: "lmon", Labels: map[string]string{"app": "lmon"}},
			Spec:       corev1.PodSpec{NodeName: "ubuntu-4gb-nbg1-2"},
			Status:     corev1.PodStatus{Phase: corev1.PodRunning, PodIP: "10.0.0.1"},
		},
		&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "lmon-node-unscheduled", Namespace: "lmon", Labels: map[string]string{"app": "lmon"}},
			Status:     corev1.PodStatus{Phase: corev1.PodRunning, PodIP: "10.0.0.2"},
		},
	)

	endpoints, err := NewK8sPodLister(client, "lmon").ListPods(t.Context(), "app=lmon")
	require.NoError(t, err)
	names := []string{}
	for _, e := range endpoints {
		names = append(names, e.Name)
	}
	assert.ElementsMatch(t, []string{"ubuntu-4gb-nbg1-2", "lmon-node-unscheduled"}, names,
		"node name is used so a DaemonSet rollout keeps the same identity; pod name is the fallback")
}

func TestK8sPodLister_OnePodPerNode(t *testing.T) {
	now := time.Now()
	client := fake.NewSimpleClientset(
		&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "old", Namespace: "lmon", Labels: map[string]string{"app": "lmon"},
				CreationTimestamp: metav1.NewTime(now.Add(-time.Hour))},
			Spec:   corev1.PodSpec{NodeName: "node-a"},
			Status: corev1.PodStatus{Phase: corev1.PodRunning, PodIP: "10.0.0.1"},
		},
		&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "new", Namespace: "lmon", Labels: map[string]string{"app": "lmon"},
				CreationTimestamp: metav1.NewTime(now)},
			Spec:   corev1.PodSpec{NodeName: "node-a"},
			Status: corev1.PodStatus{Phase: corev1.PodRunning, PodIP: "10.0.0.2"},
		},
	)

	endpoints, err := NewK8sPodLister(client, "lmon").ListPods(t.Context(), "app=lmon")
	require.NoError(t, err)
	require.Len(t, endpoints, 1, "overlapping pods during a rollout must not both be scraped as one node")
	assert.Equal(t, "node-a", endpoints[0].Name)
	assert.Equal(t, "10.0.0.2", endpoints[0].Address, "newest pod wins")
}

func TestK8sPodLister_PrefersReadyPodOnNode(t *testing.T) {
	now := time.Now()
	pod := func(name, ip string, age time.Duration, ready bool) *corev1.Pod {
		status := corev1.ConditionFalse
		if ready {
			status = corev1.ConditionTrue
		}
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "lmon", Labels: map[string]string{"app": "lmon"},
				CreationTimestamp: metav1.NewTime(now.Add(-age))},
			Spec: corev1.PodSpec{NodeName: "node-a"},
			Status: corev1.PodStatus{Phase: corev1.PodRunning, PodIP: ip,
				Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: status}}},
		}
	}

	tests := []struct {
		name   string
		pods   []runtime.Object
		wantIP string
	}{
		{
			name:   "ready old pod beats unready new pod",
			pods:   []runtime.Object{pod("old", "10.0.0.1", time.Hour, true), pod("new", "10.0.0.2", 0, false)},
			wantIP: "10.0.0.1",
		},
		{
			name:   "unready new pod listed first still loses to ready pod",
			pods:   []runtime.Object{pod("new", "10.0.0.2", 0, false), pod("old", "10.0.0.1", time.Hour, true)},
			wantIP: "10.0.0.1",
		},
		{
			name: "newest of several ready pods",
			pods: []runtime.Object{pod("a", "10.0.0.1", 2*time.Hour, true), pod("b", "10.0.0.2", time.Hour, true),
				pod("c", "10.0.0.3", 0, false)},
			wantIP: "10.0.0.2",
		},
		{
			name:   "no ready pods falls back to newest",
			pods:   []runtime.Object{pod("old", "10.0.0.1", time.Hour, false), pod("new", "10.0.0.2", 0, false)},
			wantIP: "10.0.0.2",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			endpoints, err := NewK8sPodLister(fake.NewSimpleClientset(tt.pods...), "lmon").ListPods(t.Context(), "app=lmon")
			require.NoError(t, err)
			require.Len(t, endpoints, 1)
			assert.Equal(t, "node-a", endpoints[0].Name)
			assert.Equal(t, tt.wantIP, endpoints[0].Address)
		})
	}
}
