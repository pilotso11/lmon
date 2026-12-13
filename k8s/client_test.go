package k8s

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testKubeconfig = `apiVersion: v1
kind: Config
clusters:
- name: test
  cluster:
    server: https://127.0.0.1:6443
contexts:
- name: test
  context:
    cluster: test
    user: test
current-context: test
users:
- name: test
  user:
    token: abc
`

func TestNewClientsFromKubeconfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config")
	require.NoError(t, os.WriteFile(path, []byte(testKubeconfig), 0600))

	c, err := NewClients(false, path)
	require.NoError(t, err)
	assert.NotNil(t, c.Clientset)
	assert.NotNil(t, c.Dynamic)
}

func TestNewClientsErrors(t *testing.T) {
	_, err := NewClients(false, filepath.Join(t.TempDir(), "missing"))
	assert.ErrorContains(t, err, "kubeconfig")

	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	_, err = NewClients(true, "")
	assert.ErrorContains(t, err, "in-cluster config")
}
