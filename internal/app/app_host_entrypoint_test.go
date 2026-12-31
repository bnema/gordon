package app

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"bnema.dev/zerowrap"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	trafficadapter "github.com/bnema/gordon/internal/adapters/in/traffic"
	inmocks "github.com/bnema/gordon/internal/boundaries/in/mocks"
	outmocks "github.com/bnema/gordon/internal/boundaries/out/mocks"
	"github.com/bnema/gordon/internal/domain"
	"github.com/bnema/gordon/internal/usecase/apptraffic"
	"github.com/bnema/gordon/internal/usecase/traffic"
)

// noAppHostLayouts are installations with no entrypoint for HTTP hosts.
func noAppHostLayouts(t *testing.T) map[string]map[string]traffic.EntryPointConfig {
	t.Helper()
	smart := func() traffic.EntryPointConfig {
		return traffic.EntryPointConfig{Address: freeTCPAddress(t), Protocol: domain.EntryPointProtocolSmartTCP}
	}
	tcp := func() traffic.EntryPointConfig {
		return traffic.EntryPointConfig{Address: freeTCPAddress(t), Protocol: domain.EntryPointProtocolTCP}
	}
	return map[string]map[string]traffic.EntryPointConfig{
		"tcp only":            {"game": tcp()},
		"tcp named edge":      {"game": tcp(), "edge": tcp()},
		"ambiguous smart_tcp": {"game": tcp(), "a": smart(), "b": smart()},
	}
}

func publicWeb() domain.AppService {
	return domain.AppService{Name: "web", HTTP: []domain.AppHTTPInterface{{Host: "blog.example.com", Port: 8080, TLS: "auto"}}}
}

func TestPublicationWithoutAppHostEntryPointKeepsL4Routes(t *testing.T) {
	for name, entryPoints := range noAppHostLayouts(t) {
		t.Run(name, func(t *testing.T) {
			cfg := Config{EntryPoints: entryPoints}
			game := domain.AppService{Name: "server", TCP: []domain.AppTCPInterface{{Entrypoint: "game", Port: 9000, Publish: entryPoints["game"].Address}}}
			actives := map[string]domain.AppActive{
				"blog": {App: "blog", Services: map[string]domain.AppEffectiveService{"web": {Container: "c-web", BackendBinds: map[int]int{8080: 18080}, Spec: publicWeb()}}},
				"game": {App: "game", Services: map[string]domain.AppEffectiveService{"server": {Container: "c-game", BackendBinds: map[int]int{9000: 19000}, Spec: game}}},
			}
			state := outmocks.NewMockAppState(t)
			state.EXPECT().ListApps(mock.Anything).Return([]string{"blog", "game"}, nil)
			state.EXPECT().LoadIntent(mock.Anything, mock.Anything).Return(domain.AppStopIntent{}, nil)
			state.EXPECT().LoadActive(mock.Anything, mock.Anything).RunAndReturn(func(_ context.Context, app string) (domain.AppActive, bool, error) {
				return actives[app], true, nil
			})
			var logs bytes.Buffer
			svc, index := newPublisherServices(state)
			svc.appActivator = apptraffic.NewActivator(zerowrap.New(zerowrap.Config{Level: "warn", Format: "json", Output: &logs}))
			configSvc := inmocks.NewMockConfigService(t)
			configSvc.EXPECT().GetExternalRoutes().Return(nil)
			manager := trafficadapter.NewManager()
			defer func() { require.NoError(t, manager.Shutdown(context.Background())) }()
			publisher := newAppTrafficPublisher(svc, cfg)
			publisher.appsReady = func() bool { return true }
			publisher.applyGraph = func(ctx context.Context, cfg Config, hosts appHostRoutes) error {
				return applyTrafficRuntimeConfig(ctx, manager, cfg, configSvc, hosts)
			}

			require.NoError(t, publisher.RebuildTraffic(context.Background()))

			_, _, routed := index.LookupRoute("blog.example.com")
			assert.False(t, routed)
			var routers []string
			for _, router := range manager.Status().Routers {
				routers = append(routers, router.Name)
			}
			assert.Equal(t, []string{"app-game/server/tcp-9000-game"}, routers)
			assert.Equal(t, 1, strings.Count(logs.String(), "app HTTP hosts are not routed"), logs.String())
			assert.Contains(t, logs.String(), "http_routes = true")
		})
	}
}

func TestCheckSpecNeedsAppHostEntryPointForPublicHosts(t *testing.T) {
	spec := domain.AppSpec{Name: "blog", Services: []domain.AppService{publicWeb()}}
	internal := domain.AppSpec{Name: "db", Services: []domain.AppService{{Name: "db"}}}
	for name, entryPoints := range noAppHostLayouts(t) {
		t.Run(name, func(t *testing.T) {
			owned := installationInterfaces(Config{EntryPoints: entryPoints}, nil)
			err := owned.CheckSpec(spec)
			require.ErrorIs(t, err, domain.ErrInvalidAppSpec)
			require.ErrorContains(t, err, `"edge"`)
			require.ErrorContains(t, err, "http_routes = true")
			require.NoError(t, owned.CheckSpec(internal))
		})
	}
	smart := traffic.EntryPointConfig{Address: ":1001", Protocol: domain.EntryPointProtocolSmartTCP}
	opted := smart
	opted.Address, opted.HTTPRoutes = ":1002", true
	for name, entryPoints := range map[string]map[string]traffic.EntryPointConfig{
		"single, any name":  {"public": smart},
		"single tls_mux":    {"public": {Address: ":1001", Protocol: domain.EntryPointProtocolTLSMux}},
		"edge among two":    {"edge": smart, "other": opted},
		"ambiguous, opt-in": {"a": smart, "b": opted},
	} {
		require.NoError(t, installationInterfaces(Config{EntryPoints: entryPoints}, nil).CheckSpec(spec), name)
	}
}
