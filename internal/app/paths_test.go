package app

import (
	"os"
	"path/filepath"
	"testing"

	"bnema.dev/zerowrap"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestConfigureViper_ExplicitPathExtensionIsCaseInsensitive(t *testing.T) {
	tests := []struct {
		name    string
		ext     string
		content string
	}{
		{name: "lowercase yaml", ext: ".yaml", content: "foo: bar\n"},
		{name: "uppercase yaml", ext: ".YAML", content: "foo: bar\n"},
		{name: "mixed case yml", ext: ".YmL", content: "foo: bar\n"},
		{name: "uppercase json", ext: ".JSON", content: "{\"foo\":\"bar\"}\n"},
		{name: "uppercase toml", ext: ".TOML", content: "foo = \"bar\"\n"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "gordon"+tt.ext)
			require.NoError(t, os.WriteFile(path, []byte(tt.content), 0o600))

			v := viper.New()
			require.NoError(t, ConfigureViper(v, path))
			require.NoError(t, v.ReadInConfig())
			assert.Equal(t, "bar", v.GetString("foo"))
		})
	}
}

func TestConfigureViper_UnknownExtensionFallsBackToTOML(t *testing.T) {
	path := filepath.Join(t.TempDir(), "gordon.conf")
	require.NoError(t, os.WriteFile(path, []byte("foo = \"bar\"\n"), 0o600))

	v := viper.New()
	require.NoError(t, ConfigureViper(v, path))
	require.NoError(t, v.ReadInConfig())
	assert.Equal(t, "bar", v.GetString("foo"))
}

func TestLoadConfig_WorkingDirectoryConfig(t *testing.T) {
	useSystemConfigDir(t, t.TempDir())
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("GORDON_SERVER_DATA_DIR", "")
	cwd := t.TempDir()
	t.Chdir(cwd)
	planted := filepath.Join(cwd, "gordon.toml")
	require.NoError(t, os.WriteFile(planted, []byte("[server]\ndata_dir = \"/planted\"\n"), 0o600))

	// Refused without being read.
	v := viper.New()
	err := loadConfig(v, "")
	require.ErrorContains(t, err, planted)
	require.ErrorContains(t, err, "--config")
	assert.NotEqual(t, "/planted", v.GetString("server.data_dir"))

	v = viper.New()
	require.NoError(t, loadConfig(v, planted))
	assert.Equal(t, "/planted", v.GetString("server.data_dir"))

	// Any config in a search path wins, whatever its extension.
	configDir := filepath.Join(home, ".config", "gordon")
	require.NoError(t, os.MkdirAll(configDir, 0o700))
	for _, name := range []string{"gordon.yaml", "gordon.toml"} {
		found := filepath.Join(configDir, name)
		require.NoError(t, os.WriteFile(found, nil, 0o600))
		v = viper.New()
		require.NoError(t, loadConfig(v, ""), name)
		assert.Equal(t, found, v.ConfigFileUsed())
		require.NoError(t, os.Remove(found))
	}
}

func TestLoadConfig_RemovedWorkingDirectory(t *testing.T) {
	useSystemConfigDir(t, t.TempDir())
	t.Setenv("HOME", t.TempDir())
	cwd := t.TempDir()
	t.Chdir(cwd)
	require.NoError(t, os.Remove(cwd))

	require.NoError(t, loadConfig(viper.New(), ""))
}

func TestConfigureViper_UnreadableFileIsNotSkipped(t *testing.T) {
	systemDir := t.TempDir()
	useSystemConfigDir(t, systemDir)
	home := t.TempDir()
	t.Setenv("HOME", home)
	homeDir := filepath.Join(home, ".config", "gordon")
	require.NoError(t, os.MkdirAll(homeDir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(homeDir, "gordon.toml"), []byte("foo = \"home\"\n"), 0o600))

	v := viper.New()
	require.NoError(t, ConfigureViper(v, ""))
	require.NoError(t, v.ReadInConfig())
	require.Equal(t, "home", v.GetString("foo"))

	// A directory in place of the file cannot be read, even by root.
	require.NoError(t, os.Mkdir(filepath.Join(systemDir, "gordon.toml"), 0o700))
	v = viper.New()
	require.NoError(t, ConfigureViper(v, ""))
	require.Error(t, v.ReadInConfig())
}

func TestApplyDataDir(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Chdir(t.TempDir())
	for value, want := range map[string]string{
		"":                 filepath.Join(home, ".gordon"),
		"~":                home,
		"~/.gordon":        filepath.Join(home, ".gordon"),
		"/var/lib/gordon/": "/var/lib/gordon",
		"./data":           "",
		"data":             "",
		"~other/.gordon":   "",
	} {
		v := viper.New()
		v.Set("server.data_dir", value)
		got, err := ApplyDataDir(v)
		if want == "" {
			require.ErrorContains(t, err, "must be an absolute path", value)
			continue
		}
		require.NoError(t, err, value)
		assert.Equal(t, want, got)
		assert.Equal(t, want, v.GetString("server.data_dir"))
	}
}

func TestLoadConfig_RefusesDataInLiteralTildeDirectory(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	cwd := t.TempDir()
	t.Chdir(cwd)
	path := filepath.Join(t.TempDir(), "gordon.toml")
	require.NoError(t, os.WriteFile(path, []byte("[server]\ndata_dir = \"~/.gordon\"\n"), 0o600))

	require.NoError(t, loadConfig(viper.New(), path))
	literal := filepath.Join(cwd, "~", ".gordon")
	require.NoError(t, os.MkdirAll(literal, 0o700))
	err := loadConfig(viper.New(), path)
	require.ErrorContains(t, err, literal)
	require.ErrorContains(t, err, filepath.Join(home, ".gordon"))
}

// writeHomeConfig gives the test its own home and working directory and writes
// a server config there.
func writeHomeConfig(t *testing.T, content string) (path, home, cwd string) {
	t.Helper()
	home, cwd = t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("GORDON_SERVER_DATA_DIR", "")
	t.Chdir(cwd)
	path = filepath.Join(t.TempDir(), "gordon.toml")
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	return path, home, cwd
}

const tildeStateConfig = `
[server]
data_dir = "~/.gordon"
[logging.file]
enabled = true
path = "~/.gordon/logs/gordon.log"
[logging.access_log]
enabled = true
output = "file"
file_path = "~/.gordon/logs/access.log"
[backups]
storage_dir = "~/.gordon/legacy-backups"
[backups.databases]
enabled = true
storage_dir = "~/.gordon/backups"
`

// A command run from another user's private directory cannot look there.
func TestApplyDataDir_InaccessibleWorkingDirectory(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root can access every directory")
	}
	t.Setenv("HOME", t.TempDir())
	parent := filepath.Join(t.TempDir(), "private")
	cwd := filepath.Join(parent, "cwd")
	require.NoError(t, os.MkdirAll(cwd, 0o700))
	t.Chdir(cwd)
	require.NoError(t, os.Chmod(parent, 0))
	t.Cleanup(func() { require.NoError(t, os.Chmod(parent, 0o700)) })

	v := viper.New()
	v.Set("server.data_dir", "~/.gordon")
	_, err := ApplyDataDir(v)
	require.NoError(t, err)
}

func TestInitConfig_TildePathsSurviveARestart(t *testing.T) {
	path, home, cwd := writeHomeConfig(t, tildeStateConfig)
	log := zerowrap.Default()

	for start := range 2 {
		_, cfg, err := initConfig(path)
		require.NoError(t, err, "start %d", start+1)
		_, cleanup, err := initLogger(cfg)
		require.NoError(t, err)
		cleanup()
		accessLog, err := initAccessLog(cfg, log)
		require.NoError(t, err)
		require.NoError(t, accessLog.Close())
		_, _, err = createBackupService(cfg, &services{}, log)
		require.NoError(t, err)
	}

	assert.NoDirExists(t, filepath.Join(cwd, "~"))
	assert.DirExists(t, filepath.Join(home, ".gordon", "backups"))
	assert.DirExists(t, filepath.Join(home, ".gordon", "logs"))
}

func TestInitConfig_ExpandsEveryPath(t *testing.T) {
	path, home, _ := writeHomeConfig(t, `
[server]
tls_cert_file = "~/tls/cert.pem"
tls_key_file = "~/tls/key.pem"
runtime = "unix://~/runtime.sock"
[logging.file]
path = "~/gordon.log"
[logging.container_logs]
dir = "~"
[logging.access_log]
file_path = "~/access.log"
[backups]
storage_dir = "~/legacy"
[backups.databases]
storage_dir = "~/databases"
[app_mounts.logs]
source = "~/host/logs"
root = "~/host"
allowed_apps = ["blog"]
allowed_services = ["web"]
[[services]]
name = "game"
env_file = "~/game.env"
[[services.volumes]]
source = "~/game"
target = "/data"
[[services.volumes]]
source = "game-data"
target = "/state"
`)

	v, cfg, err := initConfig(path)
	require.NoError(t, err)

	in := func(elem string) string { return filepath.Join(home, elem) }
	assert.Equal(t, in("tls/cert.pem"), cfg.Server.TLSCertFile)
	assert.Equal(t, in("tls/key.pem"), cfg.Server.TLSKeyFile)
	assert.Equal(t, in("runtime.sock"), resolveRuntimeConfig(v.GetString("server.runtime")))
	assert.Equal(t, in("gordon.log"), cfg.Logging.File.Path)
	assert.Equal(t, home, cfg.Logging.ContainerLogs.Dir)
	assert.Equal(t, in("access.log"), cfg.Logging.AccessLog.FilePath)
	assert.Equal(t, in("legacy"), cfg.Backups.StorageDir)
	assert.Equal(t, in("databases"), cfg.Backups.Databases.StorageDir)
	assert.Equal(t, in("host/logs"), cfg.AppMounts["logs"].Source)
	assert.Equal(t, in("host"), cfg.AppMounts["logs"].Root)
	require.Len(t, cfg.Services, 1)
	assert.Equal(t, in("game.env"), cfg.Services[0].EnvFile)
	assert.Equal(t, in("game"), cfg.Services[0].Volumes[0].Source)
	assert.Equal(t, "game-data", cfg.Services[0].Volumes[1].Source)
}

func TestInitConfig_KeepsRelativePaths(t *testing.T) {
	path, _, _ := writeHomeConfig(t, "[logging.file]\npath = \"./logs/gordon.log\"\n[backups]\nstorage_dir = \"~other/backups\"\n")

	_, cfg, err := initConfig(path)
	require.NoError(t, err)
	assert.Equal(t, "./logs/gordon.log", cfg.Logging.File.Path)
	assert.Equal(t, "~other/backups", cfg.Backups.StorageDir)
}

func TestInitConfig_RefusesLiteralTildeDirectory(t *testing.T) {
	tests := []struct{ key, content, configured string }{
		{"server.data_dir", "[server]\ndata_dir = \"~\"\n", "~"},
		{"backups.storage_dir", "[backups]\nstorage_dir = \"~/backups\"\n", "~/backups"},
		{"backups.databases.storage_dir", "[backups.databases]\nstorage_dir = \"~\"\n", "~"},
	}
	for _, tt := range tests {
		t.Run(tt.key, func(t *testing.T) {
			path, home, cwd := writeHomeConfig(t, tt.content)
			literal := filepath.Join(cwd, tt.configured)
			require.NoError(t, os.MkdirAll(literal, 0o700))

			_, _, err := initConfig(path)
			require.ErrorContains(t, err, tt.key)
			require.ErrorContains(t, err, literal)
			require.ErrorContains(t, err, filepath.Join(home, tt.configured[1:]))
		})
	}
}

func TestReload_UnchangedTildePathsNeedNoRestart(t *testing.T) {
	path, _, _ := writeHomeConfig(t, tildeStateConfig)
	v, startup, err := initConfig(path)
	require.NoError(t, err)
	require.NoError(t, v.ReadInConfig())

	coordinator := &reloadCoordinator{v: v, log: zerowrap.Default()}
	reloaded, err := coordinator.loadedConfig()
	require.NoError(t, err)

	assert.Empty(t, restartRequiredChanges(startup, reloaded))
}

func useSystemConfigDir(t *testing.T, dir string) {
	t.Helper()
	previous := systemConfigDir
	systemConfigDir = dir
	t.Cleanup(func() { systemConfigDir = previous })
}
