package appstate_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"bnema.dev/zerowrap"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/bnema/gordon/internal/adapters/out/appstate"
	outmocks "github.com/bnema/gordon/internal/boundaries/out/mocks"
	"github.com/bnema/gordon/internal/domain"
	"github.com/bnema/gordon/internal/usecase/apps"
	"github.com/bnema/gordon/internal/usecase/apptraffic"
	"github.com/bnema/gordon/internal/usecase/deployment"
)

// seedRunning stores a deployed app with one recorded backend bind.
func seedRunning(t *testing.T, store *appstate.Store, app string, port int) {
	t.Helper()
	ctx := context.Background()
	require.NoError(t, store.AcceptApply(ctx, testIntent(app, "rev-1")))
	require.NoError(t, store.SaveActive(ctx, domain.AppActive{App: app, Services: map[string]domain.AppEffectiveService{
		"web": {
			Container: "c-" + app, EffectiveRevision: "rev-1", BackendBinds: map[int]int{8080: port},
			Spec: domain.AppService{Name: "web", HTTP: []domain.AppHTTPInterface{{Host: app + ".example.com", Port: 8080}}},
		},
	}}))
	require.NoError(t, store.RegisterBackendBinds(ctx, []domain.AppListenerReservation{backendClaim(app, "web", "c-"+app, port)}))
}

func liveBind(app string, port int) domain.AppBackendBinds {
	return domain.AppBackendBinds{App: app, Service: "web", ContainerID: "c-" + app, TCP: map[int]int{8080: port}}
}

func claimsOf(t *testing.T, store *appstate.Store, app string) (public []domain.AppListenerReservation, backendPorts []int) {
	t.Helper()
	checkpoint, err := store.LoadCheckpoint(context.Background())
	require.NoError(t, err)
	for _, res := range checkpoint.Reservations {
		switch {
		case res.App != app:
		case res.Owner == domain.OwnerGordonBackend:
			backendPorts = append(backendPorts, res.Port)
		default:
			public = append(public, res)
		}
	}
	return public, backendPorts
}

func deployOp(app, key string) domain.AppOperation {
	return domain.AppOperation{Op: key, App: app, Kind: domain.AppOperationKindDeploy, Request: domain.AppOperationRequestFor("deploy", app, "", "")}
}

var corruptRecords = []string{"apply intent", "desired", "active", "stop intent"}

// One unreadable record must cost its own app, never the others. The broken app
// sorts first, so it is met before the healthy one.
func TestStore_CorruptAppIsIsolated(t *testing.T) {
	for _, record := range corruptRecords {
		t.Run(record, func(t *testing.T) {
			ctx := context.Background()
			store := newTestStore(t)
			seedRunning(t, store, "broken", 42000)
			seedRunning(t, store, "healthy", 42001)
			reserved, _ := claimsOf(t, store, "broken")
			require.NotEmpty(t, reserved)
			// A committed apply of each app waits for recovery.
			for _, app := range []string{"broken", "healthy"} {
				intent := testIntentAfter(app, "rev-2", "rev-1")
				intent.Intent += "-" + app
				intent.Spec.Services[0].HTTP[0].Host = "new-" + app + ".example.com"
				require.NoError(t, store.StageApply(ctx, intent))
				require.NoError(t, store.CommitApply(ctx, app, intent.Intent))
			}
			require.NoError(t, appstate.CorruptRecordForTest(store, "broken", record))

			require.NoError(t, store.Recover(ctx))

			desired, _, err := store.LoadDesired(ctx, "healthy")
			require.NoError(t, err)
			assert.Equal(t, "rev-2", desired.Revision)
			// Recovery does not read the stop intent.
			if record != "stop intent" {
				revisions, err := store.ListRevisions(ctx, "broken")
				require.NoError(t, err)
				assert.Equal(t, []string{"rev-1"}, revisions, "no partial write")
				public, _ := claimsOf(t, store, "broken")
				assert.Equal(t, reserved, public)
			}
			reserved, _ = claimsOf(t, store, "broken")

			require.NoError(t, store.ReplaceBackendBinds(ctx, []domain.AppBackendBinds{liveBind("broken", 43000), liveBind("healthy", 43001)}))

			public, ports := claimsOf(t, store, "broken")
			assert.Equal(t, reserved, public)
			assert.Equal(t, []int{43000}, ports)
			if record != "active" {
				active, _, err := store.LoadActive(ctx, "broken")
				require.NoError(t, err)
				assert.Equal(t, map[int]int{8080: 43000}, active.Services["web"].BackendBinds)
			}
			active, _, err := store.LoadActive(ctx, "healthy")
			require.NoError(t, err)
			assert.Equal(t, map[int]int{8080: 43001}, active.Services["web"].BackendBinds)

			requireRefused := func(err error) {
				t.Helper()
				require.ErrorIs(t, err, domain.ErrAppStateCorrupt)
				assert.Contains(t, err.Error(), "corrupt "+record)
				assert.Contains(t, err.Error(), `of app "broken"`)
				assert.Equal(t, 1, strings.Count(err.Error(), `"broken"`), err.Error())
			}
			_, _, err = store.ClaimOperation(ctx, deployOp("broken", "op-1"))
			requireRefused(err)
			requireRefused(store.SaveOperation(ctx, deployOp("broken", "op-2")))
			requireRefused(store.StageApply(ctx, testIntentAfter("broken", "rev-3", "rev-1")))

			_, claimed, err := store.ClaimOperation(ctx, deployOp("healthy", "op-1"))
			require.NoError(t, err)
			assert.True(t, claimed)
			require.NoError(t, store.AcceptApply(ctx, testIntentAfter("healthy", "rev-3", "rev-2")))
		})
	}
}

// Recovery reads the effective revisions too: an unreadable one must not let an
// operation run beside an apply that could not be materialized.
func TestStore_CorruptEffectiveRevisionRefusesMutations(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)
	seedRunning(t, store, "broken", 42000)
	require.NoError(t, store.AcceptApply(ctx, testIntentAfter("broken", "rev-2", "rev-1")))
	intent := testIntentAfter("broken", "rev-3", "rev-2")
	require.NoError(t, store.StageApply(ctx, intent))
	require.NoError(t, store.CommitApply(ctx, "broken", intent.Intent))
	require.NoError(t, appstate.CorruptRecordForTest(store, "broken", "revision rev-1"))

	require.NoError(t, store.Recover(ctx))

	_, _, err := store.ClaimOperation(ctx, deployOp("broken", "op-1"))
	require.ErrorIs(t, err, domain.ErrAppStateCorrupt)
	assert.Contains(t, err.Error(), `corrupt revision rev-1 of app "broken"`)
}

func TestStore_CorruptCheckpointAndOtherErrorsStayFatal(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)
	seedRunning(t, store, "healthy", 42001)

	canceled, cancel := context.WithCancel(ctx)
	cancel()
	require.ErrorIs(t, store.Recover(canceled), context.Canceled)
	require.ErrorIs(t, store.ReplaceBackendBinds(canceled, nil), context.Canceled)

	require.NoError(t, appstate.CorruptCheckpointForTest(store, func([]byte) []byte { return []byte("{nope") }))
	require.ErrorIs(t, store.Recover(ctx), domain.ErrAppStateCorrupt)
	require.ErrorIs(t, store.ReplaceBackendBinds(ctx, nil), domain.ErrAppStateCorrupt)

	require.NoError(t, store.Close())
	require.Error(t, store.Recover(ctx))
	require.Error(t, store.ReplaceBackendBinds(ctx, nil))
}

// Boot preparation and publication go through with one broken app.
func TestPrepareBoot_PublishesHealthyAppBesideCorruptOne(t *testing.T) {
	for _, record := range corruptRecords {
		t.Run(record, func(t *testing.T) {
			ctx := context.Background()
			store := newTestStore(t)
			seedRunning(t, store, "broken", 42000)
			seedRunning(t, store, "healthy", 42001)
			require.NoError(t, appstate.CorruptRecordForTest(store, "broken", record))
			runtime := outmocks.NewMockContainerRuntime(t)
			for app, port := range map[string]int{"broken": 42000, "healthy": 42001} {
				runtime.EXPECT().IsContainerRunning(mock.Anything, "c-"+app).Return(true, nil).Maybe()
				runtime.EXPECT().GetContainerBackendBinds(mock.Anything, "c-"+app, mock.Anything).
					Return([]domain.ContainerBackendBind{{ContainerPort: 8080, HostPort: port, Protocol: domain.NetworkProtocolTCP}}, nil).Maybe()
			}
			svc := deployment.NewService(deployment.Deps{State: store, Runtime: runtime}, zerowrap.Default())

			require.NoError(t, svc.PrepareBoot(ctx))

			index := apptraffic.NewHostIndex()
			require.NoError(t, apptraffic.NewActivator(zerowrap.Default()).
				RebuildHostIndex(ctx, index, store, nil, apptraffic.NewHolds(), nil))
			var hosts []string
			for _, host := range index.AppHosts() {
				hosts = append(hosts, host.Host)
			}
			assert.Contains(t, hosts, "healthy.example.com")
			// A readable ACTIVE and stop intent keep the broken app routed.
			if record == "desired" || record == "apply intent" {
				assert.Contains(t, hosts, "broken.example.com")
			} else {
				assert.NotContains(t, hosts, "broken.example.com")
			}
		})
	}
}

// The desired revision read beside an unreadable apply intent may be outdated:
// apply must neither answer "no change" nor diff against it.
func TestApply_RefusesToCompareWithUnreadableState(t *testing.T) {
	for name, opts := range map[string]apps.ApplyOptions{"equal manifest": {}, "dry run": {DryRun: true}} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			store := newTestStore(t)
			svc := apps.NewService(store, zerowrap.Default())
			spec := domain.AppSpec{Name: "blog", Services: []domain.AppService{{
				Name: "web", Image: "img:1", StopGrace: 10 * time.Second,
				Readiness: domain.AppReadiness{Type: "none", Timeout: 30 * time.Second},
			}}}
			_, _, err := svc.Apply(ctx, spec, []byte("manifest"), apps.ApplyOptions{})
			require.NoError(t, err)
			require.NoError(t, appstate.CorruptRecordForTest(store, "blog", "apply intent"))

			result, dry, err := svc.Apply(ctx, spec, []byte("manifest"), opts)

			require.ErrorIs(t, err, domain.ErrAppStateCorrupt)
			assert.Nil(t, result)
			assert.Nil(t, dry)
		})
	}
}
