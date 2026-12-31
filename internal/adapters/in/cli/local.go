// Package cli implements the CLI adapter for Gordon.
package cli

import (
	"context"
	"fmt"
	"strings"

	"github.com/spf13/viper"

	"github.com/bnema/gordon/internal/app"
	"github.com/bnema/gordon/internal/boundaries/in"
	"github.com/bnema/gordon/internal/usecase/config"
)

// LocalServices provides direct access to local services for CLI operations.
type LocalServices struct {
	configSvc  in.ConfigService
	dataDir    string
	tlsEnabled bool
	configFile string
}

// GetConfigService returns the config service.
func (l *LocalServices) GetConfigService() in.ConfigService {
	return l.configSvc
}

// GetDataDir returns the data directory.
func (l *LocalServices) GetDataDir() string {
	return l.dataDir
}

// GetConfigFile returns the config file that was read, or "" when none was found.
func (l *LocalServices) GetConfigFile() string {
	return l.configFile
}

// HasInternalTLS reports whether a TLS-capable entrypoint enables the internal CA.
func (l *LocalServices) HasInternalTLS() bool {
	return l.tlsEnabled
}

// GetLocalServices creates local services for CLI operations.
// It loads the config and initializes services without starting the server.
func GetLocalServices(cliConfigPath string) (*LocalServices, error) {
	// Set up viper with defaults
	v := viper.New()
	v.SetDefault("server.port", 8088)
	v.SetDefault("server.registry_port", 5000)
	v.SetDefault("server.data_dir", app.DefaultDataDir())

	// Configure viper with config file paths
	if err := app.ConfigureViper(v, cliConfigPath); err != nil {
		return nil, err
	}

	// Read config file
	if err := v.ReadInConfig(); err != nil {
		if _, ok := err.(viper.ConfigFileNotFoundError); !ok {
			return nil, fmt.Errorf("failed to read config file: %w", app.RedactParseError(err, v.ConfigFileUsed()))
		}
		// Config file not found is OK for some operations
	}
	// The same overrides as the server, so both see the same data directory.
	app.EnableEnvOverrides(v)
	dataDir, err := app.ApplyDataDir(v)
	if err != nil {
		return nil, err
	}

	// Create config service (without event bus for CLI operations)
	configSvc := config.NewService(v, nil)
	ctx := context.Background()
	if err := configSvc.Load(ctx); err != nil {
		return nil, fmt.Errorf("failed to load configuration: %w", err)
	}

	tlsEnabled, err := hasLocalTLSCapableEntrypoint(v)
	if err != nil {
		return nil, err
	}

	return &LocalServices{
		configSvc:  configSvc,
		dataDir:    dataDir,
		tlsEnabled: tlsEnabled,
		configFile: v.ConfigFileUsed(),
	}, nil
}

// hasLocalTLSCapableEntrypoint decodes the entrypoints with Unmarshal, as the
// server does, so that nested env overrides such as
// GORDON_ENTRYPOINTS_EDGE_PROTOCOL apply. GetStringMap ignores them.
func hasLocalTLSCapableEntrypoint(v *viper.Viper) (bool, error) {
	var cfg struct {
		EntryPoints map[string]struct {
			Protocol string `mapstructure:"protocol"`
		} `mapstructure:"entrypoints"`
	}
	if err := v.Unmarshal(&cfg); err != nil {
		return false, fmt.Errorf("failed to read entrypoints: %w", err)
	}
	for _, entryPoint := range cfg.EntryPoints {
		switch strings.TrimSpace(entryPoint.Protocol) {
		case "smart_tcp", "tls_mux":
			return true, nil
		}
	}
	return false, nil
}
