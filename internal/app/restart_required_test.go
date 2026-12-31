package app

import (
	"context"
	"errors"
	"testing"

	"bnema.dev/zerowrap"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"
)

func TestRestartRequiredChanges(t *testing.T) {
	var startup Config
	startup.Server.ProxyAllowedIPs = []string{"192.0.2.0/24"}
	startup.Containers.MemoryLimit = "1GB"
	next := startup
	next.Server.RegistryAllowedIPs = []string{}
	require.Empty(t, restartRequiredChanges(startup, next), "absent and empty lists are equal")

	next.Server.ProxyAllowedIPs = []string{"198.51.100.0/24"}
	next.Containers.MemoryLimit = "64MB"
	next.API.RateLimit.TrustedProxies = []string{"10.0.0.0/8"}
	next.Server.MaxProxyBodySize = "1MB" // applied live
	require.Equal(t, []string{"server.proxy_allowed_ips", "api.rate_limit", "containers"}, restartRequiredChanges(startup, next))
}

func TestReloadReportsRestartRequiredKeys(t *testing.T) {
	v := viper.New()
	v.Set("server.gordon_domain", "reload.example.com")
	v.Set("server.proxy_allowed_ips", []string{"198.51.100.0/24"})
	c := newReloadCoordinator(v, &reloadRecorder{}, &proxyRecorder{}, nil, nil, nil, nil, zerowrap.Default())
	var startup Config
	startup.Server.ProxyAllowedIPs = []string{"192.0.2.0/24"}
	c.SetStartupConfig(startup)
	require.NoError(t, c.Trigger(t.Context()))
	require.Equal(t, []string{"server.proxy_allowed_ips"}, c.RestartRequired())
}

// Once the runtime accepted a config, an expired caller must not leave the
// proxy at the previous version.
func TestReloadFinishesAfterCallerDeadline(t *testing.T) {
	v := viper.New()
	v.Set("server.gordon_domain", "reload.example.com")
	proxySvc := &proxyRecorder{}
	ctx, cancel := context.WithCancelCause(t.Context())
	apply := func(context.Context, Config) error {
		cancel(errors.New("caller left"))
		return nil
	}
	c := newReloadCoordinator(v, &reloadRecorder{}, proxySvc, nil, nil, nil, apply, zerowrap.Default())
	require.NoError(t, c.Trigger(ctx))
	require.Equal(t, "reload.example.com", proxySvc.Config().RegistryDomain)
}
