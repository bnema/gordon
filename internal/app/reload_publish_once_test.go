package app

import (
	"context"
	"testing"

	"bnema.dev/zerowrap"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	configusecase "github.com/bnema/gordon/internal/usecase/config"
	"github.com/bnema/gordon/internal/usecase/container"
)

type refreshCountingProxy struct {
	proxyRecorder
	refreshes int
}

func (p *refreshCountingProxy) RefreshTargets(context.Context) error {
	p.refreshes++
	return nil
}

// The traffic publisher, the runtime and the coordinator all ask for the
// publication: it happens once, the first time.
func TestAcceptedReloadClearsProxyCacheOnce(t *testing.T) {
	v := viper.New()
	v.Set("server.gordon_domain", "reload.example.com")
	configSvc := configusecase.NewService(v, nil)
	require.NoError(t, configSvc.Load(t.Context()))
	svc := newTestServices(&services{
		configSvc:    configSvc,
		containerSvc: container.NewService(nil, nil, nil, container.Config{}),
	})
	proxySvc := &refreshCountingProxy{}
	runtime := &reloadRuntime{svc: svc, log: zerowrap.Default()}
	c := newReloadCoordinator(staticConfig(v), configSvc, proxySvc, nil, nil, runtime.Apply, zerowrap.Default())
	t.Cleanup(c.Stop)

	require.NoError(t, c.Trigger(t.Context()))
	assert.Equal(t, 1, proxySvc.refreshes)
}
