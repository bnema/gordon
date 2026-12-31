package app

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"bnema.dev/zerowrap"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"

	adminhttp "github.com/bnema/gordon/internal/adapters/in/http/admin"
	"github.com/bnema/gordon/internal/boundaries/out"
	outmocks "github.com/bnema/gordon/internal/boundaries/out/mocks"
)

// Headers may hold up to 1 MiB: no request may write that much to the logs.
func TestEdge_OversizedClientValuesAreBoundedInLogs(t *testing.T) {
	const (
		size  = 512 << 10
		bound = 32 << 10
	)
	huge := strings.Repeat("a", size)
	_, cfg := readSetImageConfig(t, setImageTOML)
	cfg.Auth.Enabled = true

	var logs bytes.Buffer
	log := zerowrap.New(zerowrap.Config{Level: "debug", Format: "json", Output: &logs})
	svc := ciEdgeServices(t, cfg)
	svc.adminHandler = &adminhttp.Handler{}
	accessBytes := 0
	access := outmocks.NewMockAccessLogWriter(t)
	access.EXPECT().Write(mock.Anything).RunAndReturn(func(e out.AccessLogEntry) error {
		line, err := json.Marshal(e)
		accessBytes += len(line)
		return err
	})
	listener, httpEdge, httpsEdge := createHTTPHandlers(svc, cfg, log, access)

	for name, tc := range map[string]struct {
		handler http.Handler
		path    string
		host    string
	}{
		"unknown host":           {httpsEdge, "/" + huge, huge + ".example"},
		"unknown host cleartext": {httpEdge, "/" + huge, huge + ".example"},
		"registry":               {listener, "/v2/" + huge + "/manifests/latest", "gordon.example"},
		"admin":                  {listener, "/admin/" + huge, "gordon.example"},
	} {
		t.Run(name, func(t *testing.T) {
			logs.Reset()
			accessBytes = 0
			req := httptest.NewRequest(http.MethodGet, "https://gordon.example/", nil)
			req.Method, req.Host, req.URL.Path = strings.ToUpper(huge), tc.host, tc.path
			req.RemoteAddr = "203.0.113.10:4242"
			req.Header.Set("User-Agent", huge)
			req.Header.Set("Referer", "https://example.com/"+huge)
			tc.handler.ServeHTTP(httptest.NewRecorder(), req)

			assert.NotZero(t, logs.Len())
			assert.Less(t, logs.Len(), bound)
			assert.NotZero(t, accessBytes)
			assert.Less(t, accessBytes, bound)
		})
	}
}
