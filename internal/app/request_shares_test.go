package app

import (
	"os"
	"path/filepath"
	"testing"

	"bnema.dev/zerowrap"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	proxyusecase "github.com/bnema/gordon/internal/usecase/proxy"
)

func TestBuildProxyConfig_RequestShares(t *testing.T) {
	tests := []struct {
		name                 string
		global, client, host int
		wantClient, wantHost int
		wantErr              string
	}{
		{name: "defaults", global: -1, client: -1, host: -1, wantClient: 500, wantHost: 8000},
		{name: "shares of a set total", global: 2000, client: -1, host: -1, wantClient: 100, wantHost: 1600},
		{name: "client share is at least 50", global: 100, client: -1, host: -1, wantClient: 50, wantHost: 80},
		{name: "client share stays within the host share", global: 20, client: -1, host: -1, wantClient: 16, wantHost: 16},
		{name: "client share stays within an explicit host share", global: -1, client: -1, host: 10, wantClient: 10, wantHost: 10},
		{name: "client share stays within the total", global: 20, client: -1, host: 0, wantClient: 20},
		{name: "a host share above the total does not raise the client share", global: 20, client: -1, host: 500, wantClient: 20, wantHost: 500},
		{name: "explicit client share above the others", global: 20, client: 70, host: -1, wantClient: 70, wantHost: 16},
		{name: "a computed share is at least one", global: 1, client: -1, host: -1, wantClient: 1, wantHost: 1},
		{name: "no limit", global: -1},
		{name: "explicit", global: -1, client: 7, host: 20000, wantClient: 7, wantHost: 20000},
		{name: "no total, default shares off", client: -1, host: -1},
		{name: "no total, explicit shares", client: 3, host: 4, wantClient: 3, wantHost: 4},
		{name: "client below -1", global: -1, client: -2, wantErr: "server.max_concurrent_requests_per_client"},
		{name: "host below -1", global: -1, host: -2, wantErr: "server.max_concurrent_requests_per_host"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var cfg Config
			cfg.Server.MaxConcurrentConns = tc.global
			cfg.Server.MaxRequestsPerClient = tc.client
			cfg.Server.MaxRequestsPerHost = tc.host

			result, err := buildProxyConfig(cfg, zerowrap.Default())
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			got := proxyusecase.NewService(nil, result.proxyConfig).ProxyConfig()
			assert.Equal(t, tc.wantClient, got.MaxRequestsPerClient)
			assert.Equal(t, tc.wantHost, got.MaxRequestsPerHost)
		})
	}
}

func TestInitConfig_RequestShareKeys(t *testing.T) {
	load := func(content string) Config {
		path := filepath.Join(t.TempDir(), "gordon.toml")
		require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
		_, cfg, err := initConfig(path)
		require.NoError(t, err)
		return cfg
	}

	absent := load("")
	assert.Equal(t, -1, absent.Server.MaxRequestsPerClient)
	assert.Equal(t, -1, absent.Server.MaxRequestsPerHost)

	set := load("[server]\nmax_concurrent_requests_per_client = 3\nmax_concurrent_requests_per_host = 0\n")
	assert.Equal(t, 3, set.Server.MaxRequestsPerClient)
	assert.Zero(t, set.Server.MaxRequestsPerHost)
}
