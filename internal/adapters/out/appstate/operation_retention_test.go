package appstate_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bnema/gordon/internal/domain"
)

// A running operation does not count among the finished ones that are kept, so
// starting it must not drop the oldest of them.
func TestStore_KeepsAllFinishedOperationsWhileOneRuns(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)
	require.NoError(t, store.AcceptApply(ctx, testIntent("blog", "rev-1")))
	start := time.Now().UTC()
	save := func(i int, outcome string) {
		op := deployOp("blog", fmt.Sprintf("op-%04d", i))
		op.StartedAt, op.Outcome = start.Add(time.Duration(i)*time.Second), outcome
		require.NoError(t, store.SaveOperation(ctx, op))
	}
	finished := func() (count int) {
		for i := range domain.AppOperationRetention + 2 {
			op, err := store.LoadOperation(ctx, "blog", fmt.Sprintf("op-%04d", i))
			if err == nil && op.Outcome != "" {
				count++
			}
		}
		return count
	}
	for i := range domain.AppOperationRetention {
		save(i, "succeeded")
	}

	save(domain.AppOperationRetention, "")
	assert.Equal(t, domain.AppOperationRetention, finished())

	// The next one sweeps the excess left when the running one finished.
	save(domain.AppOperationRetention, "succeeded")
	save(domain.AppOperationRetention+1, "")
	assert.Equal(t, domain.AppOperationRetention, finished())
	_, err := store.LoadOperation(ctx, "blog", "op-0000")
	assert.ErrorIs(t, err, domain.ErrAppOperationNotFound)
}
