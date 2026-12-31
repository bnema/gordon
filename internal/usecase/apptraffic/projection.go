// Package apptraffic projects active app definitions into traffic
// snapshot entries consumed by the traffic manager.
package apptraffic

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/bnema/gordon/internal/domain"
)

// EntrypointPolicy is the installation policy inherited by generated
// listeners: the canonical public bind, trusted CIDRs, raw-fallback
// behavior, and transport limits. The code never reads installation
// config; the caller supplies it.
type EntrypointPolicy struct {
	Name                    string
	Address                 string
	Protocol                domain.EntryPointProtocol
	TrustedCIDRs            []string
	RawFallback             string
	RawFallbackTrustedCIDRs []string
	AllowPublicRawFallback  bool
}

// listener projects the policy to the domain listener contract used for
// exact publish compatibility checks.
func (p EntrypointPolicy) listener() domain.EntryPointListener {
	return domain.EntryPointListener{Address: p.Address, Protocol: p.Protocol}
}

// RouteEntry is one projected traffic entry.
type RouteEntry struct {
	// Kind is http, tcp, or udp.
	Kind string
	// RouterName is the deterministic generated router name.
	RouterName string
	// Entrypoint names the installation entrypoint (empty for http).
	Entrypoint string
	// Host is the canonical HTTP host (http only).
	Host string
	// BindIP and BindPort are the literal public bind (tcp/udp only).
	BindIP   string
	BindPort int
	// TLSMode is auto, always, or never (http only).
	TLSMode string
	// App and Service identify the owning workload.
	App     string
	Service string
	// Backend is the resolved loopback endpoint for the interface's
	// container port. Zero when unbound (proxy fails closed).
	Backend   domain.AppBackend
	HoldUntil time.Time
}

// Held reports whether an unresolved entry carries a handover hold.
func (e RouteEntry) Held() bool { return !e.HoldUntil.IsZero() && !e.Backend.Resolved() }

// Project maps one app's active definitions to traffic entries.
// Entrypoints supplies installation policy by name; unknown entrypoint references are validation errors.
// Loopback endpoints resolve from each service's recorded backend binds;
// services without a recorded bind for an interface port project with an
// empty BackendHost (proxy fails closed).
//
// An invalid interface is left out and reported in the joined error, which
// comes with the entries of all the valid ones. A caller that validates an app
// must treat any error as a refusal.
func Project(app string, active domain.AppActive, entrypoints map[string]EntrypointPolicy, holds HoldSource) ([]RouteEntry, error) {
	if active.App != "" && active.App != app {
		return nil, fmt.Errorf("%w: projection for %q got active state of %q", domain.ErrAppTrafficProjection, app, active.App)
	}
	var entries []RouteEntry
	var invalid []error
	for _, name := range slices.Sorted(maps.Keys(active.Services)) {
		svcEntries, err := projectService(app, name, active.Services[name], entrypoints, holds)
		if err != nil {
			invalid = append(invalid, err)
		}
		entries = append(entries, svcEntries...)
	}
	sort.SliceStable(entries, func(i, j int) bool {
		if entries[i].RouterName != entries[j].RouterName {
			return entries[i].RouterName < entries[j].RouterName
		}
		return entries[i].Backend.ContainerPort < entries[j].Backend.ContainerPort
	})
	return entries, errors.Join(invalid...)
}

// projectService maps one effective service to entries. Endpoints
// resolve from the recorded backend binds; missing binds stay empty
// (proxy fails closed, never falls back to container IPs).
func projectService(app, name string, eff domain.AppEffectiveService, entrypoints map[string]EntrypointPolicy, holds HoldSource) ([]RouteEntry, error) {
	spec := eff.Spec
	spec.Name = name
	var entries []RouteEntry
	for _, h := range spec.HTTP {
		// Internal HTTP is reachable only from the app private network: it
		// is never routed, so it must not project a traffic entry or a
		// certificate host. Fail closed by skipping it entirely.
		if !h.IsPublic() {
			continue
		}
		entries = append(entries, RouteEntry{
			Kind:       "http",
			RouterName: "app-" + app + "--" + spec.Name + "--http-" + sanitizeHost(h.Host),
			Host:       h.Host,
			TLSMode:    h.TLS,
			App:        app,
			Service:    spec.Name,
			Backend:    eff.BackendFor(h.Port),
		})
	}
	var invalid []error
	for _, t := range spec.TCP {
		entry, err := projectL4(app, spec.Name, domain.NetworkProtocolTCP, t.Entrypoint, t.Publish, t.Port, entrypoints)
		if err != nil {
			invalid = append(invalid, err)
			continue
		}
		entry.Backend = eff.BackendFor(t.Port)
		entries = append(entries, entry)
	}
	for _, u := range spec.UDP {
		entry, err := projectL4(app, spec.Name, domain.NetworkProtocolUDP, u.Entrypoint, u.Publish, u.Port, entrypoints)
		if err != nil {
			invalid = append(invalid, err)
			continue
		}
		entry.Backend = eff.BackendForProtocol(u.Port, domain.NetworkProtocolUDP)
		entries = append(entries, entry)
	}
	applyHolds(entries, app, name, holds)
	return entries, errors.Join(invalid...)
}

// projectL4 maps one TCP or UDP interface to an entry without its backend.
// The entrypoint is part of the router name: one container port may be
// declared on several entrypoints. App and service names cannot contain "/",
// so the name stays unambiguous whatever the entrypoint is called.
func projectL4(app, service string, transport domain.NetworkProtocol, entrypoint, publish string, containerPort int, entrypoints map[string]EntrypointPolicy) (RouteEntry, error) {
	kind := string(transport)
	policy, err := lookupEntrypoint(entrypoints, entrypoint, service, kind)
	if err != nil {
		return RouteEntry{}, err
	}
	host, port, err := domain.ParsePublish(publish)
	if err == nil {
		err = domain.ValidatePublishForListener(publish, transport, policy.listener(), entrypoint)
	}
	if err != nil {
		return RouteEntry{}, fmt.Errorf("%w: service %q %s interface on port %d: %w", domain.ErrAppTrafficProjection, service, kind, containerPort, err)
	}
	return RouteEntry{
		Kind:       kind,
		RouterName: "app-" + app + "/" + service + "/" + kind + "-" + itoa(containerPort) + "-" + entrypoint,
		Entrypoint: entrypoint,
		BindIP:     host,
		BindPort:   port,
		App:        app,
		Service:    service,
	}, nil
}

func applyHolds(entries []RouteEntry, app, name string, holds HoldSource) {
	if holds == nil {
		return
	}
	until, ok := holds.Until(app, name)
	if !ok {
		return
	}
	for i := range entries {
		e := &entries[i]
		if e.Kind != "udp" && !e.Backend.Resolved() {
			e.HoldUntil = until
		}
	}
}

// lookupEntrypoint resolves a named installation entrypoint.
func lookupEntrypoint(entrypoints map[string]EntrypointPolicy, name, service, kind string) (EntrypointPolicy, error) {
	policy, ok := entrypoints[name]
	if !ok {
		return EntrypointPolicy{}, fmt.Errorf(
			"%w: service %q %s references unknown entrypoint %q",
			domain.ErrAppTrafficProjection, service, kind, name,
		)
	}
	return policy, nil
}

// sanitizeHost maps a hostname to a router-name fragment.
func sanitizeHost(host string) string {
	fragment := strings.ReplaceAll(host, ".", "-")
	fragment = strings.ReplaceAll(fragment, ":", "-")
	return strings.ReplaceAll(fragment, "/", "-")
}

// itoa formats a port number.
func itoa(n int) string {
	return strconv.Itoa(n)
}
