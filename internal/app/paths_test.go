package app

import (
	"os"
	"path/filepath"
	"testing"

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
			ConfigureViper(v, path)
			require.NoError(t, v.ReadInConfig())
			assert.Equal(t, "bar", v.GetString("foo"))
		})
	}
}

func TestConfigureViper_UnknownExtensionFallsBackToTOML(t *testing.T) {
	path := filepath.Join(t.TempDir(), "gordon.conf")
	require.NoError(t, os.WriteFile(path, []byte("foo = \"bar\"\n"), 0o600))

	v := viper.New()
	ConfigureViper(v, path)
	require.NoError(t, v.ReadInConfig())
	assert.Equal(t, "bar", v.GetString("foo"))
}

func TestConfigureViper_IgnoresWorkingDirectory(t *testing.T) {
	useSystemConfigDir(t, t.TempDir())
	t.Setenv("HOME", t.TempDir())
	cwd := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(cwd, "gordon.toml"), []byte("[server]\ndata_dir = \"/planted\"\n"), 0o600))
	t.Chdir(cwd)

	v := viper.New()
	ConfigureViper(v, "")
	var notFound viper.ConfigFileNotFoundError
	require.ErrorAs(t, v.ReadInConfig(), &notFound)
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
	ConfigureViper(v, "")
	require.NoError(t, v.ReadInConfig())
	require.Equal(t, "home", v.GetString("foo"))

	// A directory in place of the file cannot be read, even by root.
	require.NoError(t, os.Mkdir(filepath.Join(systemDir, "gordon.toml"), 0o700))
	v = viper.New()
	ConfigureViper(v, "")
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

func useSystemConfigDir(t *testing.T, dir string) {
	t.Helper()
	previous := systemConfigDir
	systemConfigDir = dir
	t.Cleanup(func() { systemConfigDir = previous })
}
