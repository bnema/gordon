// Package config implements the configuration management use case.
package config

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"bnema.dev/zerowrap"
	"github.com/fsnotify/fsnotify"
	"github.com/spf13/viper"

	"github.com/bnema/gordon/internal/boundaries/out"
	"github.com/bnema/gordon/internal/domain"
)

// Config holds the loaded configuration.
type Config struct {
	ServerPort            int
	RegistryPort          int
	RegistryDomain        string
	LegacyRegistryDomains []string
	DataDir               string
	NetworkIsolation      bool
	NetworkPrefix         string
	ExternalRoutes        map[string]string // domain -> "host:port"
	RegistryAuthEnabled   bool
	RegistryAuthUsername  string
	RegistryAuthPassword  string
	VolumeAutoCreate      bool
	VolumePrefix          string
	VolumePreserve        bool
}

// Service implements the ConfigService interface.
type Service struct {
	viper         *viper.Viper
	eventBus      out.EventPublisher
	config        Config
	mu            sync.RWMutex
	lastSaveTime  int64 // Unix nano timestamp of last save (to debounce file watcher)
	debounceDelay int64 // Debounce delay in nanoseconds (default 500ms)
}

// NewService creates a new config service.
func NewService(v *viper.Viper, eventBus out.EventPublisher) *Service {
	return &Service{
		viper:         v,
		eventBus:      eventBus,
		debounceDelay: int64(500 * time.Millisecond), // 500ms debounce for file watcher
	}
}

// Load loads the configuration from the configured source.
func (s *Service) Load(ctx context.Context) error {
	ctx = zerowrap.CtxWithFields(ctx, map[string]any{
		zerowrap.FieldLayer:   "usecase",
		zerowrap.FieldUseCase: "Load",
	})
	log := zerowrap.FromCtx(ctx)

	cfg, err := s.Decode(ctx, s.viper)
	if err != nil {
		return log.WrapErr(err, "failed to load external routes")
	}
	s.Publish(cfg)

	log.Info().
		Int("server_port", cfg.ServerPort).
		Int("registry_port", cfg.RegistryPort).
		Msg("configuration loaded")

	return nil
}

// Decode reads the installation values of v without publishing them, so that a
// caller can validate and apply them first.
func (s *Service) Decode(_ context.Context, v *viper.Viper) (Config, error) {
	cfg := loadConfigValues(v)
	externalRoutes, err := loadExternalRoutes(v.Get("external_routes"))
	if err != nil {
		return Config{}, err
	}
	cfg.ExternalRoutes = externalRoutes
	return cfg, nil
}

// Publish makes cfg, as returned by Decode, the values every reader sees.
func (s *Service) Publish(cfg Config) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.config = cfg
}

// Reload re-reads the configuration file from disk and loads it into memory.
// This should be used when you want to pick up external changes to the config file.
// It differs from Load() which only loads from cached viper values.
func (s *Service) Reload(ctx context.Context) error {
	ctx = zerowrap.CtxWithFields(ctx, map[string]any{
		zerowrap.FieldLayer:   "usecase",
		zerowrap.FieldUseCase: "Reload",
	})
	log := zerowrap.FromCtx(ctx)

	// Re-read the config file from disk
	if err := s.viper.ReadInConfig(); err != nil {
		return log.WrapErr(err, "failed to read config file")
	}

	// Load the values into memory
	return s.Load(ctx)
}

// loadConfigValues loads installation config values from viper.
// Retired application keys (routes, attachments, network_groups, auto,
// preview) are NOT loaded here: presence fails startup/reload closed
// with a config-retired diagnostic before any mutation.
func loadConfigValues(v *viper.Viper) Config {
	// RegistryDomain identifies the registry in image references. It may be a
	// DNS name or an IP address (with an optional port). Fall back to the
	// Gordon domain only for installations that share one public endpoint.
	registryDomain := v.GetString("server.registry_domain")
	if registryDomain == "" {
		registryDomain = v.GetString("server.gordon_domain")
	}

	legacyRegistryDomains := append([]string{}, v.GetStringSlice("server.legacy_registry_domains")...)

	return Config{
		ServerPort:            v.GetInt("server.port"),
		RegistryPort:          v.GetInt("server.registry_port"),
		RegistryDomain:        registryDomain,
		LegacyRegistryDomains: legacyRegistryDomains,
		DataDir:               v.GetString("server.data_dir"),
		NetworkIsolation:      v.GetBool("network_isolation.enabled"),
		NetworkPrefix:         v.GetString("network_isolation.network_prefix"),
		VolumeAutoCreate:      v.GetBool("volumes.auto_create"),
		VolumePrefix:          v.GetString("volumes.prefix"),
		VolumePreserve:        v.GetBool("volumes.preserve"),
		ExternalRoutes:        make(map[string]string),
	}
}

// loadStringMap loads a map[string]string from a viper value.
func loadStringMap(raw any) map[string]string {
	result := make(map[string]string)
	if raw == nil {
		return result
	}
	m, ok := raw.(map[string]any)
	if !ok {
		return result
	}
	for k, v := range m {
		if vs, ok := v.(string); ok {
			result[k] = vs
		}
	}
	return result
}

// loadExternalRoutes loads and canonicalizes external route mappings.
func loadExternalRoutes(raw any) (map[string]string, error) {
	result := make(map[string]string)
	if raw == nil {
		return result, nil
	}
	m, ok := raw.(map[string]any)
	if !ok {
		return result, nil
	}
	for k, v := range m {
		vs, ok := v.(string)
		if !ok {
			continue
		}
		canonicalKey, ok := domain.CanonicalRouteDomain(k)
		if !ok {
			return nil, fmt.Errorf("invalid external route key %q: %w", k, domain.ErrRouteDomainInvalid)
		}
		if _, exists := result[canonicalKey]; exists {
			return nil, fmt.Errorf("duplicate external route key %q canonicalizes to %q", k, canonicalKey)
		}
		result[canonicalKey] = vs
	}
	return result, nil
}

// Watch calls onChange when the config file changes. It reads nothing into the
// shared instance and publishes nothing: that is left to the caller.
func (s *Service) Watch(ctx context.Context, onChange func()) error {
	log := zerowrap.FromCtx(ctx)
	path := s.viper.ConfigFileUsed()
	if path == "" {
		log.Info().Msg("no config file to watch")
		return nil
	}
	// Viper reads the file into the instance that watches it, so the shared
	// one must not watch.
	watcher := viper.New()
	watcher.SetConfigFile(path)
	// As at startup, a file without a known extension is TOML.
	if !slices.Contains(viper.SupportedExts, strings.TrimPrefix(filepath.Ext(path), ".")) {
		watcher.SetConfigType("toml")
	}
	watcher.OnConfigChange(s.configChangeCallback(ctx, onChange))
	watcher.WatchConfig()
	log.Info().Msg("watching for configuration changes")

	return nil
}

// GetServerPort returns the configured server port.
func (s *Service) GetServerPort() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.config.ServerPort
}

// GetRegistryPort returns the configured registry port.
func (s *Service) GetRegistryPort() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.config.RegistryPort
}

// GetRegistryDomain returns the configured registry domain.
func (s *Service) GetRegistryDomain() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.config.RegistryDomain
}

// GetLegacyRegistryDomains returns the configured legacy registry domains.
func (s *Service) GetLegacyRegistryDomains() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return append([]string{}, s.config.LegacyRegistryDomains...)
}

// GetDataDir returns the configured data directory.
func (s *Service) GetDataDir() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.config.DataDir
}

// IsNetworkIsolationEnabled returns whether network isolation is enabled.
func (s *Service) IsNetworkIsolationEnabled() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.config.NetworkIsolation
}

// GetNetworkPrefix returns the prefix for created networks.
func (s *Service) GetNetworkPrefix() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.config.NetworkPrefix
}

// GetConfig returns a copy of the current configuration.
func (s *Service) GetConfig() Config {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.config
}

// GetVolumeConfig returns volume configuration.
func (s *Service) GetVolumeConfig() (autoCreate bool, prefix string, preserve bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.config.VolumeAutoCreate, s.config.VolumePrefix, s.config.VolumePreserve
}

// LookupExternalRoute returns the target of one external route.
func (s *Service) LookupExternalRoute(host string) (string, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	target, ok := s.config.ExternalRoutes[host]
	return target, ok
}

// GetExternalRoutes returns all configured external routes.
func (s *Service) GetExternalRoutes() map[string]string {
	s.mu.RLock()
	defer s.mu.RUnlock()

	result := make(map[string]string, len(s.config.ExternalRoutes))
	for k, v := range s.config.ExternalRoutes {
		result[k] = v
	}
	return result
}

// ExtractDomainFromImageName extracts domain from image names like "myapp.bamen.dev:latest".
func ExtractDomainFromImageName(imageName string) (string, bool) {
	parts := strings.Split(imageName, ":")
	imageNamePart := parts[0]

	// Simple domain check - contains at least one dot and valid characters
	if strings.Contains(imageNamePart, ".") && !strings.HasPrefix(imageNamePart, ".") && !strings.HasSuffix(imageNamePart, ".") {
		// Additional check: should not look like a registry path
		if !strings.Contains(imageNamePart, "/") || strings.Count(imageNamePart, ".") > 0 {
			return imageNamePart, true
		}
	}

	return "", false
}

// configChangeCallback reports a change, except after the daemon cancels its
// watcher context or right after this service saved the file.
func (s *Service) configChangeCallback(ctx context.Context, onChange func()) func(fsnotify.Event) {
	log := zerowrap.FromCtx(ctx)

	return func(e fsnotify.Event) {
		if ctx.Err() != nil {
			return
		}
		// Check if this event is within the debounce window of our own Save
		lastSave := atomic.LoadInt64(&s.lastSaveTime)
		if lastSave > 0 && time.Now().UnixNano()-lastSave < s.debounceDelay {
			log.Debug().Str("file", e.Name).Msg("skipping config reload (triggered by save)")
			return
		}

		log.Info().Str("file", e.Name).Msg("config file changed")

		if onChange != nil {
			onChange()
		}
	}

}
