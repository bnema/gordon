package appstate_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bnema/gordon/internal/domain"
)

func TestStore_ReleaseBackendClaim(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)
	binds := domain.AppBackendBinds{
		App: "blog", Service: "web", ContainerID: "c-1",
		TCP: map[int]int{80: 32000, 81: 32001},
		UDP: map[int]int{80: 32000},
	}
	require.NoError(t, store.SaveActive(ctx, domain.AppActive{App: "blog", Services: map[string]domain.AppEffectiveService{
		"web": {Container: "c-1", BackendBinds: map[int]int{80: 32000, 81: 32001}, UDPBackendBinds: map[int]int{80: 32000}},
	}}))
	require.NoError(t, store.RegisterBackendBinds(ctx, binds.Claims()))
	released := backendClaim("blog", "web", "c-1", 32000)

	// A claim of another owner or container is not recorded: nothing changes.
	for _, absent := range []domain.AppListenerReservation{
		backendClaim("shop", "web", "c-1", 32000),
		backendClaim("blog", "web", "c-2", 32000),
		backendClaim("blog", "web", "c-1", 32002),
	} {
		require.NoError(t, store.ReleaseBackendClaim(ctx, absent))
	}
	checkpoint, err := store.LoadCheckpoint(ctx)
	require.NoError(t, err)
	assert.ElementsMatch(t, binds.Claims(), checkpoint.Reservations)

	require.NoError(t, store.ReleaseBackendClaim(ctx, released))

	checkpoint, err = store.LoadCheckpoint(ctx)
	require.NoError(t, err)
	udp := released
	udp.Proto = "udp"
	assert.ElementsMatch(t, []domain.AppListenerReservation{backendClaim("blog", "web", "c-1", 32001), udp}, checkpoint.Reservations)
	active, _, err := store.LoadActive(ctx, "blog")
	require.NoError(t, err)
	assert.Equal(t, map[int]int{81: 32001}, active.Services["web"].BackendBinds)
	assert.Equal(t, map[int]int{80: 32000}, active.Services["web"].UDPBackendBinds)
}
