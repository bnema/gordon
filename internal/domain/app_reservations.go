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
//
// shortNamed collects the networks whose short names an earlier call already
// returned: they are the same for every service, so they are left out.
func RunningNameReservations(active AppActive, service string, revision AppSpec, shortNamed map[string]struct{}) []AppListenerReservation {
	var reservations []AppListenerReservation
	for _, membership := range AppServiceSharedNetworks(revision, service) {
		for _, name := range SharedNetworkNames(active.App, service, membership) {
			reservations = append(reservations, nameReservation(reservationProtoDNS, active.App, membership.Network, name, service))
		}
		if _, ok := shortNamed[membership.Network]; ok {
			continue
		}
		shortNamed[membership.Network] = struct{}{}
		// Short names of running services only: the revision may still
		// declare removed ones, and the desired spec claims the others.
		for name := range active.Services {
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
// the same proto and port. The error names the first candidate claim with a
// conflict and the first claim it conflicts with.
func CheckReservations(existing []AppListenerReservation, candidate []AppListenerReservation, app string) error {
	// Duplicate and overlapping claims within the candidate itself.
	own := newClaimIndex(candidate)
	for i, res := range candidate {
		if j, ok := own.firstOverlap(res); ok {
			return fmt.Errorf(
				"%w: %s claims %s twice (service %s vs %s)",
				ErrAppReservationConflict,
				app, describeReservation(res), candidate[j].Service, res.Service,
			)
		}
		own.add(i)
	}
	others := newClaimIndex(existing)
	for i, other := range existing {
		if other.App != app {
			others.add(i)
		}
	}
	for _, res := range candidate {
		if j, ok := others.firstOverlap(res); ok {
			return fmt.Errorf(
				"%w: %s/%s conflicts with %s/%s on %s",
				ErrAppReservationConflict,
				app, res.Service, existing[j].App, existing[j].Service, describeReservation(res),
			)
		}
	}
	return nil
}

// claimKey groups the claims that can overlap one another.
type claimKey struct {
	proto string
	host  string
	port  int
	// ip is empty for the wildcard binds of a port.
	ip string
	// every covers all binds of a port, which a wildcard bind overlaps.
	every bool
}

// claimIndex finds the claims that ReservationsOverlap would match without
// comparing every pair. For each key it keeps the first claim added, and the
// first one of another app, which is all the name rules need.
type claimIndex struct {
	claims   []AppListenerReservation
	first    map[claimKey]int
	otherApp map[claimKey]int
}

func newClaimIndex(claims []AppListenerReservation) *claimIndex {
	return &claimIndex{claims: claims, first: map[claimKey]int{}, otherApp: map[claimKey]int{}}
}

// add indexes claims[i]. Claims must be added in increasing order.
func (x *claimIndex) add(i int) {
	res := x.claims[i]
	if isNameReservation(res) || res.Proto == "http" {
		x.put(claimKey{proto: res.Proto, host: res.Host}, i)
		return
	}
	x.put(claimKey{proto: res.Proto, port: res.Port, every: true}, i)
	x.put(bindKey(res), i)
}

func (x *claimIndex) put(key claimKey, i int) {
	first, ok := x.first[key]
	if !ok {
		x.first[key] = i
		return
	}
	if _, ok := x.otherApp[key]; !ok && x.claims[first].App != x.claims[i].App {
		x.otherApp[key] = i
	}
}

// firstOverlap returns the lowest indexed claim that overlaps res.
func (x *claimIndex) firstOverlap(res AppListenerReservation) (int, bool) {
	switch {
	case res.Proto == reservationProtoDNS:
		published := x.lowest(claimKey{proto: reservationProtoDNS, host: res.Host})
		short := x.ofAnotherApp(claimKey{proto: reservationProtoDNSPrivate, host: res.Host}, res.App)
		return earliest(published, short)
	case res.Proto == reservationProtoDNSPrivate:
		return earliest(x.ofAnotherApp(claimKey{proto: reservationProtoDNS, host: res.Host}, res.App), -1)
	case res.Proto == "http":
		return earliest(x.lowest(claimKey{proto: res.Proto, host: res.Host}), -1)
	case IsReservationWildcard(res.IP):
		return earliest(x.lowest(claimKey{proto: res.Proto, port: res.Port, every: true}), -1)
	default:
		wildcard := x.lowest(claimKey{proto: res.Proto, port: res.Port})
		return earliest(wildcard, x.lowest(bindKey(res)))
	}
}

// lowest returns the first claim of a key, or -1.
func (x *claimIndex) lowest(key claimKey) int {
	if i, ok := x.first[key]; ok {
		return i
	}
	return -1
}

// ofAnotherApp returns the first claim of a key held by another app, or -1.
func (x *claimIndex) ofAnotherApp(key claimKey, app string) int {
	i := x.lowest(key)
	if i < 0 || x.claims[i].App != app {
		return i
	}
	if other, ok := x.otherApp[key]; ok {
		return other
	}
	return -1
}

// earliest returns the lower of two claim positions, ignoring -1.
func earliest(a, b int) (int, bool) {
	if a < 0 || (b >= 0 && b < a) {
		a = b
	}
	return a, a >= 0
}

func bindKey(res AppListenerReservation) claimKey {
	key := claimKey{proto: res.Proto, port: res.Port}
	if !IsReservationWildcard(res.IP) {
		key.ip = res.IP
	}
	return key
}

// AppMaxReservations bounds the claims one manifest may expand to.
const AppMaxReservations = 10000

// AppMaxSharedNetworkNameLen bounds a shared network name, which is copied
// into every claim of the network.
const AppMaxSharedNetworkNameLen = 128

// appMaxHTTPHostLen is the longest hostname (RFC 1035).
const appMaxHTTPHostLen = 253

// CheckReservationLimit refuses a spec whose claims ReservationsFor would
// expand beyond AppMaxReservations or make arbitrarily large, without building
// them. It guards new manifests only: a stored app above a limit keeps running.
func CheckReservationLimit(spec AppSpec) error {
	if err := checkClaimStrings(spec); err != nil {
		return err
	}
	count := 0
	for _, svc := range spec.Services {
		for _, h := range svc.HTTP {
			if h.IsPublic() {
				count++
			}
		}
		count += len(svc.TCP) + len(svc.UDP)
	}
	networks := map[string]struct{}{}
	joined := map[[2]string]struct{}{}
	for _, membership := range spec.Networks {
		if _, ok := networks[membership.Network]; !ok {
			networks[membership.Network] = struct{}{}
			// Every service's short name is claimed on every joined network.
			count += len(spec.Services)
		}
		for _, service := range membership.Services {
			key := [2]string{membership.Network, service}
			if _, ok := joined[key]; !ok {
				joined[key] = struct{}{}
				// The names of SharedNetworkNames, without building them:
				// validation refuses duplicate and generated aliases.
				count++
				if len(membership.Services) == 1 {
					count += len(membership.Aliases)
				}
			}
		}
	}
	if count > AppMaxReservations {
		return fmt.Errorf("%w: app %q needs %d reservations for its hosts, ports and shared-network names, the limit is %d",
			ErrInvalidAppSpec, spec.Name, count, AppMaxReservations)
	}
	return nil
}

// checkClaimStrings bounds the manifest strings copied into claims that
// Validate leaves unbounded. It bounds app, service and alias names and publish
// IPs; a host it only measures once trimmed.
func checkClaimStrings(spec AppSpec) error {
	for _, membership := range spec.Networks {
		if name := membership.Network; len(name) > AppMaxSharedNetworkNameLen {
			return fmt.Errorf("%w: app %q shared network name starting %.32q is %d bytes, the limit is %d",
				ErrInvalidAppSpec, spec.Name, name, len(name), AppMaxSharedNetworkNameLen)
		}
	}
	for _, svc := range spec.Services {
		for _, h := range svc.HTTP {
			if len(h.Host) > appMaxHTTPHostLen {
				return fmt.Errorf("%w: service %q http host is %d bytes, the limit is %d",
					ErrInvalidAppSpec, svc.Name, len(h.Host), appMaxHTTPHostLen)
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
