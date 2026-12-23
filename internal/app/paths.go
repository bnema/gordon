// Package app provides the application initialization and wiring.
package app

import (
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/viper"
)

// DefaultDataDir returns the default data directory path.
// Uses ~/.gordon for user installations, /var/lib/gordon as fallback.
func DefaultDataDir() string {
	if homeDir, err := os.UserHomeDir(); err == nil {
		return filepath.Join(homeDir, ".gordon")
	}
	return "/var/lib/gordon"
}

// EnableEnvOverrides makes GORDON_* environment variables override config
// values, e.g. GORDON_SERVER_DATA_DIR for server.data_dir.
func EnableEnvOverrides(v *viper.Viper) {
	v.SetEnvPrefix("GORDON")
	v.SetEnvKeyReplacer(strings.NewReplacer(".", "_"))
	v.AutomaticEnv()
}

// ResolveDataDir returns the data directory the server uses for the configured
// server.data_dir value.
func ResolveDataDir(dataDir string) string {
	return resolveDataDir(dataDir)
}

// ConfigureViper sets up viper with standard config file search paths.
// Config file: gordon.toml
// Search paths (in order): /etc/gordon, ~/.config/gordon, current directory
func ConfigureViper(v *viper.Viper, configPath string) {
	if configPath != "" {
		v.SetConfigFile(configPath)
		switch ext := strings.ToLower(filepath.Ext(configPath)); ext {
		case ".json":
			v.SetConfigType("json")
		case ".yaml", ".yml":
			v.SetConfigType("yaml")
		case ".toml":
			v.SetConfigType("toml")
		default:
			v.SetConfigType("toml")
		}
	} else {
		v.SetConfigName("gordon")
		v.SetConfigType("toml")
		v.AddConfigPath("/etc/gordon")
		v.AddConfigPath("$HOME/.config/gordon")
		v.AddConfigPath(".")
	}
}
