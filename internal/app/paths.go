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
	configured := v.GetString("server.data_dir")
	dataDir, err := expandDataDir(configured)
	if err != nil {
		return "", err
	}
	if err := checkUnexpandedDir("server.data_dir", configured, dataDir); err != nil {
		return "", err
	}
	v.Set("server.data_dir", dataDir)
	return dataDir, nil
}

func expandDataDir(dataDir string) (string, error) {
	if dataDir == "" {
		return DefaultDataDir(), nil
	}
	dataDir, err := expandHome("server.data_dir", dataDir)
	if err != nil {
		return "", err
	}
	if !filepath.IsAbs(dataDir) {
		return "", fmt.Errorf("server.data_dir %q must be an absolute path or start with ~/", dataDir)
	}
	return filepath.Clean(dataDir), nil
}

// startsAtHome reports whether path is "~" or lies under "~/".
func startsAtHome(path string) bool {
	return path == "~" || strings.HasPrefix(path, "~/")
}

// expandHome replaces a leading "~" in the path of the setting key with the
// home directory. Every other path is returned unchanged.
func expandHome(key, path string) (string, error) {
	if !startsAtHome(path) {
		return path, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("expand %s %q: %w", key, path, err)
	}
	return filepath.Join(home, path[1:]), nil
}

// expandConfigPaths expands the home directory in every filesystem path of a
// decoded config. server.data_dir is already expanded by ApplyDataDir, and
// server.runtime is not part of Config: resolveRuntimeConfig expands it.
func expandConfigPaths(cfg *Config) error {
	type setting struct {
		key  string
		path *string
	}
	settings := []setting{
		{"server.tls_cert_file", &cfg.Server.TLSCertFile},
		{"server.tls_key_file", &cfg.Server.TLSKeyFile},
		{"logging.file.path", &cfg.Logging.File.Path},
		{"logging.container_logs.dir", &cfg.Logging.ContainerLogs.Dir},
		{"logging.access_log.file_path", &cfg.Logging.AccessLog.FilePath},
		{"backups.storage_dir", &cfg.Backups.StorageDir},
		{"backups.databases.storage_dir", &cfg.Backups.Databases.StorageDir},
	}
	for i := range cfg.Services {
		service := &cfg.Services[i]
		settings = append(settings, setting{"services.env_file", &service.EnvFile})
		for j := range service.Volumes {
			settings = append(settings, setting{"services.volumes.source", &service.Volumes[j].Source})
		}
	}
	for _, s := range settings {
		expanded, err := expandHome(s.key, *s.path)
		if err != nil {
			return err
		}
		*s.path = expanded
	}
	return expandAppMountPaths(cfg.AppMounts)
}

func expandAppMountPaths(mounts map[string]AppMountPolicy) error {
	for name, mount := range mounts {
		var err error
		if mount.Source, err = expandHome("app_mounts."+name+".source", mount.Source); err != nil {
			return err
		}
		if mount.Root, err = expandHome("app_mounts."+name+".root", mount.Root); err != nil {
			return err
		}
		mounts[name] = mount
	}
	return nil
}

// checkUnexpandedDir refuses to start next to a directory literally named
// "~", where a server that did not expand the setting kept its data. Starting
// anyway would silently run on an empty directory.
func checkUnexpandedDir(key, configured, expanded string) error {
	if !startsAtHome(configured) {
		return nil
	}
	// A working directory that cannot be read, such as another user's private
	// one, holds no data this process could use.
	literal, err := filepath.Abs(configured)
	if err == nil {
		_, err = os.Lstat(literal)
	}
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, os.ErrPermission) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("check %s: %w", key, err)
	}
	return fmt.Errorf("%s %q means %s, but data exists in %s: move it there, or set %s to that absolute path",
		key, configured, expanded, literal, key)
}

// checkUnexpandedBackupDirs applies checkUnexpandedDir to the backup storage
// directories, as configured in v.
func checkUnexpandedBackupDirs(v *viper.Viper) error {
	for _, key := range []string{"backups.storage_dir", "backups.databases.storage_dir"} {
		configured := v.GetString(key)
		expanded, err := expandHome(key, configured)
		if err != nil {
			return err
		}
		if err := checkUnexpandedDir(key, configured, expanded); err != nil {
			return err
		}
	}
	return nil
}

// configFileName is the name of the server config file in its search paths.
const configFileName = "gordon.toml"

// systemConfigDir is the first config search path. Tests replace it.
var systemConfigDir = "/etc/gordon"

// ConfigureViper selects the config file: configPath when set, otherwise the
// first gordon.toml in /etc/gordon and ~/.config/gordon. The current directory
// is never searched, because another local user may control it: a gordon.toml
// there is an error when the search paths hold no config, so that it is not
// silently replaced by the defaults. A file that exists but cannot be examined
// is still selected, so reading it fails instead of silently falling back to
// the next location.
func ConfigureViper(v *viper.Viper, configPath string) error {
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
		return nil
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
			return nil
		}
		v.AddConfigPath(dir)
	}
	return refuseWorkingDirConfig(dirs)
}

// refuseWorkingDirConfig fails when the working directory holds a gordon.toml
// and dirs hold no config under any name viper accepts. It never reads the file.
func refuseWorkingDirConfig(dirs []string) error {
	path, err := filepath.Abs(configFileName)
	if err != nil {
		return nil // No working directory, so no file in it.
	}
	if info, err := os.Stat(path); err != nil || info.IsDir() {
		return nil
	}
	for _, dir := range dirs {
		for _, ext := range viper.SupportedExts {
			if _, err := os.Stat(filepath.Join(dir, "gordon."+ext)); err == nil {
				return nil
			}
		}
		if info, err := os.Stat(filepath.Join(dir, "gordon")); err == nil && !info.IsDir() {
			return nil
		}
	}
	return fmt.Errorf("%s is not read: the current directory is not searched for a config file; pass --config %s to use it", path, path)
}
