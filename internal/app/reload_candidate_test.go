package app

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"testing"

	"bnema.dev/zerowrap"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	trafficadapter "github.com/bnema/gordon/internal/adapters/in/traffic"
	configusecase "github.com/bnema/gordon/internal/usecase/config"
	"github.com/bnema/gordon/internal/usecase/container"
)

const candidateTOML = `[server]
gordon_domain = "gordon.example.com"
%s
[external_routes]
"%s" = "192.0.2.1:80"
`

// fileReload is a coordinator over a real config file, wired like the daemon's.
type fileReload struct {
	path        string
	configSvc   *configusecase.Service
	coordinator *reloadCoordinator
	proxy       *proxyRecorder
}

func (f fileReload) write(t *testing.T, server, host, rest string) {
	t.Helper()
	content := fmt.Sprintf(candidateTOML, server, host) + rest
	require.NoError(t, os.WriteFile(f.path, []byte(content), 0o600))
}

func newFileReload(t *testing.T, apply func(*configusecase.Service) func(context.Context, Config) error) fileReload {
	t.Helper()
	f := fileReload{path: filepath.Join(t.TempDir(), "gordon.toml"), proxy: &proxyRecorder{}}
	f.write(t, "", "old.example.com", "")
	v, _, err := initConfig(f.path)
	require.NoError(t, err)
	f.configSvc = configusecase.NewService(v, nil)
	require.NoError(t, f.configSvc.Load(t.Context()))
	var runtime func(context.Context, Config) error
	if apply != nil {
		runtime = apply(f.configSvc)
	}
	f.coordinator = newReloadCoordinator(configFileReader(v), f.configSvc, f.proxy, nil, nil, nil, runtime, zerowrap.Default())
	f.coordinator.debounce = 0
	t.Cleanup(f.coordinator.Stop)
	return f
}

func TestReloadRefusedConfigPublishesNothing(t *testing.T) {
	f := newFileReload(t, nil)
	f.write(t, `max_proxy_body_size = "invalid"`, "new.example.com", "")
	require.Error(t, f.coordinator.Trigger(t.Context()))
	assert.Equal(t, map[string]string{"old.example.com": "192.0.2.1:80"}, f.configSvc.GetExternalRoutes())

	f.write(t, "", "next.example.com", "")
	require.NoError(t, f.coordinator.ApplyLoadedConfig(t.Context()))
	assert.Equal(t, map[string]string{"next.example.com": "192.0.2.1:80"}, f.configSvc.GetExternalRoutes())
}

func TestReloadKeepsEnvironmentOverrides(t *testing.T) {
	t.Setenv("GORDON_SERVER_GORDON_DOMAIN", "env.example.com")
	f := newFileReload(t, nil)
	f.write(t, "", "new.example.com", "")
	require.NoError(t, f.coordinator.Trigger(t.Context()))
	assert.Equal(t, "env.example.com", f.proxy.Config().RegistryDomain)
}

// The traffic graph is applied with the candidate's external routes, which are
// published only once the graph was accepted.
func TestReloadRefusedTrafficGraphKeepsPublishedConfig(t *testing.T) {
	manager := trafficadapter.NewManager()
	t.Cleanup(func() { require.NoError(t, manager.Shutdown(context.Background())) })
	var svc *services
	f := newFileReload(t, func(configSvc *configusecase.Service) func(context.Context, Config) error {
		svc = newTestServices(&services{
			configSvc:      configSvc,
			containerSvc:   container.NewService(nil, nil, nil, container.Config{}),
			trafficManager: manager,
		})
		return (&reloadRuntime{svc: svc, log: zerowrap.Default()}).Apply
	})
	occupied, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer occupied.Close()
	entrypoint := func(address string) string {
		return fmt.Sprintf("[entrypoints.edge]\naddress = %q\nprotocol = \"smart_tcp\"\n[images.prune]\nkeep_last = 9\n", address)
	}
	routers := func() string { return fmt.Sprintf("%+v", manager.Status().Routers) }

	f.write(t, "", "new.example.com", entrypoint(occupied.Addr().String()))
	require.ErrorContains(t, f.coordinator.Trigger(t.Context()), "apply serving config")
	assert.Equal(t, map[string]string{"old.example.com": "192.0.2.1:80"}, f.configSvc.GetExternalRoutes())
	assert.Zero(t, svc.imagePruneKeepLast.Load())

	f.write(t, "", "new.example.com", entrypoint(freeTCPAddress(t)))
	require.NoError(t, f.coordinator.Trigger(t.Context()))
	assert.Equal(t, map[string]string{"new.example.com": "192.0.2.1:80"}, f.configSvc.GetExternalRoutes())
	assert.Contains(t, routers(), "new.example.com")
	require.Error(t, svc.installation.Load().CheckHost("new.example.com"))
	assert.EqualValues(t, 9, svc.imagePruneKeepLast.Load())
}
