package app

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/bnema/gordon/internal/boundaries/in"
	"github.com/bnema/gordon/internal/domain"
)

// The app service wired by initApps accepts no change before the boot
// preparation of the deployment engine succeeded.
func TestInitAppsRefusesChangesUntilPrepared(t *testing.T) {
	v, cfg := withCIDomain(t, "")
	si := imagePolicyServices(t, v, cfg)
	input := in.AppApplyInput{Source: []byte("manifest"), Spec: domain.AppSpec{Name: "blog", Services: []domain.AppService{{
		Name: "web", Image: "gordon.example.com/web:v1", StopGrace: 10 * time.Second,
		Readiness: domain.AppReadiness{Type: "none", Timeout: 30 * time.Second},
	}}}}

	_, _, err := si.svc.appSvcImpl.Apply(t.Context(), input)
	require.ErrorIs(t, err, domain.ErrAppsNotPrepared)

	require.NoError(t, si.svc.appDeploySvc.PrepareBoot(t.Context()))
	result, _, err := si.svc.appSvcImpl.Apply(t.Context(), input)
	require.NoError(t, err)
	require.NotEmpty(t, result.ResultingRevision)
}
