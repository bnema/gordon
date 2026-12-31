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

// An app stored above the reservation limit, with every service running on every
// shared network, is still recovered at boot without building every short name
// once per service or comparing every claim with every other one.
func TestStore_RecoversAppAboveReservationLimit(t *testing.T) {
	const services, networks = 101, 50
	ctx := context.Background()
	store := newTestStore(t)
	spec := domain.AppSpec{Name: "blog"}
	active := domain.AppActive{App: "blog", Services: map[string]domain.AppEffectiveService{}}
	for i := range services {
		service := domain.AppService{Name: "s" + strconv.Itoa(i)}
		spec.Services = append(spec.Services, service)
		active.Services[service.Name] = domain.AppEffectiveService{EffectiveRevision: "rev-1", Spec: service}
	}
	members := make([]string, 0, services)
	for _, service := range spec.Services {
		members = append(members, service.Name)
	}
	for i := range networks {
		spec.Networks = append(spec.Networks, domain.AppSharedNetwork{Network: "n" + strconv.Itoa(i), Services: members})
	}
	require.ErrorIs(t, domain.CheckReservationLimit(spec), domain.ErrInvalidAppSpec)
	intent := testIntent("blog", "rev-1")
	intent.Spec = spec

	start := time.Now()
	require.NoError(t, store.AcceptApply(ctx, intent))
	require.NoError(t, store.SaveActive(ctx, active))
	// A committed apply of an older version waits for recovery.
	next := testIntentAfter("blog", "rev-2", "rev-1")
	next.Spec = spec
	require.NoError(t, store.StageApply(ctx, next))
	require.NoError(t, store.CommitApply(ctx, "blog", next.Intent))
	require.NoError(t, store.Recover(ctx))
	require.NoError(t, store.ReplaceBackendBinds(ctx, nil))

	assert.Less(t, time.Since(start), 20*time.Second)
	desired, _, err := store.LoadDesired(ctx, "blog")
	require.NoError(t, err)
	assert.Equal(t, "rev-2", desired.Revision)
	reserved, _ := claimsOf(t, store, "blog")
	assert.Len(t, reserved, 2*services*networks)
}
