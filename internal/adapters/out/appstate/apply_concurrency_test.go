package appstate_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"bnema.dev/zerowrap"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bnema/gordon/internal/adapters/out/appstate"
	"github.com/bnema/gordon/internal/domain"
	"github.com/bnema/gordon/internal/usecase/apps"
)

// checkpointBarrier holds every apply after its early reservation read until
// all of them read the same checkpoint.
type checkpointBarrier struct {
	*appstate.Store
	read sync.WaitGroup
}

func (b *checkpointBarrier) LoadCheckpoint(ctx context.Context) (domain.AppStoreCheckpoint, error) {
	checkpoint, err := b.Store.LoadCheckpoint(ctx)
	b.read.Done()
	b.read.Wait()
	return checkpoint, err
}

func plainService(name string) domain.AppService {
	return domain.AppService{
		Name: name, Image: "img:1", StopGrace: 10 * time.Second,
		Readiness: domain.AppReadiness{Type: "none", Timeout: 30 * time.Second},
	}
}

// Two applies of different apps that both passed the early check must not both
// reserve the same host, port or shared-network name.
func TestAcceptApply_ConcurrentAppsCannotShareAClaim(t *testing.T) {
	claims := map[string]func(app string) domain.AppSpec{
		"http host": func(app string) domain.AppSpec {
			web := plainService("web")
			web.HTTP = []domain.AppHTTPInterface{{Host: "shared.example.com", Port: 8080, TLS: "auto"}}
			return domain.AppSpec{Name: app, Services: []domain.AppService{web}}
		},
		"tcp port": func(app string) domain.AppSpec {
			web := plainService("web")
			web.TCP = []domain.AppTCPInterface{{Entrypoint: "tcp", Port: 9000, Publish: "9000"}}
			return domain.AppSpec{Name: app, Services: []domain.AppService{web}}
		},
		"shared network name": func(app string) domain.AppSpec {
			return domain.AppSpec{
				Name:     app,
				Services: []domain.AppService{plainService("web")},
				Networks: []domain.AppSharedNetwork{{Network: "back", Services: []string{"web"}, Aliases: []string{"db"}}},
			}
		},
	}
	for claim, spec := range claims {
		t.Run(claim, func(t *testing.T) {
			ctx := context.Background()
			store := newTestStore(t)
			gated := &checkpointBarrier{Store: store}
			names := []string{"blog", "shop"}
			gated.read.Add(len(names))
			svc := apps.NewService(gated, zerowrap.Default())

			errs := make([]error, len(names))
			var done sync.WaitGroup
			for i, app := range names {
				done.Go(func() {
					_, _, errs[i] = svc.Apply(ctx, spec(app), []byte(app), apps.ApplyOptions{})
				})
			}
			done.Wait()

			winner, loser := 0, 1
			if errs[0] != nil {
				winner, loser = 1, 0
			}
			require.NoError(t, errs[winner])
			require.ErrorIs(t, errs[loser], domain.ErrAppReservationConflict)

			// The loser left nothing behind.
			_, hasDesired, err := store.LoadDesired(ctx, names[loser])
			require.NoError(t, err)
			assert.False(t, hasDesired)
			reserved, _ := claimsOf(t, store, names[loser])
			assert.Empty(t, reserved)
			exists, err := store.ListApps(ctx)
			require.NoError(t, err)
			assert.Equal(t, []string{names[winner]}, exists)

			// Same error as the early check, which the dry run reaches.
			gated.read.Add(1)
			_, _, early := svc.Apply(ctx, spec(names[loser]), []byte("x"), apps.ApplyOptions{DryRun: true})
			require.Error(t, early)
			assert.Equal(t, early.Error(), errs[loser].Error())
		})
	}
}
