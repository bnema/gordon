package appstate_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bnema/gordon/internal/adapters/out/appstate"
	"github.com/bnema/gordon/internal/domain"
)

// Finishing an operation leaves no more than the retained finished journals,
// without dropping the one that finishes, unfinished ones, or those a recovery
// inhibition names.
func TestStore_SweepsWhenAnOperationFinishes(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)
	require.NoError(t, store.AcceptApply(ctx, testIntent("blog", "rev-1")))
	start := time.Now().UTC()
	key := func(i int) string { return fmt.Sprintf("op-%04d", i) }
	save := func(i int, outcome string) {
		op := deployOp("blog", key(i))
		op.StartedAt, op.Outcome = start.Add(time.Duration(i)*time.Second), outcome
		require.NoError(t, store.SaveOperation(ctx, op))
	}
	exists := func(i int) bool {
		_, err := store.LoadOperation(ctx, "blog", key(i))
		return err == nil
	}
	const (
		oldest    = 0 // finishes last, although it started first
		running   = 1
		inhibited = 2
		first     = 3
		last      = first + domain.AppOperationRetention
	)
	save(oldest, "")
	save(running, "")
	save(inhibited, "failed")
	require.NoError(t, store.SaveRecoveryInhibition(ctx, domain.AppRecoveryInhibition{
		App: "blog", Service: "web", ContainerID: "c1", Operation: key(inhibited),
	}))
	for i := first; i < last; i++ {
		save(i, "succeeded")
	}

	save(oldest, "succeeded")

	assert.True(t, exists(oldest), "the journal being written stays")
	assert.True(t, exists(running))
	assert.True(t, exists(inhibited))
	assert.False(t, exists(first), "the oldest other finished journal goes")
	kept := 0
	for i := first; i < last; i++ {
		if exists(i) {
			kept++
		}
	}
	assert.Equal(t, domain.AppOperationRetention, kept+1)
}

// An unreadable journal elsewhere must not keep an outcome from being recorded.
func TestStore_RecordsOutcomeBesideUnreadableJournal(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)
	require.NoError(t, store.AcceptApply(ctx, testIntent("blog", "rev-1")))
	op := deployOp("blog", "op-1")
	require.NoError(t, store.SaveOperation(ctx, op))
	require.NoError(t, appstate.PutRawRecordForTest(store, "blog", "ops", "op-broken", []byte("{nope")))

	op.Outcome = "succeeded"
	require.NoError(t, store.SaveOperation(ctx, op))

	stored, err := store.LoadOperation(ctx, "blog", "op-1")
	require.NoError(t, err)
	assert.Equal(t, "succeeded", stored.Outcome)
}
