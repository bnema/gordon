package app

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"bnema.dev/zerowrap"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"

	"github.com/bnema/gordon/internal/adapters/out/appstate"
	outmocks "github.com/bnema/gordon/internal/boundaries/out/mocks"
	"github.com/bnema/gordon/internal/domain"
	"github.com/bnema/gordon/internal/usecase/apptraffic"
	"github.com/bnema/gordon/internal/usecase/deployment"
)

const oldPort = 42000

// corruptStore holds a deployed app published on oldPort, one of whose records
// is then overwritten with undecodable bytes.
func corruptStore(t *testing.T, record string) *appstate.Store {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	store, err := appstate.NewStore(dir, zerowrap.Default())
	require.NoError(t, err)
	require.NoError(t, store.AcceptApply(ctx, domain.AppApplyIntent{
		Intent: "apply-1", App: "blog", Revision: "rev-1",
		Spec: domain.AppSpec{Name: "blog", Services: []domain.AppService{httpAppSpec()}},
	}))
	active := servedActive("c-1", oldPort)
	web := active.Services["web"]
	web.EffectiveRevision = "rev-1"
	active.Services["web"] = web
	require.NoError(t, store.SaveActive(ctx, active))
	require.NoError(t, store.RegisterBackendBinds(ctx, []domain.AppListenerReservation{{
		Proto: "tcp", IP: "127.0.0.1", Port: oldPort, App: "blog", Service: "web",
		Owner: domain.OwnerGordonBackend, ContainerID: "c-1",
	}}))
	require.NoError(t, store.Close())

	db, err := bolt.Open(filepath.Join(dir, "apps", "state.db"), 0o600, &bolt.Options{Timeout: time.Second})
	require.NoError(t, err)
	require.NoError(t, db.Update(func(tx *bolt.Tx) error {
		bucket := tx.Bucket([]byte("apps")).Bucket([]byte("blog"))
		if record == "apply intent" {
			intents, err := bucket.CreateBucketIfNotExists([]byte("intents"))
			if err != nil {
				return err
			}
			return intents.Put([]byte("apply-broken"), []byte("{nope"))
		}
		if record == "effective revision" {
			return bucket.Bucket([]byte("revisions")).Put([]byte("rev-1"), []byte("{nope"))
		}
		return bucket.Put([]byte(record), []byte("{nope"))
	}))
	require.NoError(t, db.Close())

	store, err = appstate.NewStore(dir, zerowrap.Default())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	return store
}

func publishedCorruptApp(t *testing.T, record string) (*appstate.Store, *appTrafficPublisher, *apptraffic.HostIndex) {
	t.Helper()
	store := corruptStore(t, record)
	index := apptraffic.NewHostIndex()
	publisher := newReadyTrafficPublisher(&services{
		appState: store, appActivator: apptraffic.NewActivator(zerowrap.Default()), appHostIndex: index,
	}, edgeConfig())
	publisher.applyGraph = func(context.Context, Config, appHostRoutes) error { return nil }
	require.NoError(t, publisher.RebuildTraffic(context.Background()))
	require.Equal(t, oldPort, resolvedPort(index))
	return store, publisher, index
}

// resolvedPort is the port the host resolves to, zero when it has no backend.
func resolvedPort(index *apptraffic.HostIndex) int {
	backend, _, ok := index.LookupRoute("blog.example.com")
	if !ok || !backend.Resolved() {
		return 0
	}
	return backend.Port
}

func TestAppTrafficPublisher_WithdrawsAppWithUnreadableRecord(t *testing.T) {
	for _, record := range []string{"desired", "effective revision"} {
		for name, withdraw := range map[string]func(context.Context, *appTrafficPublisher) error{
			"withdraw": func(ctx context.Context, p *appTrafficPublisher) error {
				return p.WithdrawService(ctx, "blog", "web")
			},
			"hold": func(ctx context.Context, p *appTrafficPublisher) error {
				return p.HoldService(ctx, "blog", "web", time.Now().Add(time.Minute))
			},
		} {
			t.Run(record+"/"+name, func(t *testing.T) {
				ctx := context.Background()
				store, publisher, index := publishedCorruptApp(t, record)
				before, err := store.LoadCheckpoint(ctx)
				require.NoError(t, err)

				require.NoError(t, withdraw(ctx, publisher))

				assert.Zero(t, resolvedPort(index))
				require.NoError(t, publisher.RebuildTraffic(ctx))
				assert.Zero(t, resolvedPort(index))
				after, err := store.LoadCheckpoint(ctx)
				require.NoError(t, err)
				assert.Equal(t, before.Reservations, after.Reservations)
			})
		}
	}
}

// ACTIVE can become unreadable while the daemon runs. Its binds cannot be
// cleared then, so the app must leave the live routes, and only that app.
func TestAppTrafficPublisher_UnroutesAppWhoseActiveBecameUnreadable(t *testing.T) {
	for name, withdraw := range map[string]func(context.Context, *appTrafficPublisher) error{
		"withdraw": func(ctx context.Context, p *appTrafficPublisher) error {
			return p.WithdrawService(ctx, "blog", "web")
		},
		"hold": func(ctx context.Context, p *appTrafficPublisher) error {
			return p.HoldService(ctx, "blog", "web", time.Now().Add(time.Minute))
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			state := outmocks.NewMockAppState(t)
			svc, index := newPublisherServices(state)
			healthy := domain.AppActive{App: "shop", Services: map[string]domain.AppEffectiveService{
				"web": {Container: "c-2", BackendBinds: map[int]int{8080: 42001}, Spec: domain.AppService{
					Name: "web", HTTP: []domain.AppHTTPInterface{{Host: "shop.example.com", Port: 8080}},
				}},
			}}
			unreadable := false
			state.EXPECT().ListApps(mock.Anything).Return([]string{"blog", "shop"}, nil)
			state.EXPECT().LoadIntent(mock.Anything, mock.Anything).Return(domain.AppStopIntent{}, nil)
			state.EXPECT().LoadActive(mock.Anything, "shop").Return(healthy, true, nil)
			state.EXPECT().LoadActive(mock.Anything, "blog").RunAndReturn(func(context.Context, string) (domain.AppActive, bool, error) {
				if unreadable {
					return domain.AppActive{}, false, domain.ErrAppStateCorrupt
				}
				return servedActive("c-1", oldPort), true, nil
			})
			state.EXPECT().ClearServiceBinds(mock.Anything, "blog", "web").Return(domain.ErrAppStateCorrupt)
			publisher := newReadyTrafficPublisher(svc, edgeConfig())
			publisher.applyGraph = func(context.Context, Config, appHostRoutes) error { return nil }
			require.NoError(t, publisher.RebuildTraffic(ctx))
			require.Equal(t, oldPort, resolvedPort(index))
			unreadable = true

			err := withdraw(ctx, publisher)

			require.ErrorIs(t, err, domain.ErrAppStateCorrupt)
			assert.Zero(t, resolvedPort(index))
			_, _, ok := index.LookupRoute("shop.example.com")
			assert.True(t, ok, "the healthy app stays routed")
			_, held := svc.appHolds.Until("blog", "web")
			assert.False(t, held)

			publisher.applyGraph = func(context.Context, Config, appHostRoutes) error { return assert.AnError }
			err = withdraw(ctx, publisher)
			require.ErrorIs(t, err, domain.ErrAppStateCorrupt)
			assert.ErrorIs(t, err, assert.AnError)
		})
	}
}

const healthyPort, newPort = 42001, 43000

// After a restart of Gordon, recovery verifies every app anew. An app whose
// binds can be read and written stays online, on its current port only.
func TestReconcile_KeepsAppWithUnreadableRecordOnline(t *testing.T) {
	for _, record := range []string{"desired", "apply intent", "effective revision"} {
		for name, port := range map[string]int{"same port": oldPort, "new port after a restart": newPort} {
			t.Run(record+"/"+name, func(t *testing.T) {
				ctx := context.Background()
				store := corruptStore(t, record)
				shop := domain.AppService{Name: "web", HTTP: []domain.AppHTTPInterface{{Host: "shop.example.com", Port: 8080}}}
				require.NoError(t, store.AcceptApply(ctx, domain.AppApplyIntent{
					Intent: "apply-1", App: "shop", Revision: "rev-1",
					Spec: domain.AppSpec{Name: "shop", Services: []domain.AppService{shop}},
				}))
				require.NoError(t, store.SaveActive(ctx, domain.AppActive{App: "shop", Services: map[string]domain.AppEffectiveService{
					"web": {Container: "c-2", EffectiveRevision: "rev-1", Spec: shop, BackendBinds: map[int]int{8080: healthyPort}},
				}}))

				current, startedAt := oldPort, time.Now().Add(-time.Hour)
				runtime := outmocks.NewMockContainerRuntime(t)
				for container, bound := range map[string]*int{"c-1": &current, "c-2": new(healthyPort)} {
					runtime.EXPECT().InspectContainer(mock.Anything, container).RunAndReturn(func(context.Context, string) (*domain.Container, error) {
						return &domain.Container{ID: container, Status: "running", StartedAt: startedAt}, nil
					}).Maybe()
					runtime.EXPECT().IsContainerRunning(mock.Anything, container).Return(true, nil).Maybe()
					runtime.EXPECT().GetContainerHealthStatus(mock.Anything, container).Return("", false, nil).Maybe()
					runtime.EXPECT().GetContainerBackendBinds(mock.Anything, container, mock.Anything).RunAndReturn(
						func(context.Context, string, []domain.ContainerBackendPort) ([]domain.ContainerBackendBind, error) {
							return []domain.ContainerBackendBind{{ContainerPort: 8080, HostPort: *bound, Protocol: domain.NetworkProtocolTCP}}, nil
						}).Maybe()
				}
				index := apptraffic.NewHostIndex()
				publisher := newReadyTrafficPublisher(&services{
					appState: store, appActivator: apptraffic.NewActivator(zerowrap.Default()), appHostIndex: index,
				}, edgeConfig())
				publisher.applyGraph = func(context.Context, Config, appHostRoutes) error { return nil }
				svc := deployment.NewService(deployment.Deps{State: store, Runtime: runtime, Traffic: publisher}, zerowrap.Default())

				// The boot start is an operation, which the broken app refuses.
				_ = svc.ReconcileBoot(ctx)
				if port != current {
					current, startedAt = port, time.Now()
				}
				for range 2 {
					require.NoError(t, svc.ReconcileRunning(ctx))
					require.NoError(t, publisher.RebuildTraffic(ctx))
					assert.Equal(t, port, resolvedPort(index))
					healthy, _, ok := index.LookupRoute("shop.example.com")
					require.True(t, ok)
					assert.Equal(t, healthyPort, healthy.Port)
				}
			})
		}
	}
}
