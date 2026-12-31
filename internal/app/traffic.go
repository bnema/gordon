package app

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"bnema.dev/zerowrap"

	trafficadapter "github.com/bnema/gordon/internal/adapters/in/traffic"
	"github.com/bnema/gordon/internal/boundaries/in"
	"github.com/bnema/gordon/internal/boundaries/out"
	"github.com/bnema/gordon/internal/domain"
	"github.com/bnema/gordon/internal/usecase/apptraffic"
	servicecfg "github.com/bnema/gordon/internal/usecase/services"
	trafficbuilder "github.com/bnema/gordon/internal/usecase/traffic"
)

// appHostRoutes adapts ACTIVE-derived hosts to the traffic builder's
// route input: host-only entries, Image explicitly unused (no app
// meaning). Stopped-intent and unresolved hosts never reach the graph.
type appHostRoutes interface {
	AppHosts() []out.AppHost
	L4Entries() []apptraffic.RouteEntry
}

func applyTrafficRuntimeConfig(ctx context.Context, manager *trafficadapter.Manager, cfg Config, configSvc in.ConfigService, hosts appHostRoutes) error {
	if manager == nil || configSvc == nil {
		return nil
	}
	standaloneServices, err := servicecfg.ToDomain(cfg.Services)
	if err != nil {
		return fmt.Errorf("convert standalone service config: %w", err)
	}
	trafficCfg := cfg.Traffic
	trafficCfg.SourceLimitExempt = sourceLimitExemptions(cfg)
	graph, err := trafficbuilder.Build(trafficbuilder.Input{
		EntryPoints:     cfg.EntryPoints,
		Traffic:         trafficCfg,
		Routes:          appHostDomainRoutes(hosts),
		ExternalRoutes:  cfg.externalRoutes(configSvc.GetExternalRoutes),
		NetworkServices: cfg.NetworkServices,
		Services:        standaloneServices,
		ManagementHosts: servedManagementHosts(cfg),
	})
	if err != nil {
		return fmt.Errorf("build traffic graph: %w", err)
	}
	if err := addAppL4Routes(ctx, &graph, hosts); err != nil {
		return fmt.Errorf("add app L4 routes: %w", err)
	}
	owned, err := trafficRuntimeGraph(graph)
	if err != nil {
		return fmt.Errorf("filter traffic graph for runtime ownership: %w", err)
	}
	if err := manager.Apply(ctx, &owned); err != nil {
		return fmt.Errorf("apply traffic graph: %w", err)
	}
	return nil
}

// servedManagementHosts lists the management hosts the proxy answers: the
// registry domain, which also carries the admin API, and the CI domain. Legacy
// registry domains are not served, and neither is the registry domain while
// authentication is disabled.
func servedManagementHosts(cfg Config) []string {
	hosts := []string{cfg.Server.CIDomain}
	if cfg.Auth.Enabled {
		registryDomain, _ := resolveRegistryDomains(cfg)
		hosts = append(hosts, registryDomain)
	}
	return hosts
}

// addAppL4Routes adds the app TCP and UDP routes to the configured graph. An
// entry that would make the graph invalid is left out and logged: one app must
// not block routing changes for every other one.
func addAppL4Routes(ctx context.Context, graph *domain.TrafficGraph, routes appHostRoutes) error {
	if routes == nil {
		return nil
	}
	entrypointAddress := make(map[string]string, len(graph.EntryPoints))
	for _, entryPoint := range graph.EntryPoints {
		entrypointAddress[entryPoint.Name] = entryPoint.Address
	}
	log := zerowrap.FromCtx(ctx)
	for _, entry := range routes.L4Entries() {
		if err := addAppL4Route(graph, entrypointAddress, entry); err != nil {
			log.Warn().Err(err).Str("app", entry.App).Str("service", entry.Service).Str("router", entry.RouterName).
				Msg("app L4 interface is not routed")
		}
	}
	return graph.Validate()
}

// addAppL4Route adds one entry, or leaves the graph unchanged and says why.
func addAppL4Route(graph *domain.TrafficGraph, entrypointAddress map[string]string, entry apptraffic.RouteEntry) error {
	protocol := domain.RouterProtocolTCP
	backendProtocol := domain.NetworkProtocolTCP
	if entry.Kind == "udp" {
		protocol = domain.RouterProtocolUDP
		backendProtocol = domain.NetworkProtocolUDP
	}
	if !entry.Backend.Resolved() && !entry.Held() {
		return fmt.Errorf("app L4 route %q has no resolved backend", entry.RouterName)
	}
	// The declared bind must be the listener this router actually attaches
	// to: the runtime binds the entrypoint address, so a narrower declaration
	// must have been rejected earlier, never silently widened here.
	address, ok := entrypointAddress[entry.Entrypoint]
	if !ok {
		return fmt.Errorf("app L4 route %q references entrypoint %q absent from the traffic graph", entry.RouterName, entry.Entrypoint)
	}
	listenerHost, listenerPort, err := domain.SplitListenerAddress(address)
	if err != nil {
		return fmt.Errorf("app L4 entrypoint %q has invalid listener address %q: %w", entry.Entrypoint, address, err)
	}
	if listenerPort != entry.BindPort || domain.CanonicalBindHost(listenerHost) != domain.CanonicalBindHost(entry.BindIP) {
		return fmt.Errorf(
			"app L4 route %q declares bind %s:%d but entrypoint %q binds %s",
			entry.RouterName, entry.BindIP, entry.BindPort, entry.Entrypoint, address,
		)
	}
	serviceName := appL4ServiceName(entry)
	candidate := *graph
	candidate.Routers = append(slices.Clip(graph.Routers), domain.TrafficRouter{
		Name: entry.RouterName, EntryPoint: entry.Entrypoint,
		Protocol: protocol, Service: serviceName,
	})
	candidate.Services = append(slices.Clip(graph.Services), appL4Service(entry, serviceName, backendProtocol))
	// Covers name collisions with configured routers and services, a second
	// router on one entrypoint, and a protocol or backend mismatch.
	if err := candidate.Validate(); err != nil {
		return err
	}
	*graph = candidate
	return nil
}

// appL4ServiceName returns service:<app>/<service>:<kind>-<port>-<entrypoint>.
// The service-ref grammar forbids a colon in the last part, and entrypoint
// names are free-form, so colons are escaped.
func appL4ServiceName(entry apptraffic.RouteEntry) string {
	entrypoint := strings.NewReplacer("%", "%25", ":", "%3A").Replace(entry.Entrypoint)
	return fmt.Sprintf("service:%s/%s:%s-%d-%s", entry.App, entry.Service, entry.Kind, entry.Backend.ContainerPort, entrypoint)
}

func appL4Service(entry apptraffic.RouteEntry, serviceName string, backendProtocol domain.NetworkProtocol) domain.TrafficService {
	service := domain.TrafficService{
		Name: serviceName,
		Backends: []domain.TrafficBackend{{
			Name: entry.App + "--" + entry.Service,
			Host: entry.Backend.Host, Port: entry.Backend.Port, Protocol: backendProtocol,
		}},
	}
	if entry.Held() {
		service.Backends = nil
		service.HoldUntil = entry.HoldUntil
	}
	return service
}

// appHostDomainRoutes maps served hosts to builder route inputs.
func appHostDomainRoutes(hosts appHostRoutes) []domain.Route {
	if hosts == nil {
		return nil
	}
	appHosts := hosts.AppHosts()
	routes := make([]domain.Route, 0, len(appHosts))
	for _, h := range appHosts {
		routes = append(routes, domain.Route{Domain: h.Host})
	}
	return routes
}

func trafficRuntimeGraph(graph domain.TrafficGraph) (domain.TrafficGraph, error) {
	ownedEntryPoints := map[string]struct{}{}
	filtered := domain.TrafficGraph{Options: graph.Options}
	for _, entryPoint := range graph.EntryPoints {
		if trafficManagerOwnsEntryPoint(entryPoint) {
			filtered.EntryPoints = append(filtered.EntryPoints, entryPoint)
			ownedEntryPoints[entryPoint.Name] = struct{}{}
		}
	}

	usedServices := map[string]struct{}{}
	for _, router := range graph.Routers {
		if _, ok := ownedEntryPoints[router.EntryPoint]; !ok {
			if trafficManagerRouterProtocol(router.Protocol) {
				return domain.TrafficGraph{}, fmt.Errorf("traffic router %q targets entrypoint %q, which is not owned by the traffic manager", router.Name, router.EntryPoint)
			}
			continue
		}
		filtered.Routers = append(filtered.Routers, router)
		usedServices[router.Service] = struct{}{}
	}
	for _, service := range graph.Services {
		if _, ok := usedServices[service.Name]; ok {
			filtered.Services = append(filtered.Services, service)
		}
	}
	return filtered, nil
}

func trafficManagerRouterProtocol(protocol domain.RouterProtocol) bool {
	switch protocol {
	case domain.RouterProtocolTCP, domain.RouterProtocolUDP, domain.RouterProtocolTLSPassthrough:
		return true
	default:
		return false
	}
}

func trafficManagerOwnsEntryPoint(entryPoint domain.EntryPoint) bool {
	switch entryPoint.Protocol {
	case domain.EntryPointProtocolTLSMux, domain.EntryPointProtocolSmartTCP, domain.EntryPointProtocolTCP, domain.EntryPointProtocolUDP:
		return true
	default:
		return false
	}
}
