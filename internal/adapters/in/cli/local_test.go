package cli

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"
)

func TestGetLocalServicesDataDir(t *testing.T) {
	cfg := filepath.Join(t.TempDir(), "gordon.toml")
	require.NoError(t, os.WriteFile(cfg, []byte("[server]\ndata_dir = \"/from/file\"\n"), 0600))

	for env, want := range map[string]string{"": "/from/file", "/from/env": "/from/env"} {
		t.Setenv("GORDON_SERVER_DATA_DIR", env)
		local, err := GetLocalServices(cfg)
		require.NoError(t, err)
		require.Equal(t, want, local.GetDataDir())
	}
}

func TestGetLocalServicesEntrypointProtocolEnv(t *testing.T) {
	for _, tt := range []struct {
		file, env string
		want      bool
	}{
		{file: "tcp", env: "smart_tcp", want: true},
		{file: "smart_tcp", env: "tcp", want: false},
	} {
		t.Run(tt.file+" overridden by "+tt.env, func(t *testing.T) {
			cfg := filepath.Join(t.TempDir(), "gordon.toml")
			require.NoError(t, os.WriteFile(cfg, []byte("[entrypoints.edge]\nprotocol = \""+tt.file+"\"\n"), 0600))
			t.Setenv("GORDON_ENTRYPOINTS_EDGE_PROTOCOL", tt.env)

			local, err := GetLocalServices(cfg)
			require.NoError(t, err)
			require.Equal(t, tt.want, local.HasInternalTLS())
		})
	}
}

func TestHasLocalTLSCapableEntrypoint(t *testing.T) {
	for _, tt := range []struct {
		name   string
		config map[string]any
		want   bool
	}{
		{name: "smart tcp", config: map[string]any{"edge": map[string]any{"protocol": "smart_tcp"}}, want: true},
		{name: "tls mux", config: map[string]any{"edge": map[string]any{"protocol": "tls_mux"}}, want: true},
		{name: "plain tcp", config: map[string]any{"edge": map[string]any{"protocol": "tcp"}}, want: false},
		{name: "empty", config: map[string]any{}, want: false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			v := viper.New()
			v.Set("entrypoints", tt.config)
			got, err := hasLocalTLSCapableEntrypoint(v)
			require.NoError(t, err)
			require.Equal(t, tt.want, got)
		})
	}
}
