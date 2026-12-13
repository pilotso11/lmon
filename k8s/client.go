// Package k8s provides a shared Kubernetes client factory for all k8s-dependent
// components. It supports in-cluster configuration and optional kubeconfig file paths.
package k8s

import (
	"errors"
	"fmt"

	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

// ErrNoClient is returned by k8s monitors that have no Kubernetes client,
// for example when creating one failed at startup.
var ErrNoClient = errors.New("kubernetes client unavailable")

// Clients holds the typed clientset and the dynamic client, both built from one rest config.
type Clients struct {
	Clientset kubernetes.Interface
	Dynamic   dynamic.Interface
}

// NewClients creates the Kubernetes clients. If inCluster is true, it uses
// in-cluster service account credentials. Otherwise it reads the kubeconfig file.
func NewClients(inCluster bool, kubeconfig string) (*Clients, error) {
	cfg, err := newRestConfig(inCluster, kubeconfig)
	if err != nil {
		return nil, err
	}

	cs, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return nil, fmt.Errorf("create clientset: %w", err)
	}
	dyn, err := dynamic.NewForConfig(cfg)
	if err != nil {
		return nil, fmt.Errorf("create dynamic client: %w", err)
	}
	return &Clients{Clientset: cs, Dynamic: dyn}, nil
}

func newRestConfig(inCluster bool, kubeconfig string) (*rest.Config, error) {
	if inCluster {
		cfg, err := rest.InClusterConfig()
		if err != nil {
			return nil, fmt.Errorf("in-cluster config: %w", err)
		}
		return cfg, nil
	}
	cfg, err := clientcmd.BuildConfigFromFlags("", kubeconfig)
	if err != nil {
		return nil, fmt.Errorf("kubeconfig %q: %w", kubeconfig, err)
	}
	return cfg, nil
}
