package apptraffic_test

import (
	"context"
	"testing"
	"time"

	"bnema.dev/zerowrap"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	outmocks "github.com/bnema/gordon/internal/boundaries/out/mocks"
	"github.com/bnema/gordon/internal/domain"
	"github.com/bnema/gordon/internal/usecase/apptraffic"
)

func TestProject_KeepsValidInterfaces(t *testing.T) {
	active := webActive()
	svc := active.Services["web"]
	svc.Spec.TCP = []domain.AppTCPInterface{
		{Entrypoint: "gone", Port: 1, Publish: ":1"},
		{Entrypoint: "tcp", Port: 2, Publish: ":2"},
		{Entrypoint: "tcp", Port: 9000, Publish: ":9000"},
	}
	svc.Spec.UDP = []domain.AppUDPInterface{{Entrypoint: "udp", Port: 9000, Publish: ":9000"}}
	active.Services["web"] = svc

	entries, err := apptraffic.Project("blog", active, l4(":9000", ":9000"), nil)

	require.ErrorIs(t, err, domain.ErrAppTrafficProjection)
	assert.ErrorContains(t, err, `unknown entrypoint "gone"`)
	assert.ErrorContains(t, err, "tcp interface on port 2")
	var names []string
	for _, entry := range entries {
		names = append(names, entry.RouterName)
	}
	assert.Equal(t, []string{"app-blog--web--http-blog-example-com", "app-blog/web/tcp-9000-tcp", "app-blog/web/udp-9000-udp"}, names)
}

// Hosts that sanitize to one router name, or one host on two services, must
// not depend on map iteration order.
func TestProject_DeterministicOrder(t *testing.T) {
	service := func(hosts ...string) domain.AppEffectiveService {
		var svc domain.AppEffectiveService
		for _, host := range hosts {
			svc.Spec.HTTP = append(svc.Spec.HTTP, domain.AppHTTPInterface{Host: host, Port: 80})
		}
		return svc
	}
	active := domain.AppActive{App: "blog", Services: map[string]domain.AppEffectiveService{
		"a":         service("x.com"),
		"a--http-x": service("a.b.com", "a-b.com"),
		"b":         service("x.com"),
		"c":         service("x.com"),
	}}
	want, err := apptraffic.Project("blog", active, nil, nil)
	require.NoError(t, err)
	for range 50 {
		got, err := apptraffic.Project("blog", active, nil, nil)
		require.NoError(t, err)
		require.Equal(t, want, got)
	}
}

// A redeployed app keeps its interfaces while held, whatever the name order.
func TestRebuildHostIndexKeepsHeldEntry(t *testing.T) {
	app := func(name string, bound bool) domain.AppActive {
		svc := domain.AppEffectiveService{Container: "c-" + name, Spec: domain.AppService{
			HTTP: []domain.AppHTTPInterface{{Host: "shared.example.com", Port: 8080}},
			TCP:  []domain.AppTCPInterface{{Entrypoint: "tcp", Port: 8080, Publish: ":9000"}},
		}}
		if bound {
			svc.BackendBinds = map[int]int{8080: 18080}
		}
		return domain.AppActive{App: name, Services: map[string]domain.AppEffectiveService{"web": svc}}
	}
	cases := map[string]struct {
		held   string
		others map[string]bool // app -> has a backend
	}{
		"held first, bound second":  {held: "a", others: map[string]bool{"b": true}},
		"unbound, held, bound":      {held: "b", others: map[string]bool{"a": false, "c": true}},
		"held after an unbound app": {held: "b", others: map[string]bool{"a": false}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			actives := map[string]domain.AppActive{tc.held: app(tc.held, false)}
			names := []string{tc.held}
			for other, bound := range tc.others {
				actives[other] = app(other, bound)
				names = append(names, other)
			}
			state := outmocks.NewMockAppState(t)
			state.EXPECT().ListApps(mock.Anything).Return(names, nil)
			state.EXPECT().LoadIntent(mock.Anything, mock.Anything).Return(domain.AppStopIntent{}, nil)
			state.EXPECT().LoadActive(mock.Anything, mock.Anything).RunAndReturn(func(_ context.Context, app string) (domain.AppActive, bool, error) {
				return actives[app], true, nil
			})
			holds := apptraffic.NewHolds()
			holds.Set(tc.held, "web", time.Now().Add(time.Minute))
			index := apptraffic.NewHostIndex()

			require.NoError(t, apptraffic.NewActivator(zerowrap.Default()).
				RebuildHostIndex(context.Background(), index, state, l4(":9000", ""), holds, nil))

			owner, _, ok := index.HostOwner("shared.example.com")
			require.True(t, ok)
			assert.Equal(t, tc.held, owner)
			require.Len(t, index.L4Entries(), 1)
			assert.Equal(t, tc.held, index.L4Entries()[0].App)
		})
	}
}
