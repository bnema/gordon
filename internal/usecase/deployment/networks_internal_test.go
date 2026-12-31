package deployment

import (
	"context"
	"slices"
	"testing"

	"bnema.dev/zerowrap"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	outmocks "github.com/bnema/gordon/internal/boundaries/out/mocks"
	"github.com/bnema/gordon/internal/domain"
)

func networkTestService(
	t *testing.T,
	state *outmocks.MockAppState,
	runtime *outmocks.MockContainerRuntime,
	networks NetworkConfig,
	limits ResourceLimits,
) *Service {
	t.Helper()
	return NewService(Deps{State: state, Runtime: runtime, Networks: networks, Limits: limits}, zerowrap.Default())
}

// TestCreateAndStart_UsesIncarnationPrivateNetworkAndLimits proves the
// created container joins the app's incarnation-owned network (never the
// runtime default) and carries the configured resource limits.
func TestCreateAndStart_UsesIncarnationPrivateNetworkAndLimits(t *testing.T) {
	ctx := context.Background()
	state := outmocks.NewMockAppState(t)
	runtime := outmocks.NewMockContainerRuntime(t)

	private := domain.AppPrivateNetworkName("gordon", "app-1")
	state.EXPECT().LoadOwnership(mock.Anything, "blog").
		Return(domain.AppOwnership{App: "blog", ID: "app-1"}, nil).Once()
	runtime.EXPECT().ListNetworks(mock.Anything).Return([]*domain.NetworkInfo{}, nil).Once()
	runtime.EXPECT().CreateNetwork(mock.Anything, private, mock.MatchedBy(func(cfg domain.NetworkConfig) bool {
		return cfg.Internal && domain.NetworkOwnedBy(cfg.Labels, domain.AppPrivateNetworkLabels("blog", "app-1"))
	})).Return(nil).Once()
	runtime.EXPECT().CreateContainer(mock.Anything, mock.MatchedBy(func(cfg *domain.ContainerConfig) bool {
		return cfg.NetworkMode == private &&
			cfg.MemoryLimit == int64(1)<<30 &&
			cfg.NanoCPUs == 2_000_000_000 &&
			cfg.PidsLimit == 256 &&
			assert.Equal(t, []string{"web"}, cfg.Aliases) &&
			assert.Equal(t, "web", cfg.Hostname)
	})).Return(&domain.Container{ID: "c-1", Name: "web"}, nil).Once()
	runtime.EXPECT().UpdateRestartPolicy(mock.Anything, mock.Anything, domain.RestartPolicyAlways).Return(nil).Maybe()
	runtime.EXPECT().StartContainer(mock.Anything, "c-1").Return(nil).Once()
	runtime.EXPECT().InspectContainer(mock.Anything, "c-1").Return(&domain.Container{ID: "c-1", Status: "running", StartedAt: executionStartedAt}, nil).Maybe()

	svc := networkTestService(t, state, runtime,
		NetworkConfig{Prefix: "gordon", Internal: true},
		ResourceLimits{MemoryBytes: 1 << 30, NanoCPUs: 2_000_000_000, PidsLimit: 256},
	)
	candidate, err := svc.createAndStart(ctx, "blog", "rev-1",
		pinnedService{name: "web", spec: domain.AppService{Name: "web"}}, "op-1", nil)
	require.NoError(t, err)
	require.NotNil(t, candidate.Container)
	assert.Empty(t, candidate.TCPBinds)
	assert.Empty(t, candidate.UDPBinds)
}

// TestCreateAndStart_ReusesOwnedNetwork proves recovery reattaches the
// already-owned incarnation network instead of creating or replacing it.
func TestCreateAndStart_ReusesOwnedNetwork(t *testing.T) {
	ctx := context.Background()
	state := outmocks.NewMockAppState(t)
	runtime := outmocks.NewMockContainerRuntime(t)

	private := domain.AppPrivateNetworkName("gordon", "app-1")
	state.EXPECT().LoadOwnership(mock.Anything, "blog").
		Return(domain.AppOwnership{App: "blog", ID: "app-1"}, nil).Once()
	runtime.EXPECT().ListNetworks(mock.Anything).Return([]*domain.NetworkInfo{
		{Name: private, Labels: domain.AppPrivateNetworkLabels("blog", "app-1")},
	}, nil).Once()
	runtime.EXPECT().CreateContainer(mock.Anything, mock.Anything).
		Return(&domain.Container{ID: "c-1", Name: "web"}, nil).Once()
	runtime.EXPECT().UpdateRestartPolicy(mock.Anything, mock.Anything, domain.RestartPolicyAlways).Return(nil).Maybe()
	runtime.EXPECT().StartContainer(mock.Anything, "c-1").Return(nil).Once()
	runtime.EXPECT().InspectContainer(mock.Anything, "c-1").Return(&domain.Container{ID: "c-1", Status: "running", StartedAt: executionStartedAt}, nil).Maybe()

	svc := networkTestService(t, state, runtime, NetworkConfig{Prefix: "gordon"}, ResourceLimits{})
	_, err := svc.createAndStart(ctx, "blog", "rev-1",
		pinnedService{name: "web", spec: domain.AppService{Name: "web"}}, "op-1", nil)
	require.NoError(t, err)
}

// TestCreateAndStart_RefusesForeignNetwork proves an unowned network with
// the derived name fails closed before any container is created.
func TestCreateAndStart_RefusesForeignNetwork(t *testing.T) {
	ctx := context.Background()
	state := outmocks.NewMockAppState(t)
	runtime := outmocks.NewMockContainerRuntime(t)

	private := domain.AppPrivateNetworkName("gordon", "app-1")
	state.EXPECT().LoadOwnership(mock.Anything, "blog").
		Return(domain.AppOwnership{App: "blog", ID: "app-1"}, nil).Once()
	runtime.EXPECT().ListNetworks(mock.Anything).Return([]*domain.NetworkInfo{
		{Name: private, Labels: map[string]string{domain.LabelManaged: "true"}},
	}, nil).Once()

	svc := networkTestService(t, state, runtime, NetworkConfig{Prefix: "gordon"}, ResourceLimits{})
	_, err := svc.createAndStart(ctx, "blog", "rev-1",
		pinnedService{name: "web", spec: domain.AppService{Name: "web"}}, "op-1", nil)
	require.ErrorIs(t, err, domain.ErrAppStateConflict)
}

// TestCreateAndStart_JoinsDeclaredSharedNetworks proves a service is
// connected only to the shared networks its manifest declares.
func TestCreateAndStart_JoinsDeclaredSharedNetworks(t *testing.T) {
	ctx := context.Background()
	state := outmocks.NewMockAppState(t)
	runtime := outmocks.NewMockContainerRuntime(t)

	private := domain.AppPrivateNetworkName("gordon", "app-1")
	shared := domain.AppSharedNetworkName("gordon", "database")
	state.EXPECT().LoadOwnership(mock.Anything, "blog").
		Return(domain.AppOwnership{App: "blog", ID: "app-1"}, nil).Once()
	runtime.EXPECT().ListNetworks(mock.Anything).Return([]*domain.NetworkInfo{}, nil).Once()
	runtime.EXPECT().CreateNetwork(mock.Anything, private, mock.Anything).Return(nil).Once()
	runtime.EXPECT().CreateNetwork(mock.Anything, shared, mock.MatchedBy(func(cfg domain.NetworkConfig) bool {
		return domain.NetworkOwnedBy(cfg.Labels, domain.AppSharedNetworkLabels("database"))
	})).Return(nil).Once()
	runtime.EXPECT().CreateContainer(mock.Anything, mock.Anything).
		Return(&domain.Container{ID: "c-1", Name: "web"}, nil).Once()
	runtime.EXPECT().ConnectContainerToNetwork(mock.Anything, "c-1", shared, []string{"blog--web"}).Return(nil).Once()
	runtime.EXPECT().UpdateRestartPolicy(mock.Anything, mock.Anything, domain.RestartPolicyAlways).Return(nil).Maybe()
	runtime.EXPECT().StartContainer(mock.Anything, "c-1").Return(nil).Once()
	runtime.EXPECT().InspectContainer(mock.Anything, "c-1").Return(&domain.Container{ID: "c-1", Status: "running", StartedAt: executionStartedAt}, nil).Maybe()

	svc := networkTestService(t, state, runtime, NetworkConfig{Prefix: "gordon"}, ResourceLimits{})
	_, err := svc.createAndStart(ctx, "blog", "rev-1", pinnedService{
		name:           "web",
		spec:           domain.AppService{Name: "web"},
		sharedNetworks: []domain.AppSharedNetwork{{Network: "database", Services: []string{"web"}}},
	}, "op-1", nil)
	require.NoError(t, err)
}

// TestCreateAndStart_RoutesDeclaredReadOnlyVolumeToReadOnlyMount proves a
// manifest volume declared read-only reaches the runtime config as a
// read-only mount instead of a writable one.
func TestCreateAndStart_RoutesDeclaredReadOnlyVolumeToReadOnlyMount(t *testing.T) {
	ctx := context.Background()
	state := outmocks.NewMockAppState(t)
	runtime := outmocks.NewMockContainerRuntime(t)

	private := domain.AppPrivateNetworkName("gordon", "app-1")
	runtimeName := domain.RuntimeVolumeName("blog", "web", "config")
	state.EXPECT().LoadOwnership(mock.Anything, "blog").Return(domain.AppOwnership{App: "blog", ID: "app-1"}, nil)
	state.EXPECT().SaveOwnership(mock.Anything, mock.Anything).Return(nil)
	runtime.EXPECT().ListNetworks(mock.Anything).Return([]*domain.NetworkInfo{}, nil).Once()
	runtime.EXPECT().CreateNetwork(mock.Anything, private, mock.Anything).Return(nil).Once()
	runtime.EXPECT().CreateVolume(mock.Anything, runtimeName, mock.Anything).Return(nil).Once()
	runtime.EXPECT().CreateContainer(mock.Anything, mock.MatchedBy(func(cfg *domain.ContainerConfig) bool {
		_, readOnly := cfg.ReadOnlyVolumes["/config"]
		_, writable := cfg.Volumes["/config"]
		return readOnly && !writable && cfg.ReadOnlyVolumes["/config"] == runtimeName
	})).Return(&domain.Container{ID: "c-1", Name: "web"}, nil).Once()
	runtime.EXPECT().UpdateRestartPolicy(mock.Anything, mock.Anything, domain.RestartPolicyAlways).Return(nil).Maybe()
	runtime.EXPECT().StartContainer(mock.Anything, "c-1").Return(nil).Once()
	runtime.EXPECT().InspectContainer(mock.Anything, "c-1").Return(&domain.Container{ID: "c-1", Status: "running", StartedAt: executionStartedAt}, nil).Maybe()

	svc := networkTestService(t, state, runtime, NetworkConfig{Prefix: "gordon"}, ResourceLimits{})
	_, err := svc.createAndStart(ctx, "blog", "rev-1", pinnedService{
		name: "web",
		spec: domain.AppService{
			Name:    "web",
			Volumes: []domain.AppVolume{{Name: "config", Path: "/config", ReadOnly: true}},
		},
	}, "op-1", nil)
	require.NoError(t, err)
}

// TestCreateAndStart_DistinctAppsNeverShareNetwork proves two apps receive
// different incarnation networks, neither of which is a runtime default.
func TestCreateAndStart_DistinctAppsNeverShareNetwork(t *testing.T) {
	networks := map[string]string{}
	for _, tc := range []struct{ app, id string }{{"blog", "app-1"}, {"shop", "app-2"}} {
		private := domain.AppPrivateNetworkName("gordon", tc.id)
		require.NotEqual(t, "default", private)
		require.NotEqual(t, "bridge", private)
		networks[tc.app] = private
	}
	assert.NotEqual(t, networks["blog"], networks["shop"])
}

// Engines cannot make an existing network internal. Reusing one would leave
// the configured egress block without effect, so it is refused, before a
// serving container is retired.
func TestNetworks_RefuseReuseWithoutConfiguredEgressBlock(t *testing.T) {
	private := &domain.NetworkInfo{Name: domain.AppPrivateNetworkName("gordon", "app-1"), Labels: domain.AppPrivateNetworkLabels("blog", "app-1")}
	shared := &domain.NetworkInfo{Name: domain.AppSharedNetworkName("gordon", "database"), Labels: domain.AppSharedNetworkLabels("database")}
	services := []pinnedService{{name: "web", sharedNetworks: []domain.AppSharedNetwork{{Network: "database", Services: []string{"web"}}}}}

	for name, tc := range map[string]struct {
		internal, privateInternal, sharedInternal, refused bool
	}{
		"private network allows egress": {internal: true, sharedInternal: true, refused: true},
		"shared network allows egress":  {internal: true, privateInternal: true, refused: true},
		"both internal":                 {internal: true, privateInternal: true, sharedInternal: true},
		"policy off":                    {},
		"policy off, internal networks": {privateInternal: true, sharedInternal: true},
	} {
		t.Run(name, func(t *testing.T) {
			private.Internal, shared.Internal = tc.privateInternal, tc.sharedInternal
			runtime := outmocks.NewMockContainerRuntime(t)
			runtime.EXPECT().ListNetworks(mock.Anything).Return([]*domain.NetworkInfo{private, shared}, nil).Maybe()
			svc := networkTestService(t, outmocks.NewMockAppState(t), runtime, NetworkConfig{Prefix: "gordon", Internal: tc.internal}, ResourceLimits{})
			for step, err := range map[string]error{
				"preflight": svc.preflightNetworks(t.Context(), "app-1", services),
				"create":    svc.ensureAppNetworks(t.Context(), "blog", "app-1", svc.resolveAppNetworks("app-1", services[0].sharedNetworks)),
			} {
				if tc.refused {
					require.ErrorIs(t, err, domain.ErrAppStateConflict, step)
					assert.ErrorContains(t, err, "still allows external egress", step)
					continue
				}
				require.NoError(t, err, step)
			}
		})
	}
}

func TestCreateAndStart_StrictProfile(t *testing.T) {
	state, runtime := outmocks.NewMockAppState(t), outmocks.NewMockContainerRuntime(t)
	state.EXPECT().LoadOwnership(mock.Anything, "blog").Return(domain.AppOwnership{App: "blog", ID: "app-1"}, nil).Once()
	runtime.EXPECT().ListNetworks(mock.Anything).Return(nil, nil).Once()
	runtime.EXPECT().CreateNetwork(mock.Anything, mock.Anything, mock.Anything).Return(nil).Once()
	runtime.EXPECT().CreateContainer(mock.Anything, mock.MatchedBy(func(cfg *domain.ContainerConfig) bool {
		return cfg.ReadOnlyRootFS && assert.ObjectsAreEqual([]string{"NET_BIND_SERVICE"}, cfg.CapAdd)
	})).Return(nil, assert.AnError).Once()
	svc := NewService(Deps{State: state, Runtime: runtime, Networks: NetworkConfig{Prefix: "gordon"}, StrictProfile: true}, zerowrap.Default())
	_, err := svc.createAndStart(t.Context(), "blog", "rev-1", pinnedService{name: "web", spec: domain.AppService{Name: "web"}}, "op-1", nil)
	require.ErrorIs(t, err, assert.AnError)
}

// TestCreateAndStart_PublishesAppQualifiedNames proves what each service is
// called on each network: the bare name stays on the app private network.
func TestCreateAndStart_PublishesAppQualifiedNames(t *testing.T) {
	membership := func(network string, services []string, aliases ...string) domain.AppSharedNetwork {
		return domain.AppSharedNetwork{Network: network, Services: services, Aliases: aliases}
	}
	db := []string{"db"}
	for name, tc := range map[string]struct {
		app, hostname string
		memberships   []domain.AppSharedNetwork
		names         map[string][]string
	}{
		"first app": {
			app: "blog", hostname: "blog--db",
			memberships: []domain.AppSharedNetwork{membership("backend", db)},
			names:       map[string][]string{"backend": {"blog--db"}},
		},
		"second app with the same service name": {
			app: "shop", hostname: "shop--db",
			memberships: []domain.AppSharedNetwork{membership("backend", db)},
			names:       map[string][]string{"backend": {"shop--db"}},
		},
		"aliases per network": {
			app: "blog", hostname: "blog--db",
			memberships: []domain.AppSharedNetwork{membership("backend", db, "primary"), membership("reporting", db, "warehouse")},
			names:       map[string][]string{"backend": {"blog--db", "primary"}, "reporting": {"blog--db", "warehouse"}},
		},
		"stored multi-service alias is not published": {
			app: "blog", hostname: "blog--db",
			memberships: []domain.AppSharedNetwork{membership("backend", []string{"db", "web"}, "primary")},
			names:       map[string][]string{"backend": {"blog--db"}},
		},
		"no shared network": {app: "blog", hostname: "db"},
	} {
		t.Run(name, func(t *testing.T) {
			state := outmocks.NewMockAppState(t)
			runtime := outmocks.NewMockContainerRuntime(t)
			state.EXPECT().LoadOwnership(mock.Anything, tc.app).
				Return(domain.AppOwnership{App: tc.app, ID: "app-1"}, nil).Once()
			runtime.EXPECT().ListNetworks(mock.Anything).Return([]*domain.NetworkInfo{}, nil).Once()
			runtime.EXPECT().CreateNetwork(mock.Anything, mock.Anything, mock.Anything).Return(nil).Times(1 + len(tc.names))
			runtime.EXPECT().CreateContainer(mock.Anything, mock.MatchedBy(func(cfg *domain.ContainerConfig) bool {
				return cfg.Hostname == tc.hostname && slices.Equal(cfg.Aliases, db) &&
					cfg.NetworkMode == domain.AppPrivateNetworkName("gordon", "app-1")
			})).Return(&domain.Container{ID: "c-1"}, nil).Once()
			for network, names := range tc.names {
				runtime.EXPECT().ConnectContainerToNetwork(mock.Anything, "c-1", domain.AppSharedNetworkName("gordon", network), names).
					Return(nil).Once()
			}

			svc := networkTestService(t, state, runtime, NetworkConfig{Prefix: "gordon"}, ResourceLimits{})
			_, err := svc.prepareCandidate(t.Context(), tc.app, "rev-1", pinnedService{
				name: "db", spec: domain.AppService{Name: "db"}, sharedNetworks: tc.memberships,
			}, "op-1", nil)
			require.NoError(t, err)
		})
	}
}
