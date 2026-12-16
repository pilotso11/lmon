package config

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestConfigClone(t *testing.T) {
	c := &Config{Monitoring: MonitoringConfig{
		Interval:                 5,
		Disk:                     map[string]DiskConfig{"root": {Path: "/"}},
		Healthcheck:              map[string]HealthcheckConfig{"h": {URL: "u"}},
		Ping:                     map[string]PingConfig{"p": {Address: "a"}},
		Docker:                   map[string]DockerConfig{"d": {Containers: "c"}},
		K8sEvents:                map[string]K8sEventsConfig{"e": {}},
		K8sNodes:                 map[string]K8sNodesConfig{"n": {}},
		K8sService:               map[string]K8sServiceConfig{"s": {}},
		K8sCNPG:                  map[string]K8sCNPGConfig{"c": {}},
		AllowedRestartContainers: []string{"x"},
	}, Webhook: WebhookConfig{URL: "w"}}

	got := c.Clone()
	assert.Equal(t, c, got)

	got.Monitoring.Disk["new"] = DiskConfig{}
	got.Monitoring.Ping["p"] = PingConfig{Address: "changed"}
	got.Monitoring.K8sCNPG["other"] = K8sCNPGConfig{}
	got.Monitoring.AllowedRestartContainers[0] = "y"
	got.Webhook.URL = "changed"
	assert.NotContains(t, c.Monitoring.Disk, "new")
	assert.Equal(t, "a", c.Monitoring.Ping["p"].Address)
	assert.NotContains(t, c.Monitoring.K8sCNPG, "other")
	assert.Equal(t, "x", c.Monitoring.AllowedRestartContainers[0])
	assert.Equal(t, "w", c.Webhook.URL)
}
