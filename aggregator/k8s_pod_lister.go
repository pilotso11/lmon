package aggregator

import (
	"context"
	"fmt"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// K8sPodLister discovers lmon node pods via the official Kubernetes client-go library.
type K8sPodLister struct {
	client    kubernetes.Interface
	namespace string // empty = all namespaces
}

// NewK8sPodLister creates a PodLister using an existing Kubernetes clientset.
// namespace restricts discovery to a single namespace; empty means all namespaces.
func NewK8sPodLister(client kubernetes.Interface, namespace string) *K8sPodLister {
	return &K8sPodLister{
		client:    client,
		namespace: namespace,
	}
}

// ListPods queries the Kubernetes API for pods matching the given label selector.
// Only Running pods with a PodIP are returned, at most one per node.
func (l *K8sPodLister) ListPods(ctx context.Context, label string) ([]NodeEndpoint, error) {
	podList, err := l.client.CoreV1().Pods(l.namespace).List(ctx, metav1.ListOptions{
		LabelSelector: label,
	})
	if err != nil {
		return nil, fmt.Errorf("list pods: %w", err)
	}

	// Endpoints are named by node so that a DaemonSet rollout, which replaces
	// every pod, keeps the same identity and does not trigger an alert storm.
	endpoints := make([]NodeEndpoint, 0, len(podList.Items))
	created := make(map[string]metav1.Time)
	index := make(map[string]int)
	for _, pod := range podList.Items {
		if pod.Status.PodIP == "" || pod.Status.Phase != "Running" {
			continue
		}
		name := pod.Spec.NodeName
		if name == "" {
			name = pod.Name
		}
		ep := NodeEndpoint{Name: name, Address: pod.Status.PodIP}
		// Old and new pods can both run on a node during a rollout; scrape only the newest.
		if i, ok := index[name]; ok {
			if pod.CreationTimestamp.After(created[name].Time) {
				endpoints[i] = ep
				created[name] = pod.CreationTimestamp
			}
			continue
		}
		index[name] = len(endpoints)
		created[name] = pod.CreationTimestamp
		endpoints = append(endpoints, ep)
	}

	return endpoints, nil
}
