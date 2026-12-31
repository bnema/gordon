package domain_test

import (
	"fmt"
	"math/rand/v2"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bnema/gordon/internal/domain"
)

// pairwiseConflict is the reference: every candidate claim against the earlier
// ones, then against every claim of the other apps, first match wins.
func pairwiseConflict(existing, candidate []domain.AppListenerReservation, app string) (ours, theirs *domain.AppListenerReservation) {
	for i, res := range candidate {
		for j, other := range candidate[:i] {
			if domain.ReservationsOverlap(res, other) {
				return &candidate[i], &candidate[j]
			}
		}
	}
	for i, res := range candidate {
		for j, other := range existing {
			if other.App != app && domain.ReservationsOverlap(res, other) {
				return &candidate[i], &existing[j]
			}
		}
	}
	return nil, nil
}

func randomClaim(rng *rand.Rand, serial int) domain.AppListenerReservation {
	pick := func(values ...string) string { return values[rng.IntN(len(values))] }
	res := domain.AppListenerReservation{
		Proto: pick("http", "tcp", "udp", "dns", "dns-private"),
		// Unique, so the error text tells which claim was matched.
		Service: "s" + strconv.Itoa(serial),
		App:     pick("blog", "shop", "wiki"),
	}
	switch res.Proto {
	case "tcp", "udp":
		res.IP = pick("", "0.0.0.0", "::", "dual", "127.0.0.1", "10.0.0.1", "::1")
		res.Port = 80 + rng.IntN(3)
	default:
		res.Host = pick("a/db", "a/web", "b/db")
	}
	return res
}

func TestCheckReservations_MatchesPairwiseComparison(t *testing.T) {
	rng := rand.New(rand.NewPCG(1, 2))
	conflicts := 0
	for round := range 20000 {
		claims := func(n int) []domain.AppListenerReservation {
			out := make([]domain.AppListenerReservation, n)
			for i := range out {
				out[i] = randomClaim(rng, i)
			}
			return out
		}
		existing, candidate := claims(rng.IntN(8)), claims(rng.IntN(6))
		for i := range existing {
			existing[i].Service = "e" + existing[i].Service
		}
		ours, theirs := pairwiseConflict(existing, candidate, "blog")
		err := domain.CheckReservations(existing, candidate, "blog")
		if ours == nil {
			require.NoError(t, err, "round %d: %v %v", round, existing, candidate)
			continue
		}
		conflicts++
		require.ErrorIs(t, err, domain.ErrAppReservationConflict, "round %d: %v %v", round, existing, candidate)
		require.Equal(t, pairwiseText(*ours, *theirs, candidate), err.Error(), "round %d: %v %v", round, existing, candidate)
	}
	assert.Greater(t, conflicts, 1000, "the generator must reach conflicts")
}

// pairwiseText renders the error of a reference match. A matched claim of the
// candidate has a service without the "e" prefix.
func pairwiseText(res, other domain.AppListenerReservation, candidate []domain.AppListenerReservation) string {
	describe := fmt.Sprintf("%s://%s:%d", res.Proto, res.IP, res.Port)
	switch res.Proto {
	case "http":
		describe = "http://" + res.Host
	case "dns", "dns-private":
		network, name, _ := strings.Cut(res.Host, "/")
		describe = fmt.Sprintf("name %q on shared network %q", name, network)
	}
	if !strings.HasPrefix(other.Service, "e") {
		return fmt.Sprintf("%v: blog claims %s twice (service %s vs %s)", domain.ErrAppReservationConflict, describe, other.Service, res.Service)
	}
	return fmt.Sprintf("%v: blog/%s conflicts with %s/%s on %s", domain.ErrAppReservationConflict, res.Service, other.App, other.Service, describe)
}

// flatSpec has every service and, for one of them, every shared network.
func flatSpec(app string, services, networks int) domain.AppSpec {
	spec := domain.AppSpec{Name: app}
	for i := range services {
		spec.Services = append(spec.Services, domain.AppService{Name: "s" + strconv.Itoa(i)})
	}
	for i := range networks {
		spec.Networks = append(spec.Networks, domain.AppSharedNetwork{Network: "n" + strconv.Itoa(i), Services: []string{"s0"}})
	}
	return spec
}

func TestCheckReservations_LargeSetsAreNotQuadratic(t *testing.T) {
	claims := domain.ReservationsFor(flatSpec("blog", 200, 200))
	existing := domain.ReservationsFor(flatSpec("shop", 200, 200))
	require.Equal(t, 40200, len(claims))

	start := time.Now()
	err := domain.CheckReservations(existing, claims, "blog")

	require.NoError(t, err)
	// Comparing every pair takes over a billion comparisons.
	assert.Less(t, time.Since(start), 5*time.Second)
}

func TestCheckReservationLimit(t *testing.T) {
	// 100 short names on 98 networks (9800), one published name on each and
	// one alias (99), one host (1) and 100 ports.
	atLimit := flatSpec("blog", 100, 98)
	atLimit.Networks[0].Aliases = []string{"a"}
	atLimit.Services[0].HTTP = []domain.AppHTTPInterface{{Host: "a.example.com", Port: 80}}
	// Internal interfaces claim nothing.
	atLimit.Services[1].HTTP = []domain.AppHTTPInterface{{Port: 80, Visibility: domain.AppVisibilityInternal}}
	for i := range 100 {
		atLimit.Services[2].TCP = append(atLimit.Services[2].TCP, domain.AppTCPInterface{Publish: strconv.Itoa(1000 + i)})
	}
	// A repeated block of one network adds nothing.
	atLimit.Networks = append(atLimit.Networks, atLimit.Networks[1])
	require.Equal(t, domain.AppMaxReservations, len(domain.ReservationsFor(atLimit)))
	require.NoError(t, domain.CheckReservationLimit(atLimit))

	above := atLimit
	above.Services = append([]domain.AppService(nil), atLimit.Services...)
	above.Services[3].UDP = []domain.AppUDPInterface{{Publish: "53"}}
	require.Equal(t, domain.AppMaxReservations+1, len(domain.ReservationsFor(above)))
	err := domain.CheckReservationLimit(above)
	require.ErrorIs(t, err, domain.ErrInvalidAppSpec)
	assert.Contains(t, err.Error(), `app "blog" needs 10001 reservations`)
}

// The short names of a network are the same for every service: building them
// once per service is quadratic in the services.
func TestRunningNameReservations_ShortNamesOncePerNetwork(t *testing.T) {
	spec := flatSpec("blog", 2, 1)
	spec.Networks[0].Services = []string{"s0", "s1"}
	active := domain.AppActive{App: "blog", Services: map[string]domain.AppEffectiveService{"s0": {}, "s1": {}}}
	shortNamed := map[string]struct{}{}

	first := domain.RunningNameReservations(active, "s0", spec, shortNamed)
	second := domain.RunningNameReservations(active, "s1", spec, shortNamed)

	// Two short names and one published name, then the published name only.
	assert.Len(t, first, 3)
	assert.Len(t, second, 1)
}
