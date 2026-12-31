// Package app provides the application initialization and wiring.
package app

import (
	"errors"
	"fmt"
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

// ApplyDataDir replaces server.data_dir in v with the absolute directory it
// names and returns it. The server and every CLI command must use it, so the
// caller's working directory never selects the data directory.
func ApplyDataDir(v *viper.Viper) (string, error) {
	dataDir, err := expandDataDir(v.GetString("server.data_dir"))
	if err != nil {
		return "", err
	}
	v.Set("server.data_dir", dataDir)
	return dataDir, nil
}

func expandDataDir(dataDir string) (string, error) {
	if dataDir == "" {
		return DefaultDataDir(), nil
	}
	if dataDir == "~" || strings.HasPrefix(dataDir, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("expand server.data_dir %q: %w", dataDir, err)
		}
		dataDir = filepath.Join(home, dataDir[1:])
	}
	if !filepath.IsAbs(dataDir) {
		return "", fmt.Errorf("server.data_dir %q must be an absolute path or start with ~/", dataDir)
	}
	return filepath.Clean(dataDir), nil
}

// checkUnexpandedDataDir refuses to start next to a directory literally named
// "~", where a server that did not expand server.data_dir kept its data.
// Starting anyway would silently run on an empty data directory.
func checkUnexpandedDataDir(configured, dataDir string) error {
	if !strings.HasPrefix(configured, "~/") {
		return nil
	}
	literal, err := filepath.Abs(configured)
	if err != nil {
		return fmt.Errorf("check server.data_dir: %w", err)
	}
	if _, err := os.Lstat(literal); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return fmt.Errorf("check server.data_dir: %w", err)
	}
	return fmt.Errorf("server.data_dir %q means %s, but data exists in %s: move it there, or set server.data_dir to that absolute path",
		configured, dataDir, literal)
}

// configFileName is the name of the server config file in its search paths.
const configFileName = "gordon.toml"

// systemConfigDir is the first config search path. Tests replace it.
var systemConfigDir = "/etc/gordon"

// ConfigureViper selects the config file: configPath when set, otherwise the
// first gordon.toml in /etc/gordon and ~/.config/gordon. The current directory
// is never searched, because another local user may control it. A file that
// exists but cannot be examined is still selected, so reading it fails instead
// of silently falling back to the next location.
func ConfigureViper(v *viper.Viper, configPath string) {
	if configPath != "" {
		v.SetConfigFile(configPath)
		switch ext := strings.ToLower(filepath.Ext(configPath)); ext {
		case ".json":
			v.SetConfigType("json")
		case ".yaml", ".yml":
			v.SetConfigType("yaml")
		default:
			v.SetConfigType("toml")
		}
		return
	}

	v.SetConfigName("gordon")
	v.SetConfigType("toml")
	dirs := []string{systemConfigDir}
	if home, err := os.UserHomeDir(); err == nil && filepath.IsAbs(home) {
		dirs = append(dirs, filepath.Join(home, ".config", "gordon"))
	}
	for _, dir := range dirs {
		path := filepath.Join(dir, configFileName)
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			v.SetConfigFile(path)
			return
		}
		v.AddConfigPath(dir)
	}
}
