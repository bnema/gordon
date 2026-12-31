package deployment_test

import (
	"context"
	"testing"

	"bnema.dev/zerowrap"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/bnema/gordon/internal/domain"
	"github.com/bnema/gordon/internal/usecase/deployment"
)

// An older version accepted volume paths that the runtime guard refuses only at
// create time, after a rebuild already retired the recorded container.
func TestStart_RefusesStoredVolumePathBeforePinnedRedeploy(t *testing.T) {
	state, runtime, images, secrets := mockDeps(t)
	spec := webService()
	spec.Secrets = map[string]string{}
	spec.Volumes = []domain.AppVolume{{Name: "data", Path: "/data:ro"}}

	state.EXPECT().Recover(mock.Anything).Return(nil)
	state.EXPECT().SaveOperation(mock.Anything, mock.Anything).Return(nil)
	state.EXPECT().SaveIntent(mock.Anything, mock.Anything).Return(nil)
	state.EXPECT().LoadActive(mock.Anything, "blog").Return(restartActive(t, spec), true, nil)
	state.EXPECT().LoadRecoveryInhibitions(mock.Anything, "blog").Return(nil, nil)
	state.EXPECT().LoadRevision(mock.Anything, "blog", "rev-1").Return(testRevision("blog", spec), nil)
	runtime.EXPECT().IsContainerRunning(mock.Anything, "c-old").Return(false, nil)
	runtime.EXPECT().StartContainer(mock.Anything, "c-old").Return(domain.ErrContainerNotFound)
	// Any other runtime call, creating, stopping or removing a container
	// included, fails the strict mock.

	svc := deployment.NewService(deployment.Deps{State: state, Runtime: runtime, Images: images, Secrets: secrets}, zerowrap.Default())
	result, err := svc.Start(context.Background(), "blog", "")

	require.NoError(t, err)
	assert.Equal(t, "failed", result.Services["web"].Result)
	assert.Contains(t, result.Services["web"].Error, `volume path "/data:ro" is refused`)
}
