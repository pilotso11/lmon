package config

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"

	"github.com/robfig/cron/v3"
	"github.com/spf13/viper"

	"lmon/objstore"
)

// Mode represents the operating mode of the lmon instance.
type Mode string

const (
	ModeNode       Mode = "node"
	ModeAggregator Mode = "aggregator"
)

// ResolveMode reads the LMON_MODE environment variable and returns the operating mode.
// Defaults to ModeNode if not set or unrecognized.
func ResolveMode() Mode {
	m := os.Getenv("LMON_MODE")
	switch Mode(m) {
	case ModeAggregator:
		return ModeAggregator
	default:
		return ModeNode
	}
}

// Config represents the application configuration
type Config struct {
	Web        WebConfig
	Monitoring MonitoringConfig
	Webhook    WebhookConfig
	Kubernetes KubernetesConfig
	Aggregator AggregatorConfig
	Database   DatabaseConfig
}

// Clone returns a copy that shares no maps or slices with c.
func (c *Config) Clone() *Config {
	out := *c
	m := &out.Monitoring
	m.Disk = maps.Clone(c.Monitoring.Disk)
	m.Healthcheck = maps.Clone(c.Monitoring.Healthcheck)
	m.Ping = maps.Clone(c.Monitoring.Ping)
	m.Docker = maps.Clone(c.Monitoring.Docker)
	m.K8sEvents = maps.Clone(c.Monitoring.K8sEvents)
	m.K8sNodes = maps.Clone(c.Monitoring.K8sNodes)
	m.K8sService = maps.Clone(c.Monitoring.K8sService)
	m.K8sCNPG = maps.Clone(c.Monitoring.K8sCNPG)
	m.AllowedRestartContainers = slices.Clone(c.Monitoring.AllowedRestartContainers)
	return &out
}

func SanitiseName(name string) (string, bool) {
	if strings.Contains(name, ".") {
		return strings.ReplaceAll(name, ".", "_"), true
	}
	if strings.TrimSpace(name) == "" {
		return "unknown", true
	}
	return name, false
}

// WebConfig represents the web server configuration
type WebConfig struct {
	Host string
	Port int
}

// MonitoringConfig represents the monitoring configuration
type MonitoringConfig struct {
	Interval                 int
	Disk                     map[string]DiskConfig
	System                   SystemConfig
	Healthcheck              map[string]HealthcheckConfig
	Ping                     map[string]PingConfig
	Docker                   map[string]DockerConfig
	K8sEvents                map[string]K8sEventsConfig  `mapstructure:"k8sevents"`
	K8sNodes                 map[string]K8sNodesConfig   `mapstructure:"k8snodes"`
	K8sService               map[string]K8sServiceConfig `mapstructure:"k8sservice"`
	K8sCNPG                  map[string]K8sCNPGConfig    `mapstructure:"k8scnpg"`
	AllowedRestartContainers []string                    // Global whitelist of container names/IDs allowed for restart operations
}

// DiskConfig represents disk monitoring configuration.
type DiskConfig struct {
	Threshold      int
	Icon           string
	Path           string
	AlertThreshold int               // Number of consecutive failures before triggering alert (default: 1)
	Maintenance    MaintenanceConfig // Optional scheduled maintenance window
}

// SystemItem represents system monitoring configuration.
type SystemItem struct {
	Threshold      int
	Icon           string
	AlertThreshold int               // Number of consecutive failures before triggering alert (default: 1)
	Maintenance    MaintenanceConfig // Optional scheduled maintenance window
}

// SystemConfig represents system monitoring configuration.
type SystemConfig struct {
	CPU    SystemItem
	Memory SystemItem
	Title  string
}

// HealthcheckConfig represents health check monitoring configuration
type HealthcheckConfig struct {
	URL               string
	Timeout           int
	RespCode          int
	Icon              string
	RestartContainers string            `json:"restart_containers,omitempty"` // Optional: comma-separated list of containers to restart
	AlertThreshold    int               // Number of consecutive failures before triggering alert (default: 1)
	Maintenance       MaintenanceConfig // Optional scheduled maintenance window
}

// PingConfig represents ping monitor configuration
type PingConfig struct {
	Address        string
	Timeout        int
	Icon           string
	AmberThreshold int               // Response time in ms for amber status (required)
	AlertThreshold int               // Number of consecutive failures before triggering alert (default: 1)
	Maintenance    MaintenanceConfig // Optional scheduled maintenance window
}

// DockerConfig represents Docker container monitoring configuration
type DockerConfig struct {
	Containers     string // Space or comma-separated list of container names/IDs
	Threshold      int    // Max restart count threshold before alerting
	Icon           string
	AlertThreshold int               // Number of consecutive failures before triggering alert (default: 1)
	Maintenance    MaintenanceConfig // Optional scheduled maintenance window
}

// MaintenanceConfig represents an optional scheduled maintenance window for a monitor.
// When configured, monitoring is paused for the specified duration at each cron trigger.
type MaintenanceConfig struct {
	Cron     string // Cron expression (5-field), e.g. "0 */4 * * *"
	Duration int    // Duration in seconds to pause monitoring
}

// MaintenancePtr returns a pointer to mc if a cron expression is configured, or nil otherwise.
// This is a convenience for call sites that need to distinguish "no maintenance" from "has maintenance".
func MaintenancePtr(mc MaintenanceConfig) *MaintenanceConfig {
	if mc.Cron == "" {
		return nil
	}
	return &mc
}

// ValidateMaintenanceConfig validates a MaintenanceConfig. Returns nil if the config
// is empty (no maintenance window) or valid. Returns an error if the cron expression
// is invalid or the duration is not positive.
func ValidateMaintenanceConfig(mc MaintenanceConfig) error {
	if mc.Cron == "" {
		return nil
	}
	parser := cron.NewParser(cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow)
	if _, err := parser.Parse(mc.Cron); err != nil {
		return fmt.Errorf("invalid maintenance cron expression %q: %w", mc.Cron, err)
	}
	if mc.Duration <= 0 {
		return fmt.Errorf("maintenance duration must be > 0 when cron is set")
	}
	return nil
}

// WebhookConfig represents webhook notification configuration
type WebhookConfig struct {
	Enabled bool
	URL     string
}

// KubernetesConfig represents Kubernetes integration configuration
type KubernetesConfig struct {
	Enabled    bool
	InCluster  bool `mapstructure:"in_cluster"`
	Kubeconfig string
	Namespace  string
}

// AggregatorConfig represents aggregator mode configuration
type AggregatorConfig struct {
	NodeLabel       string `mapstructure:"node_label"`
	NodePort        int    `mapstructure:"node_port"`
	NodeMetricsPath string `mapstructure:"node_metrics_path"`
	ScrapeInterval  int    `mapstructure:"scrape_interval"`
}

// DatabaseConfig represents optional PostgreSQL metrics recording configuration
type DatabaseConfig struct {
	URL             string
	RetentionDays   int `mapstructure:"retention_days"`
	BatchSize       int `mapstructure:"batch_size"`
	WriteInterval   int `mapstructure:"write_interval"`   // seconds between DB writes, 0 = every check
	PruneInterval   int `mapstructure:"prune_interval"`   // minutes between prune runs, default 60
	CompactAfter    int `mapstructure:"compact_after"`    // minutes of full-res data to keep (default: 180 = 3h)
	CompactInterval int `mapstructure:"compact_interval"` // target bucket size in minutes for compaction (default: 15)
}

// K8sEventsConfig represents Kubernetes events monitoring configuration
type K8sEventsConfig struct {
	Namespaces     string
	Threshold      int
	Window         int
	Icon           string
	AlertThreshold int
}

// K8sNodesConfig represents Kubernetes nodes monitoring configuration
type K8sNodesConfig struct {
	Icon           string
	AlertThreshold int
}

// K8sServiceConfig represents Kubernetes service pod health monitoring configuration
type K8sServiceConfig struct {
	Namespace      string
	Service        string
	HealthPath     string `mapstructure:"health_path"`
	Port           int
	Threshold      int // % healthy pods for green
	Timeout        int
	Icon           string
	AlertThreshold int
}

// K8sCNPGConfig represents CloudNativePG cluster monitoring configuration
// The json tags match the YAML keys so the API accepts the documented names.
type K8sCNPGConfig struct {
	Namespaces     string `json:"namespaces"`                                   // Comma-separated; empty means all namespaces
	MaxBackupAge   int    `json:"max_backup_age" mapstructure:"max_backup_age"` // Hours; 0 uses the default (36), negative disables the check
	Icon           string `json:"icon"`
	AlertThreshold int    `json:"alertthreshold"`
}

type Loader struct {
	v       *viper.Viper
	paths   []string
	name    string
	cfgType string

	// store keeps the config in an object store; nil means the config file
	// is the only copy.
	store objstore.Backend
	// omit lists secret keys the Save in progress leaves out of the store.
	omit []string

	mu sync.Mutex // guards the fields below, read by the refresh loop
	// fromUI holds secret values set in the UI by the change in progress.
	// Save writes them even when they equal this node's local file value.
	// The web layer clears them when the change ends, saved or not.
	fromUI  map[string]string
	version string
	stored  []byte // the object as last loaded or saved; Save keeps its URLs
	loaded  bool
	// seed is the local config, without secrets, that this node loaded
	// because the store had none. Seed writes it once the caller has applied
	// it, so a config this node can't run never reaches the store.
	seed []byte
	// unusable means the store holds a config this node could not use, so it
	// runs on the local file. version is that config's ETag: changes may
	// replace it, and Changed reports a change only when the ETag moves.
	unusable bool
}

var (
	ErrConflict  = objstore.ErrConflict
	ErrNotLoaded = objstore.ErrNotLoaded
	// ErrStoredMissing means the stored config was deleted while lmon ran.
	// There is nothing to apply: keep the running config. The next Save
	// creates the object again.
	ErrStoredMissing = errors.New("the stored config is missing")
)

// SetStore keeps the config in an object store. The local config file only
// seeds the store when the object does not exist yet.
func (l *Loader) SetStore(b objstore.Backend) { l.store = b }

// NewLoader creates a new Loader instance.
// If cfgFilename is empty, it defaults to "config.yaml".
// If cfgFilename is not empty, it will be used as the config file name.
// If paths is nil or empty, it defaults to the current directory.
// Passed in values can be overridden by environment variables LMON_CONFIG_PATH and LMON_CONFIG_FILE.
// If LMON_CONFIG_FILE contains a path and config file, the path will be used as the config file path.
func NewLoader(cfgFilename string, paths []string) *Loader {
	envPath := os.Getenv("LMON_CONFIG_PATH")
	envName := os.Getenv("LMON_CONFIG_FILE")

	// If envName is not empty, use it as the config file cfgFilename
	if envName != "" {
		cfgFilename = envName
	}

	// Default config file cfgFilename
	if cfgFilename == "" {
		cfgFilename = "config.yaml"
	}

	// If envPath is not empty, use it as our only path.
	if envPath != "" {
		paths = []string{envPath}
	}

	// does envName have a path and config file? If so, extract them.
	if strings.Contains(cfgFilename, string(os.PathSeparator)) {
		p := filepath.Dir(cfgFilename)
		cfgFilename = filepath.Base(cfgFilename)
		if len(p) > 0 {
			paths = []string{p}
		}
	}

	// If paths is nil or empty, set it to the current directory
	if len(paths) == 0 {
		paths = []string{"."}
	}

	parts := strings.Split(cfgFilename, ".")
	cfgType := "yaml"
	if len(parts) > 1 {
		cfgType = parts[len(parts)-1]
		cfgFilename = strings.Join(parts[:len(parts)-1], ".")
	}

	return &Loader{
		v:       viper.New(),
		paths:   paths,
		name:    cfgFilename,
		cfgType: cfgType,
	}
}

func (l *Loader) init() {
	l.initWithoutEnv()
	l.bindEnv()
}

// initWithoutEnv sets up config paths and defaults.
func (l *Loader) initWithoutEnv() {
	// Set up Viper

	l.v.SetConfigType(l.cfgType)
	l.v.SetConfigName(l.name)

	// Add config paths
	for _, path := range l.paths {
		l.v.AddConfigPath(path)
	}

	// Set defualts
	l.setDefaults()
}

// bindEnv makes LMON_* environment variables override config values.
func (l *Loader) bindEnv() {
	l.v.SetEnvPrefix("LMON")
	l.v.SetEnvKeyReplacer(strings.NewReplacer(".", "_"))
	l.v.AutomaticEnv()
	// AutomaticEnv only applies to keys viper already knows, so these sections
	// would ignore env vars when the file does not have them. Bind each key
	// instead of setting defaults, so saved files stay clean.
	bindEnvKeys(l.v, "kubernetes", KubernetesConfig{})
	bindEnvKeys(l.v, "aggregator", AggregatorConfig{})
	bindEnvKeys(l.v, "database", DatabaseConfig{})
}

// bindEnvKeys binds an env var for every field of section, using the same
// key names that Unmarshal uses.
func bindEnvKeys(v *viper.Viper, section string, fields any) {
	t := reflect.TypeOf(fields)
	for i := range t.NumField() {
		key := t.Field(i).Tag.Get("mapstructure")
		if key == "" {
			key = strings.ToLower(t.Field(i).Name)
		}
		_ = v.BindEnv(section + "." + key) // only fails when no key is given
	}
}

// Load loads the configuration from file (or the store) and environment
// variables. If the store can't be read, Load uses the local file and Ready
// reports ErrNotLoaded until Reload succeeds.
func (l *Loader) Load() (*Config, error) {
	if l.store != nil {
		cfg, err := l.Reload(context.Background())
		if err == nil {
			return cfg, nil
		}
		var bad *BadStoredError
		if errors.As(err, &bad) {
			return l.useLocalFile(bad.Version, err)
		}
		log.Printf("config: state store unavailable, using the local config file; changes are refused until it loads: %v", err)
		l.setState(nil, "", false)
	}
	return l.readLocal()
}

// UsesStore reports whether the config is kept in an object store.
func (l *Loader) UsesStore() bool { return l.store != nil }

// UseLocalFile switches to the local config file because the stored config,
// which this loader read, could not be applied. As when it can't be read,
// the next Save replaces it, and a refresh tries the store again once its
// version changes.
func (l *Loader) UseLocalFile(reason error) (*Config, error) {
	if l.store == nil {
		return nil, errors.New("config: no state store")
	}
	if l.Ready() != nil {
		// Load already fell back because the store was unreachable: nothing
		// was read, so nothing can be marked unusable.
		return nil, errors.New("config: the stored config was never read")
	}
	return l.useLocalFile(l.Version(), reason)
}

func (l *Loader) useLocalFile(version string, reason error) (*Config, error) {
	log.Printf("config: the stored config can't be used (%v); using the local config file; the next change replaces the stored config", reason)
	l.v = viper.New()
	cfg, err := l.readLocal()
	if err != nil {
		return nil, err
	}
	// Nothing usable is stored, so Save has no stored URLs to keep. The local
	// file's must not stand in for them: they would be written to the store.
	l.mu.Lock()
	l.stored, l.version, l.loaded, l.unusable, l.seed = []byte{}, version, true, true, nil
	l.mu.Unlock()
	return cfg, nil
}

// readLocal reads the local config file into l.v and decodes it.
func (l *Loader) readLocal() (*Config, error) {
	l.init()

	// Try to read config file
	if err := l.v.ReadInConfig(); err != nil {
		// It's okay if config file doesn't exist, we'll use defaults and env vars
		var configFileNotFoundError viper.ConfigFileNotFoundError
		if !errors.As(err, &configFileNotFoundError) {
			return nil, fmt.Errorf("error reading config file: %w", err)
		}
	}
	return l.decode()
}

// Reload reads the config from the store. Unlike Load it never falls back to
// the local file: on error the loader is left as it was. Without a store it
// is Load.
func (l *Loader) Reload(ctx context.Context) (*Config, error) {
	if l.store == nil {
		return l.Load()
	}
	data, version, seeding, err := l.fetch(ctx)
	if err != nil {
		return nil, err
	}
	old := l.v
	l.v = viper.New()
	l.init()
	if err := l.v.ReadConfig(bytes.NewReader(data)); err != nil {
		l.v = old
		return nil, &BadStoredError{Version: version, Err: fmt.Errorf("error reading stored config: %w", err)}
	}
	cfg, err := l.decode()
	if err != nil {
		l.v = old
		return nil, &BadStoredError{Version: version, Err: err}
	}
	l.useLocalSecrets(cfg)
	l.setState(data, version, true)
	if seeding {
		l.mu.Lock()
		l.seed = data
		l.mu.Unlock()
	}
	return cfg, nil
}

// Seed writes the seed from Load to the store, now that the caller runs on
// it. If another instance seeded first, Seed returns that config for the
// caller to apply. With nothing to seed it returns nil, nil.
func (l *Loader) Seed(ctx context.Context) (*Config, error) {
	l.mu.Lock()
	seed := l.seed
	l.mu.Unlock()
	if seed == nil {
		return nil, nil
	}
	version, err := l.store.Save(ctx, seed, "")
	if errors.Is(err, objstore.ErrConflict) {
		l.mu.Lock()
		l.seed = nil
		l.mu.Unlock()
		return l.Reload(ctx)
	}
	if err != nil {
		return nil, fmt.Errorf("seed the state store: %w", err)
	}
	l.setState(seed, version, true)
	log.Printf("config: seeded the state store from the local config file")
	return nil, nil
}

// defaultWebhookURL is used when no webhook URL is configured.
const defaultWebhookURL = "http://localhost:8080/testhook"

// secretKeys may hold credentials. Values for them from the environment or
// the local config file stay on this node: they are not seeded or saved to
// the store.
var secretKeys = []struct{ key, env string }{
	{"webhook.url", "LMON_WEBHOOK_URL"},
	{"database.url", "LMON_DATABASE_URL"},
}

// stripSecrets returns a seed without the secret keys.
func (l *Loader) stripSecrets(seed []byte) ([]byte, error) {
	if len(bytes.TrimSpace(seed)) == 0 {
		return seed, nil
	}
	v := viper.New()
	v.SetConfigType(l.cfgType)
	if err := v.ReadConfig(bytes.NewReader(seed)); err != nil {
		return nil, fmt.Errorf("error reading config file: %w", err)
	}
	keys := make([]string, len(secretKeys))
	for i, sk := range secretKeys {
		keys[i] = sk.key
	}
	return l.renderWithout(v, keys)
}

// renderWithout renders v's settings without keys. Removing them from the
// settings is the only way to leave a key out: viper also writes defaults.
func (l *Loader) renderWithout(v *viper.Viper, keys []string) ([]byte, error) {
	settings := v.AllSettings()
	for _, key := range keys {
		section, field, _ := strings.Cut(key, ".")
		if m, ok := settings[section].(map[string]any); ok {
			delete(m, field)
		}
	}
	out := viper.New()
	out.SetConfigType(l.cfgType)
	if err := out.MergeConfigMap(settings); err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	if err := out.WriteConfigTo(&buf); err != nil {
		return nil, fmt.Errorf("error writing config: %w", err)
	}
	return buf.Bytes(), nil
}

// useLocalSecrets gives secret keys this node's own value when the stored
// config has none, so the URLs that were not seeded keep working. The
// environment already overrides through viper.
func (l *Loader) useLocalSecrets(cfg *Config) {
	for _, sk := range secretKeys {
		if os.Getenv(sk.env) != "" || l.v.GetString(sk.key) != "" && l.v.InConfig(sk.key) {
			continue
		}
		local := l.localValue(sk.key)
		if local == "" {
			continue
		}
		switch sk.key {
		case "webhook.url":
			cfg.Webhook.URL = local
		case "database.url":
			cfg.Database.URL = local
		}
	}
}

// localValue returns key from the local config file, or "" if it has none or
// can't be read.
func (l *Loader) localValue(key string) string {
	v := l.fileViper()
	if v.ReadInConfig() != nil {
		return ""
	}
	return v.GetString(key)
}

// SetFromUI records that value for a secret key was set in the UI, so the
// Saves of the change in progress write it as set. A value from the
// environment, or the default webhook URL, is still never written.
func (l *Loader) SetFromUI(key, value string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.fromUI == nil {
		l.fromUI = map[string]string{}
	}
	l.fromUI[key] = value
}

// ClearFromUI ends the change in progress: later Saves treat its values by
// the usual rules.
func (l *Loader) ClearFromUI() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.fromUI = nil
}

// storedSecret decides what the store gets for a secret key. A value this
// node has from the environment, or the default webhook URL, is never
// written: the store keeps its own value (stored) instead. A value from the
// local file is not written either, unless the change in progress set it in
// the UI (SetFromUI). Any other running value is written. "" means leave the
// key out.
func (l *Loader) storedSecret(key, running, stored string) string {
	local := ""
	for _, sk := range secretKeys {
		if sk.key == key {
			local = os.Getenv(sk.env)
		}
	}
	if local != "" && running == local {
		return stored
	}
	if key == "webhook.url" && running == defaultWebhookURL {
		return stored // a default nobody set would override other nodes' URLs
	}
	l.mu.Lock()
	ui, fromUI := l.fromUI[key]
	l.mu.Unlock()
	if fromUI && ui == running {
		return running // set in the UI: write it even if the local file has it
	}
	if local == "" {
		if file := l.localValue(key); file != "" && running == file {
			return stored
		}
	}
	return running
}

// fetch gets the stored config. When the object is missing at the first
// load it returns the local config file without secrets and seeding true:
// Seed writes it once the caller has applied it. With no local file there is
// nothing worth sharing, so fetch returns an empty config and version "":
// the first Save creates the object. A missing object after a load is
// ErrStoredMissing.
func (l *Loader) fetch(ctx context.Context) (data []byte, version string, seeding bool, err error) {
	data, version, err = l.store.Load(ctx)
	if !errors.Is(err, objstore.ErrNotFound) {
		return data, version, false, err
	}
	l.mu.Lock()
	loaded := l.loaded
	if loaded {
		// Deleted while running: the local file is older than what this
		// node runs on, and the last stored copy may be nothing at all (after
		// a fallback), so apply neither. The next Save creates the object.
		l.version, l.unusable = "", false
	}
	l.mu.Unlock()
	if loaded {
		log.Printf("config: the stored config is missing; keeping the running config, the next change recreates it")
		return nil, "", false, ErrStoredMissing
	}
	seed, err := l.localFile()
	if err != nil {
		return nil, "", false, err
	}
	if seed == nil {
		return []byte{}, "", false, nil
	}
	if seed, err = l.stripSecrets(seed); err != nil {
		return nil, "", false, err
	}
	return seed, "", true, nil
}

// localFile returns the local config file, or nil when there is none. A file
// viper can't parse is an error, so it never seeds the store.
func (l *Loader) localFile() ([]byte, error) {
	v := l.fileViper()
	if err := v.ReadInConfig(); err != nil {
		var notFound viper.ConfigFileNotFoundError
		if errors.As(err, &notFound) {
			return nil, nil
		}
		return nil, fmt.Errorf("error reading config file: %w", err)
	}
	data, err := os.ReadFile(v.ConfigFileUsed())
	if data == nil && err == nil {
		data = []byte{} // an empty file still seeds
	}
	return data, err
}

// fileViper is a viper for the local config file only: no env, no defaults.
func (l *Loader) fileViper() *viper.Viper {
	v := viper.New()
	v.SetConfigType(l.cfgType)
	v.SetConfigName(l.name)
	for _, path := range l.paths {
		v.AddConfigPath(path)
	}
	return v
}

// Changed reports whether the stored config differs from the one loaded.
// Without a store it is always false.
func (l *Loader) Changed(ctx context.Context) (bool, error) {
	if l.store == nil {
		return false, nil
	}
	_, version, err := l.store.Load(ctx)
	missing := errors.Is(err, objstore.ErrNotFound)
	if err != nil && !missing {
		return false, err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if missing {
		// Still missing after a load that found nothing is not a change.
		return !l.loaded || l.version != "", nil
	}
	return !l.loaded || version != l.version, nil
}

// Ready returns ErrNotLoaded while the store has not been read, so a change
// can be refused before it is applied.
func (l *Loader) Ready() error {
	if l.store == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.loaded {
		return ErrNotLoaded
	}
	return nil
}

// BadStoredError means the stored config was read but can't be used.
// Version is its ETag, so a caller can replace it with UseVersion and Save.
type BadStoredError struct {
	Version string
	Err     error
}

func (e *BadStoredError) Error() string { return e.Err.Error() }
func (e *BadStoredError) Unwrap() error { return e.Err }

// Version returns the version of the stored config the loader last read or wrote.
func (l *Loader) Version() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.version
}

// Unusable reports whether the loader runs on the local file because the
// stored config could not be used.
func (l *Loader) Unusable() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.unusable
}

// UseVersion makes the next Save replace the stored config at version, which
// came from a BadStoredError.
func (l *Loader) UseVersion(version string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.version = version
}

// State is what a loader knows about the stored config.
type State struct {
	data     []byte
	version  string
	loaded   bool
	unusable bool
	seed     []byte
}

// Snapshot returns the loader's state, for Restore.
func (l *Loader) Snapshot() State {
	l.mu.Lock()
	defer l.mu.Unlock()
	return State{data: l.stored, version: l.version, loaded: l.loaded, unusable: l.unusable, seed: l.seed}
}

// Restore puts back a state from Snapshot. A caller that reloaded a config it
// could not apply uses it, so Changed reports the change again next time.
func (l *Loader) Restore(st State) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.stored, l.version, l.loaded, l.unusable, l.seed = st.data, st.version, st.loaded, st.unusable, st.seed
}

// setState records a config read from or written to the store, or (with
// loaded false) that the store could not be read.
func (l *Loader) setState(data []byte, version string, loaded bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.stored, l.version, l.loaded, l.unusable, l.seed = data, version, loaded, false, nil
}

// decode unmarshals l.v and applies the defaults that are not viper defaults.
func (l *Loader) decode() (*Config, error) {
	config := Config{}

	// Unmarshal config
	if err := l.v.Unmarshal(&config); err != nil {
		return nil, fmt.Errorf("unable to decode config: %w", err)
	}

	if config.Monitoring.Disk == nil {
		config.Monitoring.Disk = make(map[string]DiskConfig)
	}
	if config.Monitoring.Healthcheck == nil {
		config.Monitoring.Healthcheck = make(map[string]HealthcheckConfig)
	}
	if config.Monitoring.Ping == nil {
		config.Monitoring.Ping = make(map[string]PingConfig)
	}
	if config.Monitoring.Docker == nil {
		config.Monitoring.Docker = make(map[string]DockerConfig)
	}
	if config.Monitoring.K8sEvents == nil {
		config.Monitoring.K8sEvents = make(map[string]K8sEventsConfig)
	}
	if config.Monitoring.K8sNodes == nil {
		config.Monitoring.K8sNodes = make(map[string]K8sNodesConfig)
	}
	if config.Monitoring.K8sService == nil {
		config.Monitoring.K8sService = make(map[string]K8sServiceConfig)
	}
	if config.Monitoring.K8sCNPG == nil {
		config.Monitoring.K8sCNPG = make(map[string]K8sCNPGConfig)
	}

	// Apply defaults for new config sections (not via viper to avoid polluting saved files)
	applyKubernetesDefaults(&config.Kubernetes, l.v)
	applyAggregatorDefaults(&config.Aggregator)
	applyDatabaseDefaults(&config.Database)

	return &config, nil
}

func applyKubernetesDefaults(cfg *KubernetesConfig, v *viper.Viper) {
	// InCluster defaults to true only when neither in_cluster nor kubeconfig was explicitly set
	if !v.IsSet("kubernetes.in_cluster") && cfg.Kubeconfig == "" {
		cfg.InCluster = true
	}
}

func applyAggregatorDefaults(cfg *AggregatorConfig) {
	// An empty selector would match every pod in the cluster; this one matches
	// the shipped DaemonSet.
	if cfg.NodeLabel == "" {
		cfg.NodeLabel = "app.kubernetes.io/name=lmon-node"
	}
	if cfg.NodePort == 0 {
		cfg.NodePort = 8080
	}
	if cfg.NodeMetricsPath == "" {
		cfg.NodeMetricsPath = "/metrics"
	}
	if cfg.ScrapeInterval <= 0 {
		cfg.ScrapeInterval = 30
	}
}

func applyDatabaseDefaults(cfg *DatabaseConfig) {
	if cfg.RetentionDays <= 0 {
		cfg.RetentionDays = 7
	}
	if cfg.BatchSize <= 0 {
		cfg.BatchSize = 1000
	}
	// WriteInterval 0 means "every check" - valid default; only fix negative
	if cfg.WriteInterval < 0 {
		cfg.WriteInterval = 0
	}
	if cfg.PruneInterval <= 0 {
		cfg.PruneInterval = 60
	}
	if cfg.CompactAfter <= 0 {
		cfg.CompactAfter = 180
	}
	if cfg.CompactInterval <= 0 {
		cfg.CompactInterval = 15
	}
}

func (l *Loader) setDefaults() {
	l.v.SetDefault("web.host", "0.0.0.0")
	l.v.SetDefault("web.port", 8080)
	l.v.SetDefault("monitoring.interval", 60)

	l.v.SetDefault("monitoring.system.cpu.threshold", 90)
	l.v.SetDefault("monitoring.system.memory.threshold", 90)
	l.v.SetDefault("monitoring.system.cpu.icon", "cpu")
	l.v.SetDefault("monitoring.system.memory.icon", "speedometer")
	l.v.SetDefault("monitoring.system.title", "LMON Dashboard")

	l.v.SetDefault("webhook.enabled", true)
	l.v.SetDefault("webhook.url", defaultWebhookURL)
}

// Save saves the configuration to a file
func (l *Loader) Save(config *Config) error {
	if err := l.Ready(); err != nil {
		return err
	}
	l.omit = nil
	// Write from a fresh viper without env bindings: viper writes bound env
	// values into the file, and LMON_DATABASE_URL and LMON_WEBHOOK_URL hold secrets.
	fileWebhookURL, err := l.fileValue("webhook.url")
	if err != nil {
		return err
	}
	fileDatabaseURL, err := l.fileValue("database.url")
	if err != nil {
		return err
	}
	l.v = viper.New()
	l.initWithoutEnv()
	defer l.bindEnv()

	l.v.Set("web.host", config.Web.Host)
	l.v.Set("web.port", config.Web.Port)
	l.v.Set("monitoring.interval", config.Monitoring.Interval)

	l.v.Set("monitoring.system.cpu.threshold", config.Monitoring.System.CPU.Threshold)
	l.v.Set("monitoring.system.memory.threshold", config.Monitoring.System.Memory.Threshold)
	l.v.Set("monitoring.system.cpu.icon", config.Monitoring.System.CPU.Icon)
	l.v.Set("monitoring.system.memory.icon", config.Monitoring.System.Memory.Icon)
	l.v.Set("monitoring.system.title", config.Monitoring.System.Title)
	// Always save alertthreshold, defaulting to 1 if not set
	cpuAlert := config.Monitoring.System.CPU.AlertThreshold
	if cpuAlert <= 0 {
		cpuAlert = 1
	}
	l.v.Set("monitoring.system.cpu.alertthreshold", cpuAlert)
	memAlert := config.Monitoring.System.Memory.AlertThreshold
	if memAlert <= 0 {
		memAlert = 1
	}
	l.v.Set("monitoring.system.memory.alertthreshold", memAlert)
	l.saveMaintenance("monitoring.system.cpu", config.Monitoring.System.CPU.Maintenance)
	l.saveMaintenance("monitoring.system.memory", config.Monitoring.System.Memory.Maintenance)

	// Save the global allowed restart containers list
	if len(config.Monitoring.AllowedRestartContainers) > 0 {
		l.v.Set("monitoring.allowedrestartcontainers", config.Monitoring.AllowedRestartContainers)
	}

	l.saveWebhook(config.Webhook, fileWebhookURL)

	l.saveHostMonitors(config.Monitoring)

	l.saveClusterSettings(config, fileDatabaseURL)

	if l.store != nil {
		return l.saveToStore()
	}

	// overwrite the config file or create it if it doesn't exist
	err = l.v.WriteConfig()
	var configFileNotFoundError viper.ConfigFileNotFoundError
	ok := errors.As(err, &configFileNotFoundError)
	if err != nil && ok {
		err = l.v.SafeWriteConfig()
	}
	if err != nil {
		return fmt.Errorf("error saving config: %w", err)
	}
	return nil
}

// saveToStore writes l.v to the store if no one changed it since it was loaded.
func (l *Loader) saveToStore() error {
	data, err := l.renderWithout(l.v, l.omit)
	if err != nil {
		return fmt.Errorf("error saving config: %w", err)
	}
	l.mu.Lock()
	version := l.version
	l.mu.Unlock()
	newVersion, err := l.store.Save(context.Background(), data, version)
	if err != nil {
		return fmt.Errorf("error saving config: %w", err)
	}
	l.setState(data, newVersion, true)
	return nil
}

// saveMaintenance persists maintenance window config under the given prefix key.
// It only writes when a cron expression is configured.
func (l *Loader) saveMaintenance(prefix string, mc MaintenanceConfig) {
	if mc.Cron != "" {
		l.v.Set(prefix+".maintenance.cron", mc.Cron)
		l.v.Set(prefix+".maintenance.duration", mc.Duration)
	}
}

func (l *Loader) FilePath() string {
	return l.v.ConfigFileUsed()
}

// saveK8sMonitors writes the Kubernetes monitor sections into viper.
func (l *Loader) saveK8sMonitors(config *Config) {
	for name, k8sEvents := range config.Monitoring.K8sEvents {
		l.v.Set(fmt.Sprintf("monitoring.k8sevents.%s.namespaces", name), k8sEvents.Namespaces)
		l.v.Set(fmt.Sprintf("monitoring.k8sevents.%s.threshold", name), k8sEvents.Threshold)
		l.v.Set(fmt.Sprintf("monitoring.k8sevents.%s.window", name), k8sEvents.Window)
		l.v.Set(fmt.Sprintf("monitoring.k8sevents.%s.icon", name), k8sEvents.Icon)
		alertThreshold := k8sEvents.AlertThreshold
		if alertThreshold <= 0 {
			alertThreshold = 1
		}
		l.v.Set(fmt.Sprintf("monitoring.k8sevents.%s.alertthreshold", name), alertThreshold)
	}

	for name, k8sNodes := range config.Monitoring.K8sNodes {
		l.v.Set(fmt.Sprintf("monitoring.k8snodes.%s.icon", name), k8sNodes.Icon)
		alertThreshold := k8sNodes.AlertThreshold
		if alertThreshold <= 0 {
			alertThreshold = 1
		}
		l.v.Set(fmt.Sprintf("monitoring.k8snodes.%s.alertthreshold", name), alertThreshold)
	}

	for name, k8sSvc := range config.Monitoring.K8sService {
		l.v.Set(fmt.Sprintf("monitoring.k8sservice.%s.namespace", name), k8sSvc.Namespace)
		l.v.Set(fmt.Sprintf("monitoring.k8sservice.%s.service", name), k8sSvc.Service)
		l.v.Set(fmt.Sprintf("monitoring.k8sservice.%s.health_path", name), k8sSvc.HealthPath)
		l.v.Set(fmt.Sprintf("monitoring.k8sservice.%s.port", name), k8sSvc.Port)
		l.v.Set(fmt.Sprintf("monitoring.k8sservice.%s.threshold", name), k8sSvc.Threshold)
		l.v.Set(fmt.Sprintf("monitoring.k8sservice.%s.timeout", name), k8sSvc.Timeout)
		l.v.Set(fmt.Sprintf("monitoring.k8sservice.%s.icon", name), k8sSvc.Icon)
		alertThreshold := k8sSvc.AlertThreshold
		if alertThreshold <= 0 {
			alertThreshold = 1
		}
		l.v.Set(fmt.Sprintf("monitoring.k8sservice.%s.alertthreshold", name), alertThreshold)
	}

	for name, cnpg := range config.Monitoring.K8sCNPG {
		l.v.Set(fmt.Sprintf("monitoring.k8scnpg.%s.namespaces", name), cnpg.Namespaces)
		l.v.Set(fmt.Sprintf("monitoring.k8scnpg.%s.max_backup_age", name), cnpg.MaxBackupAge)
		l.v.Set(fmt.Sprintf("monitoring.k8scnpg.%s.icon", name), cnpg.Icon)
		alertThreshold := cnpg.AlertThreshold
		if alertThreshold <= 0 {
			alertThreshold = 1
		}
		l.v.Set(fmt.Sprintf("monitoring.k8scnpg.%s.alertthreshold", name), alertThreshold)
	}
}

// saveClusterSettings writes the Kubernetes, aggregator, database and k8s
// monitor sections into viper.
func (l *Loader) saveClusterSettings(config *Config, fileDatabaseURL string) {
	// Save Kubernetes config if enabled
	if config.Kubernetes.Enabled {
		l.v.Set("kubernetes.enabled", config.Kubernetes.Enabled)
		l.v.Set("kubernetes.in_cluster", config.Kubernetes.InCluster)
		if config.Kubernetes.Kubeconfig != "" {
			l.v.Set("kubernetes.kubeconfig", config.Kubernetes.Kubeconfig)
		}
		if config.Kubernetes.Namespace != "" {
			l.v.Set("kubernetes.namespace", config.Kubernetes.Namespace)
		}
	}

	// Save Aggregator config only when it differs from the defaults, so that
	// saved files are not filled with default values.
	var aggregatorDefaults AggregatorConfig
	applyAggregatorDefaults(&aggregatorDefaults)
	if config.Aggregator != aggregatorDefaults {
		l.v.Set("aggregator.node_label", config.Aggregator.NodeLabel)
		l.v.Set("aggregator.node_port", config.Aggregator.NodePort)
		l.v.Set("aggregator.node_metrics_path", config.Aggregator.NodeMetricsPath)
		l.v.Set("aggregator.scrape_interval", config.Aggregator.ScrapeInterval)
	}

	// Save Database config if URL is set
	if config.Database.URL != "" {
		// A URL from the environment can hold a password, so keep it out of the file.
		if l.store != nil {
			if url := l.storedSecret("database.url", config.Database.URL, fileDatabaseURL); url != "" {
				l.v.Set("database.url", url)
			} else {
				l.omit = append(l.omit, "database.url")
			}
		} else if os.Getenv("LMON_DATABASE_URL") == "" {
			l.v.Set("database.url", config.Database.URL)
		} else if fileDatabaseURL != "" {
			l.v.Set("database.url", fileDatabaseURL)
		}
		l.v.Set("database.retention_days", config.Database.RetentionDays)
		l.v.Set("database.batch_size", config.Database.BatchSize)
		l.v.Set("database.write_interval", config.Database.WriteInterval)
		l.v.Set("database.prune_interval", config.Database.PruneInterval)
		l.v.Set("database.compact_after", config.Database.CompactAfter)
		l.v.Set("database.compact_interval", config.Database.CompactInterval)
	}

	l.saveK8sMonitors(config)
}

// fileValue returns key as stored in the config file (or the stored object),
// ignoring env and defaults. A missing file gives "". Any other read error is
// returned so Save does not overwrite a file it could not read.
func (l *Loader) fileValue(key string) (string, error) {
	if l.store != nil {
		l.mu.Lock()
		data := l.stored
		l.mu.Unlock()
		v := viper.New()
		v.SetConfigType(l.cfgType)
		if err := v.ReadConfig(bytes.NewReader(data)); err != nil {
			return "", fmt.Errorf("read config before save: %w", err)
		}
		return v.GetString(key), nil
	}
	v := l.fileViper()
	if err := v.ReadInConfig(); err != nil {
		var notFound viper.ConfigFileNotFoundError
		if errors.As(err, &notFound) {
			return "", nil
		}
		return "", fmt.Errorf("read config before save: %w", err)
	}
	return v.GetString(key), nil
}

// saveWebhook writes the webhook section. A URL from LMON_WEBHOOK_URL is a
// credential, so the file keeps its own URL instead. With a store, see
// storedSecret.
func (l *Loader) saveWebhook(wh WebhookConfig, fileURL string) {
	l.v.Set("webhook.enabled", wh.Enabled)
	if l.store != nil {
		if url := l.storedSecret("webhook.url", wh.URL, fileURL); url != "" {
			l.v.Set("webhook.url", url)
		} else {
			l.omit = append(l.omit, "webhook.url")
		}
		return
	}
	// A webhook URL is a credential, so one from the environment stays out of the file.
	// Keep the file's own URL so the env value doesn't replace it with the default.
	if os.Getenv("LMON_WEBHOOK_URL") == "" {
		l.v.Set("webhook.url", wh.URL)
	} else {
		// Without this the default test URL would be written when the file has none.
		l.v.Set("webhook.url", fileURL)
	}
}

// saveHostMonitors writes the disk, healthcheck, ping and docker monitors.
func (l *Loader) saveHostMonitors(m MonitoringConfig) {
	for name, disk := range m.Disk {
		l.v.Set(fmt.Sprintf("monitoring.disk.%s.path", name), disk.Path)
		l.v.Set(fmt.Sprintf("monitoring.disk.%s.threshold", name), disk.Threshold)
		l.v.Set(fmt.Sprintf("monitoring.disk.%s.icon", name), disk.Icon)
		// Always save alertthreshold, defaulting to 1 if not set
		alertThreshold := disk.AlertThreshold
		if alertThreshold <= 0 {
			alertThreshold = 1
		}
		l.v.Set(fmt.Sprintf("monitoring.disk.%s.alertthreshold", name), alertThreshold)
		l.saveMaintenance(fmt.Sprintf("monitoring.disk.%s", name), disk.Maintenance)
	}

	for name, healthcheck := range m.Healthcheck {
		l.v.Set(fmt.Sprintf("monitoring.healthcheck.%s.url", name), healthcheck.URL)
		l.v.Set(fmt.Sprintf("monitoring.healthcheck.%s.timeout", name), healthcheck.Timeout)
		l.v.Set(fmt.Sprintf("monitoring.healthcheck.%s.respcode", name), healthcheck.RespCode)
		l.v.Set(fmt.Sprintf("monitoring.healthcheck.%s.icon", name), healthcheck.Icon)
		if healthcheck.RestartContainers != "" {
			l.v.Set(fmt.Sprintf("monitoring.healthcheck.%s.restartcontainers", name), healthcheck.RestartContainers)
		}
		// Always save alertthreshold, defaulting to 1 if not set
		alertThreshold := healthcheck.AlertThreshold
		if alertThreshold <= 0 {
			alertThreshold = 1
		}
		l.v.Set(fmt.Sprintf("monitoring.healthcheck.%s.alertthreshold", name), alertThreshold)
		l.saveMaintenance(fmt.Sprintf("monitoring.healthcheck.%s", name), healthcheck.Maintenance)
	}

	for name, ping := range m.Ping {
		l.v.Set(fmt.Sprintf("monitoring.ping.%s.address", name), ping.Address)
		l.v.Set(fmt.Sprintf("monitoring.ping.%s.timeout", name), ping.Timeout)
		l.v.Set(fmt.Sprintf("monitoring.ping.%s.icon", name), ping.Icon)
		l.v.Set(fmt.Sprintf("monitoring.ping.%s.amberthreshold", name), ping.AmberThreshold)
		// Always save alertthreshold, defaulting to 1 if not set
		alertThreshold := ping.AlertThreshold
		if alertThreshold <= 0 {
			alertThreshold = 1
		}
		l.v.Set(fmt.Sprintf("monitoring.ping.%s.alertthreshold", name), alertThreshold)
		l.saveMaintenance(fmt.Sprintf("monitoring.ping.%s", name), ping.Maintenance)
	}

	for name, docker := range m.Docker {
		l.v.Set(fmt.Sprintf("monitoring.docker.%s.containers", name), docker.Containers)
		l.v.Set(fmt.Sprintf("monitoring.docker.%s.threshold", name), docker.Threshold)
		l.v.Set(fmt.Sprintf("monitoring.docker.%s.icon", name), docker.Icon)
		// Always save alertthreshold, defaulting to 1 if not set
		alertThreshold := docker.AlertThreshold
		if alertThreshold <= 0 {
			alertThreshold = 1
		}
		l.v.Set(fmt.Sprintf("monitoring.docker.%s.alertthreshold", name), alertThreshold)
		l.saveMaintenance(fmt.Sprintf("monitoring.docker.%s", name), docker.Maintenance)
	}
}
