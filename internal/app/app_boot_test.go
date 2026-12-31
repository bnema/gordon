package app

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"bnema.dev/zerowrap"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	trafficadapter "github.com/bnema/gordon/internal/adapters/in/traffic"
	"github.com/bnema/gordon/internal/adapters/out/appstate"
	outmocks "github.com/bnema/gordon/internal/boundaries/out/mocks"
	"github.com/bnema/gordon/internal/domain"
	"github.com/bnema/gordon/internal/usecase/apptraffic"
	configusecase "github.com/bnema/gordon/internal/usecase/config"
	"github.com/bnema/gordon/internal/usecase/deployment"
	"github.com/bnema/gordon/internal/usecase/traffic"
)

// edgeConfig is an installation that can serve app hosts.
func edgeConfig() Config {
	return Config{EntryPoints: map[string]traffic.EntryPointConfig{"edge": {Address: ":443", Protocol: domain.EntryPointProtocolSmartTCP}}}
}

// newReadyTrafficPublisher is a publisher past the boot preparation, for tests
// about publication itself.
func newReadyTrafficPublisher(svc *services, cfg Config) *appTrafficPublisher {
	publisher := newAppTrafficPublisher(svc, cfg)
	publisher.appsReady = func() bool { return true }
	return publisher
}

type orderRecorder struct {
	steps []string
	err   error
}

func (r *orderRecorder) PrepareBoot(context.Context) error {
	r.steps = append(r.steps, "prepare")
	return r.err
}

func (r *orderRecorder) Watch(context.Context, func()) error {
	r.steps = append(r.steps, "watch")
	return nil
}

// Run calls prepareThenWatch before runServers, which starts every listener
// and the admin socket.
func TestPrepareThenWatch(t *testing.T) {
	for _, prepareErr := range []error{nil, assert.AnError} {
		recorder := &orderRecorder{err: prepareErr}
		require.NoError(t, prepareThenWatch(t.Context(), recorder, recorder, &coordinatorRecorder{}))
		assert.Equal(t, []string{"prepare", "watch"}, recorder.steps)
	}
}

// No publication path carries an app while unprepared; the graph, with its
// external routes, is still applied.
func TestAppTrafficPublisher_UnpreparedPublishesNoApp(t *testing.T) {
	ctx := t.Context()
	state := outmocks.NewMockAppState(t)
	svc, index := newPublisherServices(state)
	state.EXPECT().LoadActive(mock.Anything, "blog").Return(servedActive("c-1", 32770), true, nil)
	state.EXPECT().SaveActive(mock.Anything, mock.Anything).Return(nil)
	v := viper.New()
	v.Set("external_routes", map[string]any{"ext.example.com": "192.0.2.1:80"})
	svc.configSvc = configusecase.NewService(v, nil)
	require.NoError(t, svc.configSvc.Load(ctx))
	svc.trafficManager = trafficadapter.NewManager()
	defer func() { require.NoError(t, svc.trafficManager.Shutdown(context.Background())) }()
	svc.appDeploySvc = deployment.NewService(deployment.Deps{GateOnBootPreparation: true}, zerowrap.Default())

	cfg := Config{EntryPoints: map[string]traffic.EntryPointConfig{
		"edge": {Address: freeTCPAddress(t), Protocol: domain.EntryPointProtocolSmartTCP},
	}}
	publisher := newAppTrafficPublisher(svc, cfg)
	apply, applies := publisher.applyGraph, 0
	publisher.applyGraph = func(ctx context.Context, cfg Config, hosts appHostRoutes) error {
		applies++
		assert.Empty(t, hosts.AppHosts())
		assert.Empty(t, hosts.L4Entries())
		return apply(ctx, cfg, hosts)
	}
	require.NoError(t, publisher.RebuildWithConfig(ctx, cfg))
	var routers []string
	for _, router := range svc.trafficManager.Status().Routers {
		routers = append(routers, fmt.Sprintf("%+v", router))
	}
	assert.Contains(t, strings.Join(routers, " "), "ext.example.com")
	require.NoError(t, publisher.RebuildTraffic(ctx))
	require.NoError(t, publisher.HoldService(ctx, "blog", "web", time.Now().Add(time.Minute)))
	require.NoError(t, publisher.WithdrawService(ctx, "blog", "web"))

	assert.Equal(t, 4, applies)
	_, _, ok := index.LookupRoute("blog.example.com")
	assert.False(t, ok)
}

func TestPreparedAppStateHidesRecordedBinds(t *testing.T) {
	ready := false
	state := preparedAppState{
		AppStateReader: stubAppState{active: servedActive("c-1", 32770)},
		ready:          func() bool { return ready },
	}
	active, ok, err := state.LoadActive(t.Context(), "blog")
	require.NoError(t, err)
	require.True(t, ok)
	assert.Empty(t, active.Services["web"].BackendBinds)

	ready = true
	active, _, err = state.LoadActive(t.Context(), "blog")
	require.NoError(t, err)
	assert.Equal(t, 32770, active.Services["web"].BackendBinds[8080])
}

// flakyReplaceStore is the real store with a bind replacement that fails once.
type flakyReplaceStore struct {
	*appstate.Store
	failed bool
}

func (s *flakyReplaceStore) ReplaceBackendBinds(ctx context.Context, live []domain.AppBackendBinds) error {
	if !s.failed {
		s.failed = true
		return assert.AnError
	}
	return s.Store.ReplaceBackendBinds(ctx, live)
}

// ACTIVE records a port for app a that the engine now gives to app b. While
// the replacement has not succeeded, and after, a never resolves to it.
func TestStaleRecordedPortIsNeverRouted(t *testing.T) {
	const reused, moved, previous = 42000, 42001, 42002
	ctx := t.Context()
	real, err := appstate.NewStore(t.TempDir(), zerowrap.Default())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, real.Close()) })
	store := &flakyReplaceStore{Store: real}
	runtime := outmocks.NewMockContainerRuntime(t)
	started := time.Unix(1000, 0)
	for app, ports := range map[string]struct{ recorded, live int }{"a": {reused, moved}, "b": {previous, reused}} {
		container := "c-" + app
		spec := httpAppSpec()
		spec.HTTP[0].Host = app + ".example.com"
		require.NoError(t, store.SaveIntent(ctx, domain.AppStopIntent{App: app}))
		require.NoError(t, store.SaveActive(ctx, domain.AppActive{App: app, Services: map[string]domain.AppEffectiveService{
			"web": {Container: container, EffectiveRevision: "rev-1", Spec: spec, BackendBinds: map[int]int{8080: ports.recorded}},
		}}))
		runtime.EXPECT().IsContainerRunning(mock.Anything, container).Return(true, nil).Maybe()
		runtime.EXPECT().InspectContainer(mock.Anything, container).
			Return(&domain.Container{ID: container, Status: "running", StartedAt: started}, nil).Maybe()
		runtime.EXPECT().GetContainerHealthStatus(mock.Anything, container).Return("", false, nil).Maybe()
		runtime.EXPECT().GetContainerBackendBinds(mock.Anything, container, mock.Anything).
			Return([]domain.ContainerBackendBind{{ContainerPort: 8080, HostPort: ports.live, Protocol: domain.NetworkProtocolTCP}}, nil).Maybe()
	}

	svc := &services{appState: store, appActivator: apptraffic.NewActivator(zerowrap.Default()), appHostIndex: apptraffic.NewHostIndex()}
	// App hosts are only projected when an entrypoint can serve them.
	cfg := edgeConfig()
	publisher := newAppTrafficPublisher(svc, cfg)
	svc.appTrafficPublisher = publisher
	svc.appDeploySvc = deployment.NewService(deployment.Deps{
		State: store, Runtime: runtime, Traffic: publisher, GateOnBootPreparation: true,
	}, zerowrap.Default()).WithProbeDeps(deployment.NewTestProbeDeps(runtime,
		func(context.Context, string, string) (int, error) { return 200, nil },
		func(context.Context, string) error { return nil }))
	neverReused := func(index *apptraffic.HostIndex) {
		backend, _, ok := index.LookupRoute("a.example.com")
		assert.False(t, ok && backend.Resolved() && backend.Port == reused, "a resolves to the port of b")
	}
	publisher.applyGraph = func(_ context.Context, _ Config, hosts appHostRoutes) error {
		neverReused(hosts.(*apptraffic.HostIndex))
		return nil
	}

	require.ErrorIs(t, svc.appDeploySvc.PrepareBoot(ctx), assert.AnError)
	require.NoError(t, publisher.RebuildWithConfig(ctx, cfg))
	require.NoError(t, publisher.RebuildTraffic(ctx))
	neverReused(svc.appHostIndex)
	_, err = svc.appDeploySvc.Start(ctx, "a", "refused")
	require.ErrorIs(t, err, domain.ErrAppsNotPrepared)

	// The monitor pass retries, then publishes.
	require.NoError(t, svc.appDeploySvc.ReconcileRunning(ctx))
	neverReused(svc.appHostIndex)
	for host, port := range map[string]int{"a.example.com": moved, "b.example.com": reused} {
		backend, _, ok := svc.appHostIndex.LookupRoute(host)
		require.True(t, ok, host)
		assert.Equal(t, port, backend.Port, host)
	}
	_, err = svc.appDeploySvc.Start(ctx, "a", "accepted")
	require.NoError(t, err)
}
