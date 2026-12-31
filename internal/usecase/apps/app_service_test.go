package apps_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"bnema.dev/zerowrap"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/bnema/gordon/internal/boundaries/in"
	"github.com/bnema/gordon/internal/domain"
	"github.com/bnema/gordon/internal/usecase/apps"
)

func secretSpec() domain.AppSpec {
	return domain.AppSpec{
		Name: "blog",
		Services: []domain.AppService{
			{
				Name:      "web",
				Image:     "img:1",
				StopGrace: 10 * time.Second,
				Readiness: domain.AppReadiness{Type: "none", Timeout: 30 * time.Second},
				HTTP:      []domain.AppHTTPInterface{{Host: "blog.example.com", Port: 8080, TLS: "auto"}},
				Secrets:   map[string]string{"DATABASE_URL": "database-url"},
			},
		},
	}
}

func TestAppServiceImpl_SecretsRoundTrip(t *testing.T) {
	ctx := context.Background()
	store := newMockAppState(t)
	deploy := newMockDeployEngine(t)
	secrets := newMockSecretWriter(t)

	// Apply persists desired state through the store mock.
	store.EXPECT().Recover(mock.Anything).Return(nil).Once()
	store.EXPECT().CheckReadable(mock.Anything, mock.Anything).Return(nil).Once()
	store.EXPECT().LoadCheckpoint(mock.Anything).Return(domain.AppStoreCheckpoint{}, nil).Once()
	store.EXPECT().LoadDesired(mock.Anything, "blog").Return(domain.AppDesiredRevision{}, false, nil).Once()
	store.EXPECT().LoadActive(mock.Anything, "blog").Return(domain.AppActive{}, false, nil).Once()
	store.EXPECT().AcceptApply(mock.Anything, mock.Anything).Return(nil).Once()

	svc := apps.NewAppServiceImpl(store, deploy, secrets, zerowrap.Default())
	_, _, err := svc.Apply(ctx, in.AppApplyInput{Spec: secretSpec(), Source: []byte("m")})
	require.NoError(t, err)

	// SetSecrets resolves registered names from desired state.
	desired := domain.AppDesiredRevision{App: "blog", Revision: "rev-1", Spec: secretSpec()}
	store.EXPECT().LoadDesired(mock.Anything, "blog").Return(desired, true, nil).Once()
	store.EXPECT().LoadActive(mock.Anything, "blog").Return(domain.AppActive{}, false, nil).Once()
	store.EXPECT().LoadOwnership(mock.Anything, "blog").Return(domain.AppOwnership{App: "blog", ID: "app-uuid-1"}, nil).Once()
	secrets.EXPECT().SetSecret(mock.Anything, "gordon/apps/app-uuid-1/web/database-url", "v").Return(nil).Once()
	require.NoError(t, svc.SetSecrets(ctx, "blog", "web", map[string]string{"DATABASE_URL": "v"}))

	// Delete refused while still referenced (names + reference check).
	desiredWithSecret := desired
	store.EXPECT().LoadDesired(mock.Anything, "blog").Return(desiredWithSecret, true, nil).Once()
	store.EXPECT().LoadActive(mock.Anything, "blog").Return(domain.AppActive{}, false, nil).Once()
	store.EXPECT().LoadDesired(mock.Anything, "blog").Return(desiredWithSecret, true, nil).Once()
	require.ErrorIs(t, svc.DeleteSecret(ctx, "blog", "web", "DATABASE_URL"), domain.ErrAppStateConflict)

	// Unknown key refused.
	store.EXPECT().LoadDesired(mock.Anything, "blog").Return(desired, true, nil).Once()
	store.EXPECT().LoadActive(mock.Anything, "blog").Return(domain.AppActive{}, false, nil).Once()
	require.ErrorIs(t, svc.SetSecrets(ctx, "blog", "web", map[string]string{"NOPE": "v"}), domain.ErrAppSecretMissing)
}

func TestAppServiceImpl_SetSecrets_UnappliedServiceHint(t *testing.T) {
	ctx := context.Background()
	store := newMockAppState(t)
	svc := apps.NewAppServiceImpl(store, newMockDeployEngine(t), newMockSecretWriter(t), zerowrap.Default())

	// App never applied: neither desired nor active exists.
	store.EXPECT().LoadDesired(mock.Anything, "blog").Return(domain.AppDesiredRevision{}, false, nil).Once()
	store.EXPECT().LoadActive(mock.Anything, "blog").Return(domain.AppActive{}, false, nil).Once()
	err := svc.SetSecrets(ctx, "blog", "runner", map[string]string{"K": "v"})
	require.ErrorIs(t, err, domain.ErrAppSecretMissing)
	assert.Contains(t, err.Error(), `app "blog" has no applied manifest; run `+"`gordon apps apply`"+` first`)

	// App applied, but this service is not in the applied spec.
	desired := domain.AppDesiredRevision{App: "blog", Revision: "rev-1", Spec: secretSpec()}
	store.EXPECT().LoadDesired(mock.Anything, "blog").Return(desired, true, nil).Once()
	store.EXPECT().LoadActive(mock.Anything, "blog").Return(domain.AppActive{}, false, nil).Once()
	err = svc.SetSecrets(ctx, "blog", "runner", map[string]string{"K": "v"})
	require.ErrorIs(t, err, domain.ErrAppSecretMissing)
	assert.Contains(t, err.Error(), `service "runner" is not in the applied manifest of app "blog"; run `+"`gordon apps apply`"+` first`)
}

func TestAppServiceImpl_DeleteSecret_NoApplyHint(t *testing.T) {
	ctx := context.Background()
	store := newMockAppState(t)
	svc := apps.NewAppServiceImpl(store, newMockDeployEngine(t), newMockSecretWriter(t), zerowrap.Default())

	// Deleting never suggests applying or re-declaring the secret.
	desired := domain.AppDesiredRevision{App: "blog", Revision: "rev-1", Spec: secretSpec()}
	store.EXPECT().LoadDesired(mock.Anything, "blog").Return(desired, true, nil).Twice()
	store.EXPECT().LoadActive(mock.Anything, "blog").Return(domain.AppActive{}, false, nil).Twice()
	for _, tc := range []struct{ service, key string }{{"runner", "K"}, {"web", "NOPE"}} {
		err := svc.DeleteSecret(ctx, "blog", tc.service, tc.key)
		require.ErrorIs(t, err, domain.ErrAppSecretMissing)
		assert.NotContains(t, err.Error(), "apply")
	}
}

func TestAppServiceImpl_SetSecrets_UndeclaredSecretHint(t *testing.T) {
	ctx := context.Background()
	store := newMockAppState(t)
	svc := apps.NewAppServiceImpl(store, newMockDeployEngine(t), newMockSecretWriter(t), zerowrap.Default())

	// Service applied but declares no secrets.
	spec := secretSpec()
	spec.Services[0].Secrets = nil
	noSecrets := domain.AppDesiredRevision{App: "blog", Revision: "rev-1", Spec: spec}
	store.EXPECT().LoadDesired(mock.Anything, "blog").Return(noSecrets, true, nil).Once()
	store.EXPECT().LoadActive(mock.Anything, "blog").Return(domain.AppActive{}, false, nil).Once()
	err := svc.SetSecrets(ctx, "blog", "web", map[string]string{"K": "v"})
	require.ErrorIs(t, err, domain.ErrAppSecretMissing)
	assert.Contains(t, err.Error(), "[services.web.secrets]")
	assert.NotContains(t, err.Error(), "not in the applied manifest")

	// Service declares other secrets but not this key.
	desired := domain.AppDesiredRevision{App: "blog", Revision: "rev-1", Spec: secretSpec()}
	store.EXPECT().LoadDesired(mock.Anything, "blog").Return(desired, true, nil).Once()
	store.EXPECT().LoadActive(mock.Anything, "blog").Return(domain.AppActive{}, false, nil).Once()
	err = svc.SetSecrets(ctx, "blog", "web", map[string]string{"NOPE": "v"})
	require.ErrorIs(t, err, domain.ErrAppSecretMissing)
	assert.Contains(t, err.Error(), `secret "NOPE" is not declared`)
	assert.Contains(t, err.Error(), "[services.web.secrets]")
}

func TestAppServiceImpl_OperationByKey(t *testing.T) {
	ctx := context.Background()
	store := newMockAppState(t)
	deploy := newMockDeployEngine(t)
	secrets := newMockSecretWriter(t)
	svc := apps.NewAppServiceImpl(store, deploy, secrets, zerowrap.Default())

	op := domain.AppOperation{Op: "op-1", Kind: "deploy", App: "blog", StartedAt: time.Now().UTC()}
	store.EXPECT().LoadOperation(mock.Anything, "blog", "op-1").Return(op, nil).Once()
	loaded, err := svc.OperationByKey(ctx, "blog", "op-1")
	require.NoError(t, err)
	assert.Equal(t, "op-1", loaded.Op)

	store.EXPECT().LoadOperation(mock.Anything, "blog", "missing").Return(domain.AppOperation{}, domain.ErrAppOperationNotFound).Once()
	_, err = svc.OperationByKey(ctx, "blog", "missing")
	require.ErrorIs(t, err, domain.ErrAppOperationNotFound)
}

func TestAppServiceImpl_ListSecrets_MissingAppNotFound(t *testing.T) {
	ctx := context.Background()
	store := newMockAppState(t)
	svc := apps.NewAppServiceImpl(store, newMockDeployEngine(t), newMockSecretWriter(t), zerowrap.Default())

	store.EXPECT().AppExists(mock.Anything, "blog").Return(false, nil).Once()
	_, err := svc.ListSecrets(ctx, "blog", "")
	require.ErrorIs(t, err, domain.ErrAppNotFound)
}

func TestAppServiceImpl_ListSecrets_OwnershipOnlyAppStaysLive(t *testing.T) {
	ctx := context.Background()
	store := newMockAppState(t)
	svc := apps.NewAppServiceImpl(store, newMockDeployEngine(t), newMockSecretWriter(t), zerowrap.Default())

	store.EXPECT().AppExists(mock.Anything, "blog").Return(true, nil).Once()
	store.EXPECT().LoadDesired(mock.Anything, "blog").Return(domain.AppDesiredRevision{}, false, nil).Once()
	store.EXPECT().LoadActive(mock.Anything, "blog").Return(domain.AppActive{}, false, nil).Once()
	entries, err := svc.ListSecrets(ctx, "blog", "")
	require.NoError(t, err)
	assert.Empty(t, entries)
}

func TestAppServiceImpl_ListSecrets_WrapsLoadErrors(t *testing.T) {
	ctx := context.Background()
	store := newMockAppState(t)
	svc := apps.NewAppServiceImpl(store, newMockDeployEngine(t), newMockSecretWriter(t), zerowrap.Default())

	store.EXPECT().AppExists(mock.Anything, "blog").Return(true, nil).Once()
	store.EXPECT().LoadDesired(mock.Anything, "blog").Return(domain.AppDesiredRevision{}, false, errors.New("boom")).Once()
	_, err := svc.ListSecrets(ctx, "blog", "")
	require.ErrorContains(t, err, "load desired")
	require.ErrorContains(t, err, "boom")
}
