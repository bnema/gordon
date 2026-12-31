package app

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"bnema.dev/zerowrap"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"

	"github.com/bnema/gordon/internal/domain"
	"github.com/bnema/gordon/internal/usecase/traffic"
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

func TestRestartRequiredChanges_EachStartupOnlyPart(t *testing.T) {
	entrypoints := func(address string) map[string]traffic.EntryPointConfig {
		return map[string]traffic.EntryPointConfig{"edge": {Address: address, Protocol: domain.EntryPointProtocolSmartTCP}}
	}
	for want, change := range map[string]func(*Config){
		"server.gordon_domain":   func(c *Config) { c.Server.GordonDomain = "new.example.com" },
		"server.registry_domain": func(c *Config) { c.Server.RegistryDomain = "registry.example.com" },
		"server.tls_key_file":    func(c *Config) { c.Server.TLSKeyFile = "/etc/gordon/key.pem" },
		entrypointsSetting:       func(c *Config) { c.EntryPoints = entrypoints(":8443") },
		"volumes":                func(c *Config) { c.Volumes.Prefix = "other" },
	} {
		startup := Config{EntryPoints: entrypoints(":443")}
		next := startup
		require.Empty(t, restartRequiredChanges(startup, next), "unchanged config")
		change(&next)
		require.Equal(t, []string{want}, restartRequiredChanges(startup, next))
	}
}

func TestRestartRequiredChanges_EntrypointChangeKeepingPorts(t *testing.T) {
	startup := Config{EntryPoints: map[string]traffic.EntryPointConfig{
		"edge": {Address: "0.0.0.0:443", Protocol: domain.EntryPointProtocolSmartTCP},
	}}
	next := Config{EntryPoints: map[string]traffic.EntryPointConfig{
		"edge":     {Address: "127.0.0.1:443", Protocol: domain.EntryPointProtocolSmartTCP, TrustedCIDRs: []string{"10.0.0.0/8"}},
		"database": {Address: ":5432", Protocol: domain.EntryPointProtocolTCP},
	}}
	require.Empty(t, restartRequiredChanges(startup, next))
}

func TestRestartRequiredChanges_NestedEmptyEqualsAbsent(t *testing.T) {
	var startup Config
	next := startup
	next.API.RateLimit.TrustedProxies = []string{}
	next.DNS.Resolvers = []string{}
	require.Empty(t, restartRequiredChanges(startup, next))

	type table map[string]struct{ List []string }
	equal := func(a, b any) bool { return settingsEqual(reflect.ValueOf(a), reflect.ValueOf(b)) }
	require.True(t, equal(table{"a": {}}, table{"a": {List: []string{}}}))
	require.True(t, equal(table(nil), table{}))
	require.False(t, equal(table{"a": {}}, table{"b": {}}))
	require.False(t, equal(table{"a": {}}, table{"a": {List: []string{""}}}))
}

func TestReloadReportsRestartRequiredKeys(t *testing.T) {
	v := viper.New()
	v.Set("server.gordon_domain", "reload.example.com")
	v.Set("server.proxy_allowed_ips", []string{"198.51.100.0/24"})
	c := newReloadCoordinator(staticConfig(v), &reloadRecorder{}, &proxyRecorder{}, nil, nil, nil, nil, zerowrap.Default())
	var startup Config
	startup.Server.GordonDomain = "reload.example.com"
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
	c := newReloadCoordinator(staticConfig(v), &reloadRecorder{}, proxySvc, nil, nil, nil, apply, zerowrap.Default())
	require.NoError(t, c.Trigger(ctx))
	require.Equal(t, "reload.example.com", proxySvc.Config().RegistryDomain)
}
