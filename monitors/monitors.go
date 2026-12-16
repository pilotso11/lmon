// Package monitors provides the core monitoring service and abstractions for lmon.
// It defines monitor interfaces, result types, and the Service that manages monitor lifecycles.
package monitors

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/puzpuzpuz/xsync/v4"

	"lmon/common"
	"lmon/config"
)

// ErrNotFound is returned when a monitor is not found in the Service.
type ErrNotFound struct {
	Name string
}

func (e ErrNotFound) Error() string {
	return fmt.Sprintf("monitor %s not found", e.Name)
}

// RAG represents the Red-Amber-Green status for a monitor.
type RAG int

const (
	RAGUnknown RAG = iota // Status is unknown
	RAGError              // Monitor encountered an error
	RAGRed                // Monitor is in a red (critical) state
	RAGAmber              // Monitor is in an amber (warning) state
	RAGGreen              // Monitor is in a green (healthy) state
)

// String returns the string representation of the RAG status.
func (r RAG) String() string {
	switch r {
	case RAGGreen:
		return "Green"
	case RAGAmber:
		return "Amber"
	case RAGRed:
		return "Red"
	case RAGError:
		return "Error"
	default:
		return "Unknown"
	}
}

// Result represents the outcome of a single monitor check.
type Result struct {
	Status      RAG    // The RAG status of the check
	Value       string // Human-readable value or message
	Value2      string // Optional second value for additional context
	Group       string // Group/category of the monitor
	DisplayName string // Display name for UI
}

// Monitor is the interface implemented by all monitor types.
// It defines methods for checking status, naming, grouping, and saving configuration.
type Monitor interface {
	Check(ctx context.Context) Result // Perform a check and return the result
	DisplayName() string              // Human-readable name for display
	Group() string                    // Group/category of the monitor
	Name() string                     // Unique name/ID of the monitor
	Save(cfg *config.Config)          // Save monitor configuration to the provided config
	AlertThreshold() int              // Number of consecutive failures before triggering alert (default: 1)
}

// PushFunc is a callback called when a monitor's result changes.
// It receives the monitor, previous result, and new result.
type PushFunc func(ctx context.Context, m Monitor, prev, result Result)

// Service manages the lifecycle of monitors, periodic checks, and result storage.
// It is safe for concurrent use.
type Service struct {
	period   *common.AtomicDuration
	timeout  *common.AtomicDuration
	monitors *xsync.Map[string, Monitor] // Map of monitor names to Monitor instances
	result   *xsync.Map[string, Result]
	// regs holds the current registration of each name. A check keeps the
	// registration it ran for, so its result is dropped if the monitor was
	// replaced or removed meanwhile. This works for value-type monitors too.
	regs *xsync.Map[string, *registration]
	// resultMu makes "is this still the registered monitor?" and storing its
	// result one step, so a late result can't land after a replace or remove.
	resultMu     sync.Mutex
	failureCount *xsync.MapOf[string, *atomic.Int64]           // Track consecutive failures per monitor (atomic to avoid races)
	maintenance  *xsync.Map[string, *config.MaintenanceConfig] // Optional maintenance windows per monitor
	cancel       context.CancelFunc
	loopMu       sync.Mutex
	loopCtx      context.Context // the running check loop's context; a restart cancels it
	push         PushFunc
	wg           sync.WaitGroup
}

// NewService creates a new monitoring Service.
// period: how often to check all monitors.
// timeout: maximum duration for each check.
// push: callback for result changes (may be nil).
func NewService(ctx context.Context, period time.Duration, timeout time.Duration, push PushFunc) *Service {
	s := Service{
		period:       common.NewAtomicDuration(period),
		timeout:      common.NewAtomicDuration(timeout),
		monitors:     xsync.NewMap[string, Monitor](),
		result:       xsync.NewMap[string, Result](),
		regs:         xsync.NewMap[string, *registration](),
		failureCount: xsync.NewMapOf[string, *atomic.Int64](),
		maintenance:  xsync.NewMap[string, *config.MaintenanceConfig](),
		push:         push,
	}
	s.startMonitors(ctx)
	return &s
}

// SetPush sets or clears the push callback function.
// If push is nil, no callback will be invoked on result changes.
// We don't lock anything here because the push function is only called once during setup in
// normal operation.
func (s *Service) SetPush(push PushFunc) {
	s.push = push
}

// registration is one Add of a monitor. Its pointer identity marks which Add
// a check belongs to, and it keeps the checks of one monitor in order.
type registration struct {
	m       Monitor
	mu      sync.Mutex
	running context.Context // context of the check in flight; nil when none
	seq     uint64          // number of the latest check started
}

// start reserves the next check. It refuses while a check whose context is
// still live runs, so checks of one monitor don't overlap and store results
// out of order. A check whose context has ended but that has not returned
// (it ignores ctx) does not hold off the next one; its result is dropped by
// current.
func (r *registration) start(ctx context.Context) (uint64, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.running != nil && r.running.Err() == nil {
		return 0, false
	}
	r.seq++
	r.running = ctx
	return r.seq, true
}

func (r *registration) finish(seq uint64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.seq == seq {
		r.running = nil
	}
}

// current reports whether seq is the latest check started.
func (r *registration) current(seq uint64) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.seq == seq
}

// Add adds a monitor to the service and performs an initial check asynchronously.
// A monitor it replaces is closed, so its resources (e.g. Docker clients) are released.
func (s *Service) Add(ctx context.Context, m Monitor) {
	reg := &registration{m: m}
	// The first check is bounded and cancelled by a loop restart, like the
	// loop's own checks.
	s.loopMu.Lock()
	loopCtx := s.loopCtx
	s.loopMu.Unlock()
	checkCtx, cancel := context.WithTimeout(ctx, sanitizeTimeout(s.timeout.Load(), s.period.Load()))
	stopAfter := context.AfterFunc(loopCtx, cancel)
	seq, _ := reg.start(checkCtx) // before a tick can see reg
	s.resultMu.Lock()
	old, ok := s.monitors.LoadAndStore(m.Name(), m)
	s.regs.Store(m.Name(), reg)
	s.resultMu.Unlock()
	if ok && !sameMonitor(old, m) {
		if closer, ok := old.(io.Closer); ok {
			if err := closer.Close(); err != nil {
				log.Printf("Error closing replaced monitor %s: %v", m.Name(), err)
			}
		}
	}

	go func() {
		defer cancel()
		defer stopAfter()
		defer reg.finish(seq)
		if s.isInMaintenance(m.Name()) {
			return
		}
		result := m.Check(checkCtx)
		s.checkStoreAndPush(checkCtx, m, reg, seq, result)
	}()
}

// AddWithMaintenance adds a monitor with an associated maintenance window configuration.
// During the maintenance window, the monitor's checks, alerts, and DB recording are skipped.
func (s *Service) AddWithMaintenance(ctx context.Context, m Monitor, mc *config.MaintenanceConfig) {
	if mc != nil {
		s.maintenance.Store(m.Name(), mc)
	} else {
		s.maintenance.Delete(m.Name())
	}
	s.Add(ctx, m)
}

// sameMonitor reports whether a and b are the same pointer. Value-type
// monitors are copies, and comparing them can panic, so they never match.
func sameMonitor(a, b Monitor) bool {
	t := reflect.TypeOf(a)
	return t == reflect.TypeOf(b) && t.Kind() == reflect.Pointer && a == b
}

// isInMaintenance checks whether the named monitor is currently in a maintenance window.
func (s *Service) isInMaintenance(name string) bool {
	mc, ok := s.maintenance.Load(name)
	if !ok {
		return false
	}
	return IsInMaintenanceWindow(mc, time.Now())
}

// Remove removes a monitor from the service by its name.
// Returns ErrNotFound if the monitor does not exist.
func (s *Service) Remove(m Monitor) error {
	name := m.Name()
	s.resultMu.Lock()
	defer s.resultMu.Unlock()
	_, ok := s.monitors.Load(name)
	if !ok {
		return ErrNotFound{Name: name}
	}
	s.monitors.Delete(name)
	s.regs.Delete(name)
	s.result.Delete(name)       // Remove any pending result immediately
	s.failureCount.Delete(name) // Remove failure count
	s.maintenance.Delete(name)  // Remove maintenance window
	return nil
}

// Results return a clone of the current monitor results map.
// The returned map can be safely mutated by the caller.
func (s *Service) Results() map[string]Result {
	return xsync.ToPlainMap(s.result)
}

// SetPeriod changes the refresh period and timeout, and restarts the monitor checks.
func (s *Service) SetPeriod(ctx context.Context, period time.Duration, timeout time.Duration) {
	timeout = sanitizeTimeout(timeout, period)
	log.Printf("Setting new period %v and timeout %v", period, timeout)
	s.period.Store(period)
	s.timeout.Store(timeout)

	s.stopMonitors()
	s.startMonitors(ctx)
}

func sanitizeTimeout(timeout time.Duration, period time.Duration) time.Duration {
	if timeout >= period || timeout == 0 {
		timeout = time.Duration(float64(period) * 2 / 3)
	}
	return timeout
}

// stopMonitors stops all monitor routines and waits for them to finish.
func (s *Service) stopMonitors() {
	// Cancel the current monitors.
	log.Printf("Stopping monitors")
	s.cancel()

	// Wait for running monitors to stop.
	s.wg.Wait()
}

// startMonitors launches a goroutine to periodically check all monitors.
// Each check is run with a timeout context based on Service.timeout.
func (s *Service) startMonitors(ctx context.Context) {
	ctx, cancel := context.WithCancel(ctx)
	s.cancel = cancel
	s.loopMu.Lock()
	s.loopCtx = ctx
	s.loopMu.Unlock()
	s.wg.Add(1)
	go func(ctx context.Context) {
		defer s.wg.Done()
		// Validate timeout length
		log.Printf("Starting monitors with period %v and timeout %v", s.period.Load(), s.timeout.Load())
		ticker := time.NewTicker(s.period.Load())
		defer ticker.Stop()
		for {
			to := sanitizeTimeout(s.timeout.Load(), s.period.Load())

			if func() bool {
				toCtx, toCancel := context.WithTimeout(ctx, to)
				defer toCancel()
				s.checkMonitors(toCtx)

				// call cancel to release resources before we start the next tick or on end.
				select {
				case <-ctx.Done():
					return true
				case <-ticker.C: // wait
					return false
				}
			}() {
				return // cascade shutdown
			}
		}
	}(ctx)
}

// checkMonitors checks all monitors and updates the result map.
// Each check runs in its own goroutine in parallel.
// Monitors that are currently in a maintenance window are skipped entirely.
func (s *Service) checkMonitors(ctx context.Context) {
	now := time.Now()
	s.monitors.Range(func(key string, _ Monitor) bool {
		if mc, ok := s.maintenance.Load(key); ok && IsInMaintenanceWindow(mc, now) {
			return true // skip this monitor — in maintenance window
		}
		// Read the monitor and its registration together, so a check that
		// starts just after an Add is not mistaken for a stale one.
		s.resultMu.Lock()
		reg, _ := s.regs.Load(key)
		m, ok := s.monitors.Load(key)
		s.resultMu.Unlock()
		if !ok {
			return true
		}
		var seq uint64
		if reg != nil {
			if seq, ok = reg.start(ctx); !ok {
				return true // the previous check of this monitor is still running
			}
		}
		go func(ctx context.Context, m Monitor) {
			if reg != nil {
				defer reg.finish(seq)
			}
			// Store and push result if changed or first non-green
			s.checkStoreAndPush(ctx, m, reg, seq, m.Check(ctx))
		}(ctx, m)
		return true
	})
}

// checkStoreAndPush updates the result map and triggers the push callback if needed.
// It tracks consecutive failures and only triggers alerts when the alertThreshold is reached.
// reg and seq identify the check; the result is dropped if the name is no
// longer registered to reg, or a newer check of it has started.
func (s *Service) checkStoreAndPush(ctx context.Context, m Monitor, reg *registration, seq uint64, result Result) {
	// lmon cancelled the check itself (loop restart on SetConfig/SetPeriod, or
	// shutdown), so the result says nothing about the monitored thing. A real
	// timeout ends with DeadlineExceeded and is still counted.
	if errors.Is(ctx.Err(), context.Canceled) {
		log.Printf("%s: check cancelled, result dropped: %s", m.Name(), result.Value)
		return
	}
	result.DisplayName = m.DisplayName()
	result.Group = m.Group()

	s.resultMu.Lock()
	_, present := s.monitors.Load(m.Name())
	if cur, _ := s.regs.Load(m.Name()); !present || cur != reg {
		s.resultMu.Unlock()
		log.Printf("%s: monitor replaced or removed during its check, result dropped: %s", m.Name(), result.Value)
		return
	}
	if reg != nil && !reg.current(seq) {
		s.resultMu.Unlock()
		log.Printf("%s: a newer check has started, late result dropped: %s", m.Name(), result.Value)
		return
	}
	prev, ok := s.result.Load(m.Name()) // get previous result
	s.result.Store(m.Name(), result)

	// Determine if this is a failure (non-green status)
	isFailure := result.Status != RAGGreen

	// Get or create atomic counter for this monitor
	counter, _ := s.failureCount.LoadOrStore(m.Name(), &atomic.Int64{})

	// Get the alert threshold for this monitor
	threshold := m.AlertThreshold()

	// Check current count before updating
	prevCount := counter.Load()

	var currentCount int64
	if isFailure {
		// Atomically increment failure count
		currentCount = counter.Add(1)
	} else {
		// Reset failure count on success
		counter.Store(0)
		currentCount = 0
	}

	shouldAlert := false
	if s.push != nil {
		// Case 1: Recovery to Green. Alert if we had previously reached the alert threshold
		if ok && prev.Status != RAGGreen && result.Status == RAGGreen {
			if prevCount >= int64(threshold) {
				shouldAlert = true
			}
		}
		// Case 2: Failure threshold is met for the first time.
		if isFailure && currentCount == int64(threshold) {
			shouldAlert = true
		}
	}
	s.resultMu.Unlock()

	if shouldAlert {
		s.push(ctx, m, prev, result)
	}
}

// Size returns the number of monitors currently managed by the service.
func (s *Service) Size() int {
	return s.monitors.Size()
}

// Names returns the names of the monitors in the service.
func (s *Service) Names() []string {
	var names []string
	s.monitors.Range(func(name string, _ Monitor) bool {
		names = append(names, name)
		return true
	})
	return names
}

// Get retrieves a monitor by its name. Returns nil if the monitor is not found.
func (s *Service) Get(name string) Monitor {
	m, _ := s.monitors.Load(name)
	return m
}

// GetFailureCount retrieves the consecutive failure count for a monitor by its name.
func (s *Service) GetFailureCount(name string) int {
	counter, ok := s.failureCount.Load(name)
	if !ok {
		return 0
	}
	return int(counter.Load())
}

// Save persists the current monitor configuration to the provided config struct.
// It clears disk and healthcheck entries and saves all monitors' configs.
func (s *Service) Save(cfg *config.Config) error {
	// Remove all disks, healthchecks, ping, docker, and k8s monitors from config
	cfg.Monitoring.Disk = make(map[string]config.DiskConfig)
	cfg.Monitoring.Healthcheck = make(map[string]config.HealthcheckConfig)
	cfg.Monitoring.Ping = make(map[string]config.PingConfig)
	cfg.Monitoring.Docker = make(map[string]config.DockerConfig)
	cfg.Monitoring.K8sEvents = make(map[string]config.K8sEventsConfig)
	cfg.Monitoring.K8sNodes = make(map[string]config.K8sNodesConfig)
	cfg.Monitoring.K8sService = make(map[string]config.K8sServiceConfig)
	cfg.Monitoring.K8sCNPG = make(map[string]config.K8sCNPGConfig)

	// Save all the monitors
	s.monitors.Range(func(key string, m Monitor) bool {
		m.Save(cfg)
		return true
	})
	cfg.Monitoring.Interval = int(s.period.Load() / time.Second)

	// Apply maintenance windows from the service's maintenance map back to the saved config.
	s.maintenance.Range(func(monitorName string, mc *config.MaintenanceConfig) bool {
		if mc == nil {
			return true
		}
		applyMaintenanceToConfig(cfg, monitorName, *mc)
		return true
	})

	return nil
}

// applyMaintenanceToConfig sets the maintenance config on the appropriate config entry
// by parsing the monitor name prefix (e.g., "disk_root" → cfg.Monitoring.Disk["root"]).
func applyMaintenanceToConfig(cfg *config.Config, monitorName string, mc config.MaintenanceConfig) {
	switch {
	case monitorName == "system_cpu":
		cfg.Monitoring.System.CPU.Maintenance = mc
	case monitorName == "system_mem":
		cfg.Monitoring.System.Memory.Maintenance = mc
	default:
		// Monitor names follow the pattern "group_name", e.g. "disk_root", "health_local"
		if name, ok := strings.CutPrefix(monitorName, "disk_"); ok {
			if d, found := cfg.Monitoring.Disk[name]; found {
				d.Maintenance = mc
				cfg.Monitoring.Disk[name] = d
			}
		} else if name, ok := strings.CutPrefix(monitorName, "health_"); ok {
			if h, found := cfg.Monitoring.Healthcheck[name]; found {
				h.Maintenance = mc
				cfg.Monitoring.Healthcheck[name] = h
			}
		} else if name, ok := strings.CutPrefix(monitorName, "ping_"); ok {
			if p, found := cfg.Monitoring.Ping[name]; found {
				p.Maintenance = mc
				cfg.Monitoring.Ping[name] = p
			}
		} else if name, ok := strings.CutPrefix(monitorName, "docker_"); ok {
			if d, found := cfg.Monitoring.Docker[name]; found {
				d.Maintenance = mc
				cfg.Monitoring.Docker[name] = d
			}
		}
	}
}
