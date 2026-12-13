package aggregator

import (
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"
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
// Only Running pods with a PodIP are returned, at most one per node,
// preferring a Ready pod and then the newest.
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
	chosen := make(map[string]corev1.Pod)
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
		// Old and new pods can both run on a node during a rollout; scrape only one.
		if i, ok := index[name]; ok {
			if betterPod(pod, chosen[name]) {
				endpoints[i] = ep
				chosen[name] = pod
			}
			continue
		}
		index[name] = len(endpoints)
		chosen[name] = pod
		endpoints = append(endpoints, ep)
	}

	return endpoints, nil
}

// betterPod reports whether a should be scraped instead of b: a Ready pod
// beats one that is not Ready, then the newer pod wins.
func betterPod(a, b corev1.Pod) bool {
	if aReady, bReady := podReady(a), podReady(b); aReady != bReady {
		return aReady
	}
	return a.CreationTimestamp.After(b.CreationTimestamp.Time)
}

func podReady(pod corev1.Pod) bool {
	for _, c := range pod.Status.Conditions {
		if c.Type == corev1.PodReady {
			return c.Status == corev1.ConditionTrue
		}
	}
	return false
}
