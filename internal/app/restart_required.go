package app

import "reflect"

// entrypointsSetting names the parts of the entrypoints that are read once.
const entrypointsSetting = "entrypoints (public HTTP or HTTPS port)"

// startupOnlySettings are the config settings the daemon reads once, at least
// in part. A reload accepts new values for them, but what was built at startup
// keeps the old ones.
var startupOnlySettings = []struct {
	key   string
	value func(Config) any
}{
	{"server.port", func(c Config) any { return c.Server.Port }},
	{"server.tls_port", func(c Config) any { return c.Server.TLSPort }},
	{"server.registry_port", func(c Config) any { return c.Server.RegistryPort }},
	{"server.registry_listen_address", func(c Config) any { return c.Server.RegistryListenAddr }},
	// The HTTPS onboarding host and the registry name that set-image records.
	{"server.gordon_domain", func(c Config) any { return c.Server.GordonDomain }},
	{"server.registry_domain", func(c Config) any { return c.Server.RegistryDomain }},
	// Protection of the key file against app bind mounts.
	{"server.tls_key_file", func(c Config) any { return c.Server.TLSKeyFile }},
	// HTTPS redirects, CA onboarding, the internal CA and public ACME. Other
	// entrypoint changes are applied live.
	{entrypointsSetting, func(c Config) any {
		return []any{effectiveProxyHTTPPort(c), effectiveProxyTLSPort(c), effectiveHTTP01Port(c), hasTLSCapableEntrypoint(c)}
	}},
	{"volumes", func(c Config) any { return c.Volumes }},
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
	{"images.prune.enabled", func(c Config) any { return c.Images.Prune.Enabled }},
	{"images.prune.schedule", func(c Config) any { return c.Images.Prune.Schedule }},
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
		if !settingsEqual(reflect.ValueOf(setting.value(startup)), reflect.ValueOf(setting.value(next))) {
			keys = append(keys, setting.key)
		}
	}
	return keys
}

// settingsEqual is reflect.DeepEqual for config values, except that an absent
// list or table equals an empty one at every depth.
func settingsEqual(a, b reflect.Value) bool {
	if !a.IsValid() || !b.IsValid() || a.Type() != b.Type() {
		return !a.IsValid() && !b.IsValid()
	}
	switch a.Kind() {
	case reflect.Slice, reflect.Array:
		return listsEqual(a, b)
	case reflect.Map:
		return tablesEqual(a, b)
	case reflect.Struct:
		return fieldsEqual(a, b)
	case reflect.Pointer, reflect.Interface:
		if a.IsNil() || b.IsNil() {
			return a.IsNil() == b.IsNil()
		}
		return settingsEqual(a.Elem(), b.Elem())
	default:
		return a.Equal(b)
	}
}

func listsEqual(a, b reflect.Value) bool {
	if a.Len() != b.Len() {
		return false
	}
	for i := range a.Len() {
		if !settingsEqual(a.Index(i), b.Index(i)) {
			return false
		}
	}
	return true
}

func tablesEqual(a, b reflect.Value) bool {
	if a.Len() != b.Len() {
		return false
	}
	for entries := a.MapRange(); entries.Next(); {
		if !settingsEqual(entries.Value(), b.MapIndex(entries.Key())) {
			return false
		}
	}
	return true
}

func fieldsEqual(a, b reflect.Value) bool {
	for i := range a.NumField() {
		if !settingsEqual(a.Field(i), b.Field(i)) {
			return false
		}
	}
	return true
}
