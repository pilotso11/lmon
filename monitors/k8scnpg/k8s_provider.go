package k8scnpg

import (
	"context"
	"fmt"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
)

// instanceSelector selects a cluster's instance pods. podRole excludes the
// job and pooler pods that also carry the cluster label.
const instanceSelector = "cnpg.io/cluster=%s,cnpg.io/podRole=instance"

var (
	clustersGVR         = schema.GroupVersionResource{Group: "postgresql.cnpg.io", Version: "v1", Resource: "clusters"}
	backupsGVR          = schema.GroupVersionResource{Group: "postgresql.cnpg.io", Version: "v1", Resource: "backups"}
	scheduledBackupsGVR = schema.GroupVersionResource{Group: "postgresql.cnpg.io", Version: "v1", Resource: "scheduledbackups"}
)

// K8sProvider reads CNPG clusters and backups through the dynamic client, so
// lmon does not depend on the CNPG Go module, and instance pods through the
// core clientset.
type K8sProvider struct {
	client  kubernetes.Interface
	dynamic dynamic.Interface
}

// NewK8sProvider creates a new K8sProvider with the given clients.
func NewK8sProvider(client kubernetes.Interface, dyn dynamic.Interface) *K8sProvider {
	return &K8sProvider{client: client, dynamic: dyn}
}

// GetClusters returns the status of all CNPG clusters in the given namespaces,
// or in all namespaces if none are given.
func (p *K8sProvider) GetClusters(ctx context.Context, namespaces []string) ([]ClusterStatus, error) {
	if len(namespaces) == 0 {
		namespaces = []string{metav1.NamespaceAll}
	}
	var result []ClusterStatus
	for _, ns := range namespaces {
		clusters, err := p.getClustersInNamespace(ctx, ns)
		if err != nil {
			return nil, err
		}
		result = append(result, clusters...)
	}
	return result, nil
}

func (p *K8sProvider) getClustersInNamespace(ctx context.Context, namespace string) ([]ClusterStatus, error) {
	clusterList, err := p.dynamic.Resource(clustersGVR).Namespace(namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list clusters: %w", err)
	}
	if len(clusterList.Items) == 0 {
		return nil, nil
	}

	backupList, err := p.dynamic.Resource(backupsGVR).Namespace(namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list backups: %w", err)
	}
	lastBackups := newestCompletedBackups(backupList.Items)

	scheduledList, err := p.dynamic.Resource(scheduledBackupsGVR).Namespace(namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list scheduledbackups: %w", err)
	}
	backupsConfigured := make(map[string]bool)
	for _, b := range slices.Concat(backupList.Items, scheduledList.Items) {
		cluster, _, _ := unstructured.NestedString(b.Object, "spec", "cluster", "name")
		backupsConfigured[b.GetNamespace()+"/"+cluster] = true
	}

	result := make([]ClusterStatus, 0, len(clusterList.Items))
	for _, item := range clusterList.Items {
		key := item.GetNamespace() + "/" + item.GetName()
		pods, err := p.getInstancePods(ctx, item.GetNamespace(), item.GetName())
		if err != nil {
			return nil, err
		}
		obj := item.Object
		phase, _, _ := unstructured.NestedString(obj, "status", "phase")
		instances, _, _ := unstructured.NestedInt64(obj, "spec", "instances")
		ready, _, _ := unstructured.NestedInt64(obj, "status", "readyInstances")
		archivingFailed, archivingMsg := conditionFalse(obj, "ContinuousArchiving")
		backupFailed, backupMsg := conditionFalse(obj, "LastBackupSucceeded")
		result = append(result, ClusterStatus{
			Namespace:         item.GetNamespace(),
			Name:              item.GetName(),
			Phase:             phase,
			Instances:         int(instances),
			ReadyInstances:    int(ready),
			ArchivingFailed:   archivingFailed,
			ArchivingMessage:  archivingMsg,
			LastBackupFailed:  backupFailed,
			LastBackupMessage: backupMsg,
			CreatedAt:         item.GetCreationTimestamp().Time,
			BackupsConfigured: backupsConfigured[key],
			LastBackupAt:      lastBackups[key],
			Pods:              pods,
		})
	}
	return result, nil
}

func (p *K8sProvider) getInstancePods(ctx context.Context, namespace, cluster string) ([]PodStatus, error) {
	podList, err := p.client.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{
		LabelSelector: fmt.Sprintf(instanceSelector, cluster),
	})
	if err != nil {
		return nil, fmt.Errorf("list pods: %w", err)
	}
	pods := make([]PodStatus, 0, len(podList.Items))
	for _, pod := range podList.Items {
		pods = append(pods, podStatus(pod))
	}
	return pods, nil
}

// newestCompletedBackups maps namespace/cluster to the stoppedAt time of its
// newest completed Backup. status.lastSuccessfulBackup on the Cluster is not
// used because backup plugins do not set it.
func newestCompletedBackups(backups []unstructured.Unstructured) map[string]time.Time {
	newest := make(map[string]time.Time)
	for _, b := range backups {
		phase, _, _ := unstructured.NestedString(b.Object, "status", "phase")
		if phase != "completed" {
			continue
		}
		cluster, _, _ := unstructured.NestedString(b.Object, "spec", "cluster", "name")
		stoppedAt, _, _ := unstructured.NestedString(b.Object, "status", "stoppedAt")
		stopped, err := time.Parse(time.RFC3339, stoppedAt)
		if err != nil {
			continue
		}
		key := b.GetNamespace() + "/" + cluster
		if stopped.After(newest[key]) {
			newest[key] = stopped
		}
	}
	return newest
}

// conditionFalse reports whether the named status condition is present with
// status "False", and returns its message. An absent condition is not a failure.
func conditionFalse(obj map[string]any, condType string) (bool, string) {
	conditions, _, _ := unstructured.NestedSlice(obj, "status", "conditions")
	for _, c := range conditions {
		cond, ok := c.(map[string]any)
		if !ok || cond["type"] != condType {
			continue
		}
		if cond["status"] == "False" {
			msg, _ := cond["message"].(string)
			return true, msg
		}
		return false, ""
	}
	return false, ""
}

func podStatus(pod corev1.Pod) PodStatus {
	ps := PodStatus{Name: pod.Name}
	for _, cs := range slices.Concat(pod.Status.InitContainerStatuses, pod.Status.ContainerStatuses) {
		ps.Restarts += int(cs.RestartCount)
		if cs.State.Waiting != nil && cs.State.Waiting.Reason == "CrashLoopBackOff" {
			ps.CrashLooping = true
		}
	}
	return ps
}
