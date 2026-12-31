package domain

import (
	"errors"
	"fmt"
	"net"
	"strings"
)

// InstallationInterfaces are the hosts and entrypoints the installation config
// owns. An app may not claim them: the traffic graph would be ambiguous, or
// the app would receive requests meant for Gordon itself.
type InstallationInterfaces struct {
	hosts       map[string]string // canonical host -> owning setting
	passthrough map[string]string // TLS passthrough SNI, may be a wildcard
	listeners   map[string]EntryPointListener
	routers     map[string]string // entrypoint -> configured L4 router
	noAppHosts  error             // why no app host can be served
}

// NewInstallationInterfaces starts from the configured entrypoints.
func NewInstallationInterfaces(listeners map[string]EntryPointListener) *InstallationInterfaces {
	return &InstallationInterfaces{
		hosts:       map[string]string{},
		passthrough: map[string]string{},
		listeners:   listeners,
		routers:     map[string]string{},
	}
}

// OwnHost records a host owned by a config setting. A port is ignored.
func (i *InstallationInterfaces) OwnHost(host, setting string) {
	if name, _, err := net.SplitHostPort(strings.TrimSpace(host)); err == nil {
		host = name
	}
	if host = normalizeHost(host); host != "" {
		i.hosts[host] = setting
	}
}

// OwnPassthroughSNI records a TLS passthrough name on the entrypoint that
// serves app hosts.
func (i *InstallationInterfaces) OwnPassthroughSNI(sni, router string) {
	if sni = normalizeHost(sni); sni != "" {
		i.passthrough[sni] = router
	}
}

// OwnEntryPoint records the configured L4 router of an entrypoint.
func (i *InstallationInterfaces) OwnEntryPoint(entryPoint, router string) {
	i.routers[entryPoint] = router
}

// RefuseAppHosts records that no entrypoint can serve app hosts, and why.
func (i *InstallationInterfaces) RefuseAppHosts(reason error) {
	i.noAppHosts = reason
}

// CheckAppHosts refuses every app host when no entrypoint can serve them.
func (i *InstallationInterfaces) CheckAppHosts() error {
	if i == nil || i.noAppHosts == nil {
		return nil
	}
	return fmt.Errorf("%w: %w", ErrInvalidAppSpec, i.noAppHosts)
}

// CheckHost refuses a host the installation owns.
func (i *InstallationInterfaces) CheckHost(host string) error {
	if i == nil {
		return nil
	}
	host = normalizeHost(host)
	if setting, ok := i.hosts[host]; ok {
		return fmt.Errorf("%w: host %q belongs to %s in the installation config", ErrAppReservationConflict, host, setting)
	}
	router, ok := i.passthrough[host]
	if !ok {
		if wildcard := matchingWildcardSNI(host, i.passthrough); wildcard != "" {
			router, ok = i.passthrough[wildcard], true
		}
	}
	if ok {
		return fmt.Errorf("%w: host %q belongs to TLS passthrough router %q in the installation config", ErrAppReservationConflict, host, router)
	}
	return nil
}

// CheckPublish refuses a TCP or UDP interface that does not match its
// entrypoint, or whose entrypoint already has a configured router.
func (i *InstallationInterfaces) CheckPublish(entryPoint, publish string, transport NetworkProtocol) error {
	if i == nil {
		return nil
	}
	listener, ok := i.listeners[entryPoint]
	if !ok {
		return fmt.Errorf("%w: %s interface references unknown entrypoint %q", ErrInvalidAppSpec, transport, entryPoint)
	}
	if err := ValidatePublishForListener(publish, transport, listener, entryPoint); err != nil {
		return err
	}
	if router, ok := i.routers[entryPoint]; ok {
		return fmt.Errorf("%w: entrypoint %q belongs to router %q in the installation config", ErrAppReservationConflict, entryPoint, router)
	}
	return nil
}

// CheckSpec refuses an app that claims an interface of the installation.
func (i *InstallationInterfaces) CheckSpec(spec AppSpec) error {
	if i == nil {
		return nil
	}
	for _, svc := range spec.Services {
		for _, h := range svc.HTTP {
			if !h.IsPublic() {
				continue
			}
			if err := errors.Join(i.CheckAppHosts(), i.CheckHost(h.Host)); err != nil {
				return fmt.Errorf("service %q: %w", svc.Name, err)
			}
		}
		for _, t := range svc.TCP {
			if err := i.CheckPublish(t.Entrypoint, t.Publish, NetworkProtocolTCP); err != nil {
				return fmt.Errorf("service %q: %w", svc.Name, err)
			}
		}
		for _, u := range svc.UDP {
			if err := i.CheckPublish(u.Entrypoint, u.Publish, NetworkProtocolUDP); err != nil {
				return fmt.Errorf("service %q: %w", svc.Name, err)
			}
		}
	}
	return nil
}
