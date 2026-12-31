package app

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"

	"bnema.dev/zerowrap"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bnema/gordon/internal/adapters/in/http/admin"
	"github.com/bnema/gordon/internal/domain"
)

func adminReload(c *reloadCoordinator) *httptest.ResponseRecorder {
	handler := admin.NewHandler(admin.HandlerDeps{ReloadTrigger: c, Log: zerowrap.Default()})
	ctx := context.WithValue(context.Background(), domain.ContextKeyScopes, []string{"admin:config:write"})
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/admin/reload", nil).WithContext(ctx))
	return rec
}

func newAdminReloadCoordinator(t *testing.T, v *viper.Viper) *reloadCoordinator {
	t.Helper()
	v.Set("server.gordon_domain", "reload.example.com")
	c := newReloadCoordinator(staticConfig(v), &reloadRecorder{}, &proxyRecorder{}, nil, nil, nil, nil, zerowrap.Default())
	var startup Config
	startup.Server.GordonDomain = "reload.example.com"
	c.SetStartupConfig(startup)
	t.Cleanup(c.Stop)
	return c
}

// A request inside the debounce window answers for the reload that covers it,
// not for the previous one.
func TestAdminReloadInsideDebounceAnswersForItsReload(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		v := viper.New()
		c := newAdminReloadCoordinator(t, v)
		require.Equal(t, http.StatusOK, adminReload(c).Code)

		v.Set("server.proxy_allowed_ips", []string{"192.0.2.0/24"})
		rec := adminReload(c)
		assert.JSONEq(t, `{"status":"reloaded","restart_required":["server.proxy_allowed_ips"]}`, rec.Body.String())

		v.Set("server.max_proxy_body_size", "invalid")
		assert.Equal(t, http.StatusInternalServerError, adminReload(c).Code)
	})
}

// A request made during the startup answers for the reload run once the
// servers are ready.
func TestAdminReloadDuringStartupWaitsForRelease(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := newAdminReloadCoordinator(t, viper.New())
		c.hold()
		response := make(chan *httptest.ResponseRecorder, 1)
		go func() { response <- adminReload(c) }()
		synctest.Wait()
		require.Empty(t, response, "the request waits")

		require.True(t, c.release())
		require.NoError(t, c.Trigger(t.Context()))
		assert.Equal(t, http.StatusOK, (<-response).Code)
	})
}
