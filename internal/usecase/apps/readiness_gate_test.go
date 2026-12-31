package apps_test

import (
	"context"
	"testing"

	"bnema.dev/zerowrap"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/bnema/gordon/internal/boundaries/in"
	"github.com/bnema/gordon/internal/domain"
	"github.com/bnema/gordon/internal/usecase/apps"
)

// No app change is accepted before the boot preparation succeeded. The strict
// mocks prove that a refused change reads and writes nothing.
func TestAppService_RefusesChangesUntilReady(t *testing.T) {
	ctx := context.Background()
	svc := apps.NewAppServiceImpl(newMockAppState(t), newMockDeployEngine(t), newMockSecretWriter(t), zerowrap.Default()).
		WithReadiness(func() bool { return false })

	changes := map[string]func() error{
		"apply": func() error {
			_, _, err := svc.Apply(ctx, in.AppApplyInput{Spec: testSpec("blog")})
			return err
		},
		"set secrets":   func() error { return svc.SetSecrets(ctx, "blog", "web", map[string]string{"KEY": "value"}) },
		"delete secret": func() error { return svc.DeleteSecret(ctx, "blog", "web", "KEY") },
	}
	for name, change := range changes {
		assert.ErrorIs(t, change(), domain.ErrAppsNotPrepared, name)
	}
}

func TestAppService_AllowsDryRunBeforeReady(t *testing.T) {
	store := newMockAppState(t)
	spec := testSpec("blog")
	store.EXPECT().Recover(mock.Anything).Return(nil).Once()
	store.EXPECT().CheckReadable(mock.Anything, "blog").Return(nil).Once()
	store.EXPECT().LoadCheckpoint(mock.Anything).Return(domain.AppStoreCheckpoint{}, nil).Once()
	store.EXPECT().LoadDesired(mock.Anything, "blog").Return(domain.AppDesiredRevision{}, false, nil).Once()
	store.EXPECT().LoadActive(mock.Anything, "blog").Return(domain.AppActive{}, false, nil).Once()
	svc := apps.NewAppServiceImpl(store, newMockDeployEngine(t), newMockSecretWriter(t), zerowrap.Default()).
		WithReadiness(func() bool { return false })

	_, dryRun, err := svc.Apply(context.Background(), in.AppApplyInput{Spec: spec, DryRun: true})

	require.NoError(t, err)
	assert.True(t, dryRun.Valid)
}
