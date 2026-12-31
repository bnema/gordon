package domain_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bnema/gordon/internal/domain"
)

func reservationSpec() domain.AppSpec {
	return domain.AppSpec{
		Name: "blog",
		Services: []domain.AppService{
			{
				Name: "web", Image: "img:1",
				HTTP: []domain.AppHTTPInterface{{Host: "b.example.com", Port: 8080, TLS: "auto"}},
				TCP:  []domain.AppTCPInterface{{Entrypoint: "tcp", Port: 9000, Publish: "9000"}},
			},
		},
	}
}

func TestReservationsFor_SortedAndNamespaced(t *testing.T) {
	reservations := domain.ReservationsFor(reservationSpec())
	require.Len(t, reservations, 2)
	assert.Equal(t, "http", reservations[0].Proto)
	assert.Equal(t, "tcp", reservations[1].Proto)
	assert.Equal(t, "dual", reservations[1].IP)
	assert.Equal(t, "web", reservations[0].Service)
	assert.Equal(t, "blog", reservations[0].App)
}

func TestCheckReservations_RejectsDuplicateInsideCandidate(t *testing.T) {
	spec := reservationSpec()
	dup := spec.Services[0]
	dup.Name = "web2"
	spec.Services = append(spec.Services, dup)

	err := domain.CheckReservations(nil, domain.ReservationsFor(spec), "blog")
	require.ErrorIs(t, err, domain.ErrAppReservationConflict)
	assert.Contains(t, err.Error(), "claims")
}

func TestCheckReservations_RejectsWildcardOverlapInsideCandidate(t *testing.T) {
	candidate := []domain.AppListenerReservation{
		{Proto: "tcp", IP: "0.0.0.0", Port: 9000, Service: "one", App: "tcp-overlap"},
		{Proto: "tcp", IP: "127.0.0.1", Port: 9000, Service: "two", App: "tcp-overlap"},
	}
	err := domain.CheckReservations(nil, candidate, "tcp-overlap")
	require.ErrorIs(t, err, domain.ErrAppReservationConflict)
}

func TestCheckReservations_RejectsCrossAppWildcardConflict(t *testing.T) {
	existing := []domain.AppListenerReservation{
		{Proto: "tcp", IP: "dual", Port: 9000, Service: "s", App: "other"},
	}
	candidate := []domain.AppListenerReservation{
		{Proto: "tcp", IP: "127.0.0.1", Port: 9000, Service: "s", App: "shop"},
	}
	err := domain.CheckReservations(existing, candidate, "shop")
	require.ErrorIs(t, err, domain.ErrAppReservationConflict)
	assert.Contains(t, err.Error(), "conflicts with")
}

func TestCheckReservations_SameAppNeverSelfConflicts(t *testing.T) {
	existing := []domain.AppListenerReservation{
		{Proto: "http", Host: "blog.example.com", Service: "web", App: "blog"},
	}
	candidate := []domain.AppListenerReservation{
		{Proto: "http", Host: "blog.example.com", Service: "web", App: "blog"},
	}
	require.NoError(t, domain.CheckReservations(existing, candidate, "blog"))
}

func TestCheckReservations_SamePortDifferentProtoCoexists(t *testing.T) {
	candidate := []domain.AppListenerReservation{
		{Proto: "tcp", IP: "0.0.0.0", Port: 9000, Service: "s", App: "a"},
		{Proto: "udp", IP: "0.0.0.0", Port: 9000, Service: "s", App: "a"},
	}
	require.NoError(t, domain.CheckReservations(nil, candidate, "a"))
}

// namedSpec is an app whose services all exist and whose first one joins the
// network with the given aliases.
func namedSpec(app, network string, aliases []string, services ...string) domain.AppSpec {
	spec := domain.AppSpec{Name: app}
	for _, name := range services {
		spec.Services = append(spec.Services, domain.AppService{Name: name})
	}
	spec.Networks = []domain.AppSharedNetwork{{Network: network, Services: services[:1], Aliases: aliases}}
	return spec
}

func TestCheckReservations_SharedNetworkNames(t *testing.T) {
	tests := []struct {
		name          string
		first, second domain.AppSpec
		conflict      string
	}{
		{
			name:   "same service name",
			first:  namedSpec("blog", "backend", nil, "db"),
			second: namedSpec("shop", "backend", nil, "db"),
		},
		{
			name:     "same alias",
			first:    namedSpec("blog", "backend", []string{"primary"}, "pg"),
			second:   namedSpec("shop", "backend", []string{"primary"}, "mysql"),
			conflict: `name "primary" on shared network "backend"`,
		},
		{
			name:     "alias equals other service name",
			first:    namedSpec("blog", "backend", nil, "db"),
			second:   namedSpec("shop", "backend", []string{"db"}, "pg"),
			conflict: `name "db" on shared network "backend"`,
		},
		{
			name:     "alias equals other unenrolled service name",
			first:    namedSpec("blog", "backend", nil, "web", "db"),
			second:   namedSpec("shop", "backend", []string{"db"}, "pg"),
			conflict: `name "db"`,
		},
		{
			name:     "alias equals other generated name",
			first:    namedSpec("blog", "backend", nil, "db"),
			second:   namedSpec("shop", "backend", []string{"blog--db"}, "pg"),
			conflict: `name "blog--db"`,
		},
		{
			name:   "same alias on different networks",
			first:  namedSpec("blog", "backend", []string{"primary"}, "pg"),
			second: namedSpec("shop", "other", []string{"primary"}, "pg"),
		},
		{
			name:   "own alias equals own service name",
			first:  namedSpec("blog", "backend", []string{"db"}, "db"),
			second: namedSpec("shop", "backend", nil, "web"),
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			for _, order := range [][2]domain.AppSpec{{tc.first, tc.second}, {tc.second, tc.first}} {
				existing := domain.ReservationsFor(order[0])
				require.NoError(t, domain.CheckReservations(nil, existing, order[0].Name))
				candidate := domain.ReservationsFor(order[1])
				err := domain.CheckReservations(existing, candidate, order[1].Name)
				if tc.conflict == "" {
					require.NoError(t, err)
					continue
				}
				require.ErrorIs(t, err, domain.ErrAppReservationConflict)
				assert.Contains(t, err.Error(), tc.conflict)
			}
		})
	}
}

func TestActiveReservations_IncludesSharedNetworks(t *testing.T) {
	spec := namedSpec("blog", "backend", []string{"primary"}, "db", "web")
	active := domain.AppActive{
		App:      "blog",
		Networks: spec.Networks,
		Services: map[string]domain.AppEffectiveService{"db": {}, "web": {}},
	}
	assert.Equal(t, domain.ReservationsFor(spec), domain.ActiveReservations(active))
}

// Older versions stored two blocks for one network. Only the first block that
// lists a service is published, so only that one is claimed.
func TestReservationsFor_DuplicateNetworkBlocks(t *testing.T) {
	spec := domain.AppSpec{
		Name:     "blog",
		Services: []domain.AppService{{Name: "db"}, {Name: "web"}},
		Networks: []domain.AppSharedNetwork{
			{Network: "backend", Services: []string{"db"}, Aliases: []string{"primary"}},
			{Network: "backend", Services: []string{"db"}, Aliases: []string{"ignored"}},
			{Network: "backend", Services: []string{"web"}, Aliases: []string{"front"}},
		},
	}

	reservations := domain.ReservationsFor(spec)

	require.NoError(t, domain.CheckReservations(nil, reservations, "blog"))
	var claims []string
	for _, res := range reservations {
		claims = append(claims, res.Proto+" "+res.Host)
	}
	assert.Equal(t, []string{
		"dns backend/blog--db", "dns backend/blog--web", "dns backend/front", "dns backend/primary",
		"dns-private backend/db", "dns-private backend/web",
	}, claims)

	spec.Networks[2].Aliases = []string{"primary"}
	err := domain.CheckReservations(nil, domain.ReservationsFor(spec), "blog")
	require.ErrorIs(t, err, domain.ErrAppReservationConflict, "two services publishing one name still conflict")
}
