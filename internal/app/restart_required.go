package app

import "fmt"

// startupOnlySettings are the config settings the daemon reads only once. A
// reload accepts new values for them but keeps the old ones in force.
var startupOnlySettings = []struct {
	key   string
	value func(Config) any
}{
	{"server.port", func(c Config) any { return c.Server.Port }},
	{"server.tls_port", func(c Config) any { return c.Server.TLSPort }},
	{"server.registry_port", func(c Config) any { return c.Server.RegistryPort }},
	{"server.registry_listen_address", func(c Config) any { return c.Server.RegistryListenAddr }},
	{"server.registry_allowed_ips", func(c Config) any { return c.Server.RegistryAllowedIPs }},
	{"server.proxy_allowed_ips", func(c Config) any { return c.Server.ProxyAllowedIPs }},
	{"server.force_https_redirect", func(c Config) any { return c.Server.ForceHTTPSRedirect }},
	{"server.shutdown_drain_timeout", func(c Config) any { return c.Server.ShutdownDrainTimeout }},
	{"server.http", func(c Config) any { return c.Server.HTTP }},
	{"api.rate_limit", func(c Config) any { return c.API.RateLimit }},
	{"auth", func(c Config) any { return c.Auth }},
	{"apps", func(c Config) any { return c.Apps }},
	{"containers", func(c Config) any { return c.Containers }},
	{"network_isolation", func(c Config) any { return c.NetworkIsolation }},
	{"traffic.handover", func(c Config) any { return c.Traffic.Handover }},
	{"images.prune", func(c Config) any { return c.Images.Prune }},
	{"tls.acme", func(c Config) any { return c.TLS.ACME }},
	{"dns", func(c Config) any { return c.DNS }},
	{"backups", func(c Config) any { return c.Backups }},
	{"logging", func(c Config) any { return c.Logging }},
	{"telemetry", func(c Config) any { return c.Telemetry }},
}

// restartRequiredChanges returns the startup-only keys whose value differs. It
// never returns values: some of them are secret.
func restartRequiredChanges(startup, next Config) []string {
	var keys []string
	for _, setting := range startupOnlySettings {
		// Compared as text so that an absent list equals an empty one.
		if fmt.Sprintf("%#v", normalizeSetting(setting.value(startup))) != fmt.Sprintf("%#v", normalizeSetting(setting.value(next))) {
			keys = append(keys, setting.key)
		}
	}
	return keys
}

func normalizeSetting(value any) any {
	if list, ok := value.([]string); ok && len(list) == 0 {
		return []string(nil)
	}
	return value
}
