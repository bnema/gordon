package app

import (
	"context"
	"testing"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	trafficadapter "github.com/bnema/gordon/internal/adapters/in/traffic"
	inmocks "github.com/bnema/gordon/internal/boundaries/in/mocks"
	outmocks "github.com/bnema/gordon/internal/boundaries/out/mocks"
	"github.com/bnema/gordon/internal/domain"
	"github.com/bnema/gordon/internal/usecase/traffic"
)

func TestRegistryDomainAloneNeedsAnExplicitEntryPoint(t *testing.T) {
	manager := trafficadapter.NewManager()
	defer func() { require.NoError(t, manager.Shutdown(context.Background())) }()
	var cfg Config
	cfg.Auth.Enabled = true
	cfg.Server.RegistryDomain = "registry.example.com"
	cfg.Server.LegacyRegistryDomains = []string{"old.example.com"}
	cfg.EntryPoints = map[string]traffic.EntryPointConfig{
		"a": {Address: ":1001", Protocol: domain.EntryPointProtocolSmartTCP},
		"b": {Address: ":1002", Protocol: domain.EntryPointProtocolSmartTCP},
	}
	configSvc := inmocks.NewMockConfigService(t)
	configSvc.EXPECT().GetExternalRoutes().Return(nil)

	err := applyTrafficRuntimeConfig(context.Background(), manager, cfg, configSvc, nil)

	require.ErrorContains(t, err, "server.registry_domain")
	require.ElementsMatch(t, []string{"", "registry.example.com"}, servedManagementHosts(cfg))
	cfg.Auth.Enabled = false
	require.Equal(t, []string{""}, servedManagementHosts(cfg), "without authentication the registry is local only")
}

// A passthrough router on any entrypoint that serves hosts shadows an app host
// with its name.
func TestPassthroughNameOnEveryServingEntryPointIsReserved(t *testing.T) {
	var cfg Config
	cfg.EntryPoints = map[string]traffic.EntryPointConfig{
		"a": {Address: ":1001", Protocol: domain.EntryPointProtocolSmartTCP, HTTPRoutes: true},
		"b": {Address: ":1002", Protocol: domain.EntryPointProtocolSmartTCP, HTTPRoutes: true},
	}
	cfg.Traffic.TLS.Routers = []traffic.RouterConfig{{Name: "raw", EntryPoint: "b", SNI: "raw.example.com"}}
	web := domain.AppService{Name: "web", HTTP: []domain.AppHTTPInterface{{Host: "raw.example.com", Port: 8080, TLS: "auto"}}}

	err := installationInterfaces(cfg, nil).CheckSpec(domain.AppSpec{Name: "blog", Services: []domain.AppService{web}})
	require.ErrorIs(t, err, domain.ErrAppReservationConflict)

	state := outmocks.NewMockAppState(t)
	state.EXPECT().ListApps(mock.Anything).Return([]string{"blog"}, nil)
	state.EXPECT().LoadIntent(mock.Anything, "blog").Return(domain.AppStopIntent{}, nil)
	state.EXPECT().LoadActive(mock.Anything, "blog").Return(domain.AppActive{App: "blog", Services: map[string]domain.AppEffectiveService{
		"web": {Container: "c", BackendBinds: map[int]int{8080: 18080}, Spec: web},
	}}, true, nil)
	svc, index := newPublisherServices(state)
	require.NoError(t, newReadyTrafficPublisher(svc, cfg).RebuildTraffic(context.Background()))
	_, _, routed := index.LookupRoute("raw.example.com")
	require.False(t, routed)
}
