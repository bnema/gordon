package app

import (
	"net/netip"
	"slices"
	"strings"

	"github.com/bnema/gordon/internal/domain"
	"github.com/bnema/gordon/internal/usecase/traffic"
)

// installationInterfaces lists the hosts and entrypoints cfg owns, which no
// app may claim.
func installationInterfaces(cfg Config, external map[string]string) *domain.InstallationInterfaces {
	listeners := make(map[string]domain.EntryPointListener, len(cfg.EntryPoints))
	for name, entry := range cfg.EntryPoints {
		listeners[name] = domain.EntryPointListener{Address: entry.Address, Protocol: entry.Protocol}
	}
	owned := domain.NewInstallationInterfaces(listeners)
	for host := range external {
		owned.OwnHost(host, "external_routes")
	}
	for _, host := range cfg.Server.LegacyRegistryDomains {
		owned.OwnHost(host, "server.legacy_registry_domains")
	}
	owned.OwnHost(cfg.Server.RegistryDomain, "server.registry_domain")
	owned.OwnHost(cfg.Server.CIDomain, "server.ci_domain")
	owned.OwnHost(cfg.Server.GordonDomain, "server.gordon_domain")

	if _, err := traffic.AppHostEntryPoint(cfg.EntryPoints); err != nil {
		owned.RefuseAppHosts(err)
	}

	// A passthrough name shadows an app host on every entrypoint that serves
	// hosts.
	for _, router := range cfg.Traffic.TLS.Routers {
		if traffic.ServesHTTPRoutes(cfg.EntryPoints, router.EntryPoint) {
			owned.OwnPassthroughSNI(router.SNI, router.Name)
		}
	}
	for _, router := range slices.Concat(cfg.Traffic.TCP.Routers, cfg.Traffic.UDP.Routers) {
		owned.OwnEntryPoint(router.EntryPoint, router.Name)
	}
	return owned
}

func (svc *services) publishInstallation(cfg Config) {
	svc.installation.Store(installationInterfaces(cfg, cfg.externalRoutes(svc.externalRoutes)))
}

func (svc *services) externalRoutes() map[string]string {
	if svc.configSvc == nil {
		return nil
	}
	return svc.configSvc.GetExternalRoutes()
}

// sourceLimitExemptions adds the known proxies to the configured exemptions:
// each of their addresses carries the connections of many clients.
func sourceLimitExemptions(cfg Config) []string {
	exempt := slices.Clone(cfg.Traffic.SourceLimitExempt)
	for _, proxy := range slices.Concat(cfg.API.RateLimit.TrustedProxies, cfg.Server.ProxyAllowedIPs) {
		proxy = strings.TrimSpace(proxy)
		// These settings ignore malformed entries.
		if _, err := netip.ParsePrefix(proxy); err == nil {
			exempt = append(exempt, proxy)
		} else if _, err := netip.ParseAddr(proxy); err == nil {
			exempt = append(exempt, proxy)
		}
	}
	return exempt
}
