package k8scnpg

import (
	"context"
	"sync"
)

// MockProvider is a mock implementation of Provider for unit and integration tests.
// It allows you to simulate CNPG cluster statuses and errors.
type MockProvider struct {
	mu             sync.Mutex
	clusters       []ClusterStatus
	err            error
	lastNamespaces []string
}

// NewMockProvider returns a new MockProvider with the specified clusters and error.
func NewMockProvider(clusters []ClusterStatus, err error) *MockProvider {
	return &MockProvider{clusters: clusters, err: err}
}

// SetClusters replaces the clusters returned by GetClusters.
func (m *MockProvider) SetClusters(clusters []ClusterStatus) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.clusters = clusters
}

// SetError sets the error returned by GetClusters.
func (m *MockProvider) SetError(err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.err = err
}

// LastNamespaces returns the namespaces passed to the last GetClusters call.
func (m *MockProvider) LastNamespaces() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.lastNamespaces
}

// GetClusters returns the configured clusters and error.
func (m *MockProvider) GetClusters(_ context.Context, namespaces []string) ([]ClusterStatus, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.lastNamespaces = namespaces
	if m.err != nil {
		return nil, m.err
	}
	return m.clusters, nil
}
