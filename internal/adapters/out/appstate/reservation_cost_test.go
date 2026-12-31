package appstate_test

import (
	"context"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bnema/gordon/internal/domain"
)

// An app stored above the reservation limit, with every service running on one
// shared network, is still recovered at boot without building every short name
// once per service or comparing every claim with every other one.
func TestStore_RecoversAppAboveReservationLimit(t *testing.T) {
	const services = 6000
	ctx := context.Background()
	store := newTestStore(t)
	spec := domain.AppSpec{Name: "blog", Networks: []domain.AppSharedNetwork{{Network: "back"}}}
	active := domain.AppActive{App: "blog", Services: map[string]domain.AppEffectiveService{}}
	for i := range services {
		service := domain.AppService{Name: "s" + strconv.Itoa(i)}
		spec.Services = append(spec.Services, service)
		spec.Networks[0].Services = append(spec.Networks[0].Services, service.Name)
		active.Services[service.Name] = domain.AppEffectiveService{EffectiveRevision: "rev-1", Spec: service}
	}
	require.ErrorIs(t, domain.CheckReservationLimit(spec), domain.ErrInvalidAppSpec)
	intent := testIntent("blog", "rev-1")
	intent.Spec = spec
	require.NoError(t, store.AcceptApply(ctx, intent))

	start := time.Now()
	require.NoError(t, store.SaveActive(ctx, active))
	// A committed apply of an older version waits for recovery.
	next := testIntentAfter("blog", "rev-2", "rev-1")
	next.Spec = spec
	require.NoError(t, store.StageApply(ctx, next))
	require.NoError(t, store.CommitApply(ctx, "blog", next.Intent))
	require.NoError(t, store.Recover(ctx))
	require.NoError(t, store.ReplaceBackendBinds(ctx, nil))

	assert.Less(t, time.Since(start), 90*time.Second)
	desired, _, err := store.LoadDesired(ctx, "blog")
	require.NoError(t, err)
	assert.Equal(t, "rev-2", desired.Revision)
	reserved, _ := claimsOf(t, store, "blog")
	assert.Len(t, reserved, 2*services)
}
