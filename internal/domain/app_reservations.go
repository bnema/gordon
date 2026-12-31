package domain

import (
	"fmt"
	"sort"
	"strings"
)

// Reservation protos for names on shared networks. Their Host is
// "<network>/<name>" and they hold no port.
const (
	// reservationProtoDNS is a name a service publishes on a shared network.
	reservationProtoDNS = "dns"
	// reservationProtoDNSPrivate protects an app's own short service name on
	// a network it joins: another app publishing that name would answer for
	// it while the service is down. Apps may hold the same one.
	reservationProtoDNSPrivate = "dns-private"
)

// ReservationsFor computes the global listener and shared-network name claims
// for a normalized spec. It is the single owner of reservation derivation; the apps and
// deployment use cases delegate to it. Only effective-public HTTP
// interfaces claim a host: internal interfaces are never published, so
// they hold no global listener reservation.
func ReservationsFor(spec AppSpec) []AppListenerReservation {
	reservations := nameReservations(spec)
	for _, svc := range spec.Services {
		for _, h := range svc.HTTP {
			if !h.IsPublic() {
				continue
			}
			reservations = append(reservations, AppListenerReservation{
				Proto:   "http",
				Host:    h.Host,
				Service: svc.Name,
				App:     spec.Name,
			})
		}
		for _, t := range svc.TCP {
			host, port, err := ParsePublish(t.Publish)
			if err != nil {
				continue
			}
			reservations = append(reservations, AppListenerReservation{
				Proto:   "tcp",
				IP:      reservationIP(host),
				Port:    port,
				Service: svc.Name,
				App:     spec.Name,
			})
		}
		for _, u := range svc.UDP {
			host, port, err := ParsePublish(u.Publish)
			if err != nil {
				continue
			}
			reservations = append(reservations, AppListenerReservation{
				Proto:   "udp",
				IP:      reservationIP(host),
				Port:    port,
				Service: svc.Name,
				App:     spec.Name,
			})
		}
	}
	sortReservations(reservations)
	return reservations
}

// sortReservations puts claims in a deterministic order.
func sortReservations(reservations []AppListenerReservation) {
	sort.Slice(reservations, func(i, j int) bool {
		if reservations[i].Proto != reservations[j].Proto {
			return reservations[i].Proto < reservations[j].Proto
		}
		if reservations[i].Host != reservations[j].Host {
			return reservations[i].Host < reservations[j].Host
		}
		if reservations[i].Port != reservations[j].Port {
			return reservations[i].Port < reservations[j].Port
		}
		if reservations[i].IP != reservations[j].IP {
			return reservations[i].IP < reservations[j].IP
		}
		return reservations[i].Service < reservations[j].Service
	})
}

// nameReservations claims the names published on each joined network, and the
// app's short service names on it, enrolled or not. Memberships come from
// AppServiceSharedNetworks, as for the containers: older stored revisions may
// hold several blocks for one network.
func nameReservations(spec AppSpec) []AppListenerReservation {
	var reservations []AppListenerReservation
	claim := func(proto, network, name, service string) {
		reservations = append(reservations, nameReservation(proto, spec.Name, network, name, service))
	}
	members := map[string]struct{}{}
	networks := map[string]struct{}{}
	for _, membership := range spec.Networks {
		networks[membership.Network] = struct{}{}
		for _, service := range membership.Services {
			members[service] = struct{}{}
		}
	}
	for service := range members {
		for _, membership := range AppServiceSharedNetworks(spec, service) {
			for _, name := range SharedNetworkNames(spec.Name, service, membership) {
				claim(reservationProtoDNS, membership.Network, name, service)
			}
		}
	}
	for network := range networks {
		for _, svc := range spec.Services {
			claim(reservationProtoDNSPrivate, network, svc.Name, svc.Name)
		}
	}
	return reservations
}

// ActiveReservations returns the claims of the services and shared networks an
// app actually runs, which can differ from its desired manifest until it is deployed.
func ActiveReservations(active AppActive) []AppListenerReservation {
	spec := AppSpec{Name: active.App, Networks: active.Networks}
	for name, svc := range active.Services {
		service := svc.Spec
		service.Name = name
		spec.Services = append(spec.Services, service)
	}
	return ReservationsFor(spec)
}

// RunningNameReservations returns the shared-network name claims of one
// running service according to the revision that created its container. ACTIVE
// records shared networks only once the whole app converged, so a partly
// deployed app publishes names that ActiveReservations does not see.
func RunningNameReservations(active AppActive, service string, revision AppSpec) []AppListenerReservation {
	services := map[string]struct{}{}
	for name := range active.Services {
		services[name] = struct{}{}
	}
	for _, svc := range revision.Services {
		services[svc.Name] = struct{}{}
	}
	var reservations []AppListenerReservation
	for _, membership := range AppServiceSharedNetworks(revision, service) {
		for _, name := range SharedNetworkNames(active.App, service, membership) {
			reservations = append(reservations, nameReservation(reservationProtoDNS, active.App, membership.Network, name, service))
		}
		for name := range services {
			reservations = append(reservations, nameReservation(reservationProtoDNSPrivate, active.App, membership.Network, name, name))
		}
	}
	sortReservations(reservations)
	return reservations
}

func nameReservation(proto, app, network, name, service string) AppListenerReservation {
	return AppListenerReservation{Proto: proto, Host: network + "/" + name, Service: service, App: app}
}

// reservationIP maps an empty publish host to the wildcard entry.
func reservationIP(host string) string {
	if host == "" {
		return "dual"
	}
	return host
}

// CheckReservations validates a candidate reservation set against the
// global checkpoint plus wildcard-aware overlay rules. Same-app entries
// in existing are retained until withdrawal, so the candidate's own app
// entries never self-conflict. Intra-candidate claims overlap like
// cross-app claims: a wildcard L4 bind collides with a specific bind on
// the same proto and port.
func CheckReservations(existing []AppListenerReservation, candidate []AppListenerReservation, app string) error {
	// Duplicate and overlapping claims within the candidate itself.
	for i, res := range candidate {
		for _, other := range candidate[:i] {
			if ReservationsOverlap(res, other) {
				return fmt.Errorf(
					"%w: %s claims %s twice (service %s vs %s)",
					ErrAppReservationConflict,
					app, describeReservation(res), other.Service, res.Service,
				)
			}
		}
	}
	for _, res := range candidate {
		for _, other := range existing {
			if other.App == app {
				continue
			}
			if ReservationsOverlap(res, other) {
				return fmt.Errorf(
					"%w: %s/%s conflicts with %s/%s on %s",
					ErrAppReservationConflict,
					app, res.Service, other.App, other.Service, describeReservation(res),
				)
			}
		}
	}
	return nil
}

// ReservationsOverlap reports wildcard/specific conflicts within one
// proto namespace, and conflicts between shared-network names.
func ReservationsOverlap(a, b AppListenerReservation) bool {
	if isNameReservation(a) || isNameReservation(b) {
		return namesOverlap(a, b)
	}
	if a.Proto != b.Proto {
		return false
	}
	if a.Proto == "http" {
		return a.Host == b.Host
	}
	if a.Port != b.Port {
		return false
	}
	if IsReservationWildcard(a.IP) || IsReservationWildcard(b.IP) {
		return true
	}
	return a.IP == b.IP
}

func isNameReservation(res AppListenerReservation) bool {
	return res.Proto == reservationProtoDNS || res.Proto == reservationProtoDNSPrivate
}

// namesOverlap reports whether two claims make one network name ambiguous. A
// published name is exclusive, also against another app's short name. Short
// names never conflict with each other.
func namesOverlap(a, b AppListenerReservation) bool {
	if !isNameReservation(a) || !isNameReservation(b) || a.Host != b.Host {
		return false
	}
	if a.Proto == b.Proto {
		return a.Proto == reservationProtoDNS
	}
	return a.App != b.App
}

// IsReservationWildcard matches wildcard and dual-family entries.
func IsReservationWildcard(ip string) bool {
	return ip == "" || ip == "0.0.0.0" || ip == "::" || ip == "dual"
}

// describeReservation renders a human-readable claim.
func describeReservation(res AppListenerReservation) string {
	if res.Proto == "http" {
		return "http://" + res.Host
	}
	if isNameReservation(res) {
		// Names hold no "/", so the last one ends the network name.
		split := strings.LastIndex(res.Host, "/")
		return fmt.Sprintf("name %q on shared network %q", res.Host[split+1:], res.Host[:max(split, 0)])
	}
	return fmt.Sprintf("%s://%s:%d", res.Proto, res.IP, res.Port)
}
