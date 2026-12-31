package app

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	outmocks "github.com/bnema/gordon/internal/boundaries/out/mocks"
	"github.com/bnema/gordon/internal/domain"
	"github.com/bnema/gordon/internal/usecase/apptraffic"
	"github.com/bnema/gordon/internal/usecase/traffic"
)

// publishApps projects the active apps and returns the L4 source.
func publishApps(t *testing.T, cfg Config, actives map[string]domain.AppActive) *apptraffic.HostIndex {
	t.Helper()
	state := outmocks.NewMockAppState(t)
	svc, index := newPublisherServices(state)
	names := make([]string, 0, len(actives))
	for name := range actives {
		names = append(names, name)
	}
	state.EXPECT().ListApps(mock.Anything).Return(names, nil)
	state.EXPECT().LoadIntent(mock.Anything, mock.Anything).Return(domain.AppStopIntent{}, nil)
	state.EXPECT().LoadActive(mock.Anything, mock.Anything).RunAndReturn(func(_ context.Context, name string) (domain.AppActive, bool, error) {
		return actives[name], true, nil
	})
	require.NoError(t, svc.appActivator.RebuildHostIndex(context.Background(), index, state, appEntrypointPolicies(cfg), nil, nil))
	return index
}

func l4Graph(entryPoints map[string]traffic.EntryPointConfig) domain.TrafficGraph {
	var graph domain.TrafficGraph
	for name, entry := range entryPoints {
		graph.EntryPoints = append(graph.EntryPoints, domain.EntryPoint{Name: name, Address: entry.Address, Protocol: entry.Protocol})
	}
	return graph
}

func TestAppL4RoutesOneContainerPortOnTwoEntrypoints(t *testing.T) {
	for _, protocol := range []domain.EntryPointProtocol{domain.EntryPointProtocolTCP, domain.EntryPointProtocolUDP} {
		t.Run(string(protocol), func(t *testing.T) {
			// A colon is legal in an entrypoint name but not in a port name.
			cfg := Config{EntryPoints: map[string]traffic.EntryPointConfig{
				"one":   {Address: ":1001", Protocol: protocol},
				"two:b": {Address: ":1002", Protocol: protocol},
			}}
			service := domain.AppEffectiveService{
				Container: "c", BackendBinds: map[int]int{9000: 19000}, UDPBackendBinds: map[int]int{9000: 19000},
			}
			if protocol == domain.EntryPointProtocolTCP {
				service.Spec.TCP = []domain.AppTCPInterface{{Entrypoint: "one", Port: 9000, Publish: ":1001"}, {Entrypoint: "two:b", Port: 9000, Publish: ":1002"}}
			} else {
				service.Spec.UDP = []domain.AppUDPInterface{{Entrypoint: "one", Port: 9000, Publish: ":1001"}, {Entrypoint: "two:b", Port: 9000, Publish: ":1002"}}
			}
			index := publishApps(t, cfg, map[string]domain.AppActive{"game": {App: "game", Services: map[string]domain.AppEffectiveService{"server": service}}})
			graph := l4Graph(cfg.EntryPoints)

			require.NoError(t, addAppL4Routes(context.Background(), &graph, index))

			kind := string(protocol)
			assert.ElementsMatch(t, []string{"app-game/server/" + kind + "-9000-one", "app-game/server/" + kind + "-9000-two:b"}, routerNames(graph.Routers))
			assert.ElementsMatch(t, []string{"service:game/server:" + kind + "-9000-one", "service:game/server:" + kind + "-9000-two%3Ab"}, serviceNames(graph.Services))
		})
	}
}

func TestAddAppL4RoutesSkipsOnlyCollidingEntry(t *testing.T) {
	entry := func(app, entrypoint string, port int) apptraffic.RouteEntry {
		return apptraffic.RouteEntry{
			Kind: "tcp", RouterName: "app-" + app + "/web/tcp-9000-" + entrypoint, Entrypoint: entrypoint, BindPort: port,
			App: app, Service: "web",
			Backend: domain.AppBackend{Host: "127.0.0.1", Port: 19000, ContainerPort: 9000, ContainerID: "c"},
		}
	}
	configured := domain.TrafficService{Name: "network_service:db:db", Backends: []domain.TrafficBackend{{Name: "db", Host: "db", Port: 5432, Protocol: domain.NetworkProtocolTCP}}}
	entryPoints := []domain.EntryPoint{
		{Name: "db", Address: ":1000", Protocol: domain.EntryPointProtocolTCP},
		{Name: "one", Address: ":1001", Protocol: domain.EntryPointProtocolTCP},
		{Name: "two", Address: ":1002", Protocol: domain.EntryPointProtocolTCP},
		{Name: "udp", Address: ":1003", Protocol: domain.EntryPointProtocolUDP},
	}
	unbound := entry("first", "one", 1001)
	unbound.Backend = domain.AppBackend{ContainerPort: 9000}
	cases := map[string]apptraffic.RouteEntry{
		"no backend":                   unbound,
		"configured router name":       entry("first", "one", 1001),
		"configured entrypoint router": entry("first", "db", 1000),
		"absent entrypoint":            entry("first", "gone", 1001),
		"bind mismatch":                entry("first", "one", 9),
		"protocol mismatch":            entry("first", "udp", 1003),
	}
	for name, bad := range cases {
		t.Run(name, func(t *testing.T) {
			graph := domain.TrafficGraph{
				EntryPoints: entryPoints,
				Routers:     []domain.TrafficRouter{{Name: "app-first/web/tcp-9000-one", EntryPoint: "db", Protocol: domain.RouterProtocolTCP, Service: configured.Name}},
				Services:    []domain.TrafficService{configured},
			}
			hosts := &stubL4Hosts{entries: []apptraffic.RouteEntry{bad, entry("second", "two", 1002)}}

			require.NoError(t, addAppL4Routes(context.Background(), &graph, hosts))

			assert.Equal(t, []string{"app-first/web/tcp-9000-one", "app-second/web/tcp-9000-two"}, routerNames(graph.Routers))
			assert.Len(t, graph.Services, 2)
		})
	}
}
