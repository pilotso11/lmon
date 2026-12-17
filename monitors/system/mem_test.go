// mem_test.go contains unit tests for the Mem monitor implementation and its integration with the monitoring service.
package system

import (
	"os"
	"testing"
	"time"

	"github.com/shirou/gopsutil/v3/mem"
	"github.com/stretchr/testify/assert"
	"go.uber.org/atomic"

	"lmon/common"
	"lmon/config"
	"lmon/monitors"
)

// TestNewMem verifies that a Mem monitor can be created and added to a monitoring service.
func TestNewMem(t *testing.T) {
	push := monitors.NewMockPush()
	d := NewMem(90, "", 0, MockMemProvider{Current: atomic.NewFloat64(0)})
	svc := monitors.NewService(t.Context(), time.Second, time.Millisecond, push.Push)
	svc.Add(t.Context(), d)
	assert.Equal(t, 1, svc.Size(), "one monitor added")
}

// TestMem_DisplayName verifies that DisplayName returns the expected string for the memory monitor.
func TestMem_DisplayName(t *testing.T) {
	c := Mem{}
	assert.Equal(t, "mem", c.DisplayName(), "DisplayName should return 'mem'")
}

// TestMem_Group verifies that Group returns the correct group name for the memory monitor.
func TestMem_Group(t *testing.T) {
	c := Mem{}
	assert.Equal(t, Group, c.Group(), "Group should return the Group constant value")
	assert.Equal(t, "system", c.Group(), "Group should return 'system'")
}

// TestMem_Name verifies that Name returns the correct unique identifier for the memory monitor.
func TestMem_Name(t *testing.T) {
	c := Mem{}
	expected := Group + "_mem"
	assert.Equal(t, expected, c.Name(), "Name should return Group+'_mem'")
	assert.Equal(t, "system_mem", c.Name(), "Name should return 'system_mem'")
}

// TestMem_Save verifies that Save correctly persists the memory monitor configuration.
func TestMem_Save(t *testing.T) {
	l := config.NewLoader("", []string{t.TempDir()})
	cfg, _ := l.Load()

	// Arrange
	c := Mem{
		threshold: 42,
		icon:      "icon-test",
	}

	// Act
	c.Save(cfg)

	// Assert
	assert.Equal(t, 42, cfg.Monitoring.System.Memory.Threshold, "Save should set the threshold")
	assert.Equal(t, "icon-test", cfg.Monitoring.System.Memory.Icon, "Save should set the icon")
}

// TestMem_DefaultImplSmokeTest verifies that the default implementation of Mem.Check does not return an error status.
func TestMem_DefaultImplSmokeTest(t *testing.T) {
	c := NewMem(100, "", 0, nil)
	r := c.Check(t.Context())
	assert.NotEqual(t, monitors.RAGError, r.Status, "status not error")
	assert.NotEqual(t, "0.0%", r.Value)
}

// TestMem_Check_Mock verifies Mem.Check with a mock provider for various usage scenarios and thresholds.
func TestMem_Check_Mock(t *testing.T) {
	tests := []struct {
		name      string
		usage     float64
		err       error
		threshold int
		want      monitors.Result
	}{
		{"green 50", 50, nil, 90, monitors.Result{Status: monitors.RAGGreen, Value: "50.0% of 100.0 GB", Value2: "50.0 GB used, 50.0 GB available"}},
		{"green 90", 80, nil, 90, monitors.Result{Status: monitors.RAGGreen, Value: "80.0% of 100.0 GB", Value2: "80.0 GB used, 20.0 GB available"}},
		{"amber 81", 81, nil, 90, monitors.Result{Status: monitors.RAGAmber, Value: "81.0% of 100.0 GB", Value2: "81.0 GB used, 19.0 GB available"}},
		{"amber 89", 89, nil, 90, monitors.Result{Status: monitors.RAGAmber, Value: "89.0% of 100.0 GB", Value2: "89.0 GB used, 11.0 GB available"}},
		{"red 90", 90, nil, 90, monitors.Result{Status: monitors.RAGRed, Value: "90.0% of 100.0 GB", Value2: "90.0 GB used, 10.0 GB available"}},
		{"red 100", 100, nil, 90, monitors.Result{Status: monitors.RAGRed, Value: "100.0% of 100.0 GB", Value2: "100.0 GB used, 0.0 GB available"}},
		{"err", 100, os.ErrPermission, 90, monitors.Result{Status: monitors.RAGError, Value: "error getting mem usage: permission denied"}},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			c := NewMem(tt.threshold, "", 0, MockMemProvider{Current: atomic.NewFloat64(tt.usage),
				total: 100 * common.Gigibyte, err: tt.err})
			r := c.Check(t.Context())
			assert.Equal(t, tt.want.Status, r.Status, "status")
			assert.Equal(t, tt.want.Value, r.Value, "value")
			assert.Equal(t, tt.want.Value2, r.Value2, "value2")
		})

	}
}

// TestMem_Check_UsesAvailable checks that usage counts all memory the kernel
// cannot hand out. gopsutil's Used and UsedPercent leave out page cache that is
// not reclaimable (such as tmpfs), so they under-report. The stat is from
// review-node's /proc/meminfo.
func TestMem_Check_UsesAvailable(t *testing.T) {
	const kb = 1024
	stat := mem.VirtualMemoryStat{
		Total:       6062052 * kb,
		Available:   4863456 * kb,
		Used:        708812 * kb,
		UsedPercent: 11.7,
	}
	// gopsutil's 11.7% would be Green against a threshold of 15.
	r := NewMem(15, "", 0, MockMemProvider{stat: &stat}).Check(t.Context())
	assert.Equal(t, monitors.RAGRed, r.Status)
	assert.Equal(t, "19.8% of 5.8 GB", r.Value)
	assert.Equal(t, "1.1 GB used, 4.6 GB available", r.Value2)
}

// TestMem_Check_NoneAvailable checks that a host with no available memory
// is Red, whatever gopsutil's lower Used figure says.
func TestMem_Check_NoneAvailable(t *testing.T) {
	stat := mem.VirtualMemoryStat{
		Total:       100 * common.Gigibyte,
		Used:        40 * common.Gigibyte,
		UsedPercent: 40,
	}
	r := NewMem(90, "", 0, MockMemProvider{stat: &stat}).Check(t.Context())
	assert.Equal(t, monitors.RAGRed, r.Status)
	assert.Equal(t, "100.0% of 100.0 GB", r.Value)
	assert.Equal(t, "100.0 GB used, 0.0 GB available", r.Value2)
}

// TestMem_Check_ZeroTotal checks that an empty stat is an error, not Green.
func TestMem_Check_ZeroTotal(t *testing.T) {
	r := NewMem(90, "", 0, MockMemProvider{stat: &mem.VirtualMemoryStat{}}).Check(t.Context())
	assert.Equal(t, monitors.RAGError, r.Status)
	assert.Equal(t, "error getting mem usage: total memory is 0", r.Value)
}

// TestMem_Check_AvailableAboveTotal checks that a bad Available does not wrap
// the uint64 subtraction.
func TestMem_Check_AvailableAboveTotal(t *testing.T) {
	stat := mem.VirtualMemoryStat{Total: 100 * common.Gigibyte, Available: 120 * common.Gigibyte}
	r := NewMem(90, "", 0, MockMemProvider{stat: &stat}).Check(t.Context())
	assert.Equal(t, monitors.RAGGreen, r.Status)
	assert.Equal(t, "0.0% of 100.0 GB", r.Value)
	assert.Equal(t, "0.0 GB used, 100.0 GB available", r.Value2)
}
