package appstate_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bnema/gordon/internal/adapters/out/appstate"
	"github.com/bnema/gordon/internal/domain"
)

// A stored JSON null is not a record: decoded into a zero value, a null stop
// intent would read as "not stopped".
func TestStore_NullRecordIsCorrupt(t *testing.T) {
	ctx := context.Background()
	records := map[string]struct {
		sub, key string
		load     func(*appstate.Store) error
	}{
		"app record":  {key: "app", load: func(s *appstate.Store) error { _, err := s.LoadOwnership(ctx, "blog"); return err }},
		"desired":     {key: "desired", load: func(s *appstate.Store) error { _, _, err := s.LoadDesired(ctx, "blog"); return err }},
		"active":      {key: "active", load: func(s *appstate.Store) error { _, _, err := s.LoadActive(ctx, "blog"); return err }},
		"stop intent": {key: "intent", load: func(s *appstate.Store) error { _, err := s.LoadIntent(ctx, "blog"); return err }},
		"ownership":   {key: "ownership", load: func(s *appstate.Store) error { _, err := s.LoadOwnership(ctx, "blog"); return err }},
		"apply intent": {sub: "intents", key: "apply-1", load: func(s *appstate.Store) error {
			_, err := s.LoadApplyIntent(ctx, "blog", "apply-1")
			return err
		}},
		"revision": {sub: "revisions", key: "rev-1", load: func(s *appstate.Store) error {
			_, err := s.LoadRevision(ctx, "blog", "rev-1")
			return err
		}},
		"operation": {sub: "ops", key: "op-1", load: func(s *appstate.Store) error {
			_, err := s.LoadOperation(ctx, "blog", "op-1")
			return err
		}},
	}
	for name, record := range records {
		t.Run(name, func(t *testing.T) {
			store := newTestStore(t)
			require.NoError(t, appstate.PutRawRecordForTest(store, "blog", record.sub, record.key, []byte("null")))

			assert.ErrorIs(t, record.load(store), domain.ErrAppStateCorrupt)
		})
	}
	t.Run("checkpoint", func(t *testing.T) {
		store := newTestStore(t)
		require.NoError(t, appstate.CorruptCheckpointForTest(store, func([]byte) []byte { return []byte("null") }))

		_, err := store.LoadCheckpoint(ctx)
		assert.ErrorIs(t, err, domain.ErrAppStateCorrupt)
		assert.ErrorIs(t, store.Recover(ctx), domain.ErrAppStateCorrupt)
	})
}

// A list may be null: it means the app has no inhibition.
func TestStore_NullRecoveryInhibitionsAreEmpty(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)
	require.NoError(t, appstate.PutRawRecordForTest(store, "blog", "", "recovery_inhibitions", []byte("null")))

	inhibitions, err := store.LoadRecoveryInhibitions(ctx, "blog")
	require.NoError(t, err)
	assert.Empty(t, inhibitions)
	require.NoError(t, store.SaveRecoveryInhibition(ctx, domain.AppRecoveryInhibition{App: "blog", Service: "web", ContainerID: "c1"}))
}
