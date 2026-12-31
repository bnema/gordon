package app

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"bnema.dev/zerowrap"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	configusecase "github.com/bnema/gordon/internal/usecase/config"
)

const refusedMessage = "config reload refused; the running config is unchanged"

// An operator who saves an invalid file gets one error line, which never quotes
// the file's secrets.
func TestWatcherReloadRefusalIsLoggedOnce(t *testing.T) {
	for name, tc := range map[string]struct{ file, content, reason string }{
		"validation without its own log": {"gordon.toml", "[routes]\n", "config-retired"},
		"invalid size":                   {"gordon.toml", "[server]\nmax_proxy_body_size = \"invalid\"\n", "max_proxy_body_size"},
		"type mismatch":                  {"gordon.toml", "[server]\nport = \"S3CRET\"\n", "server.port"},
		"external route":                 {"gordon.toml", "[external_routes]\n\"a.example.com:80\" = \"192.0.2.1:80\"\n", "external route"},
		"toml syntax":                    {"gordon.toml", "[telemetry]\nauth_token = S3CRET\n", "line 2, column 14"},
		"yaml value":                     {"gordon.yaml", "S3CRET\n", "syntax error"},
		"json syntax":                    {"gordon.json", "{\"telemetry\": {\"auth_token\": S3CRET}}", "syntax error"},
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), tc.file)
			valid := ""
			if filepath.Ext(tc.file) == ".json" {
				valid = "{}"
			}
			require.NoError(t, os.WriteFile(path, []byte(valid), 0o600))
			v, _, err := initConfig(path)
			require.NoError(t, err)
			var output bytes.Buffer
			log := zerowrap.New(zerowrap.Config{Level: "info", Format: "json", Output: &output})
			c := newReloadCoordinator(configFileReader(v), configusecase.NewService(v, nil), &proxyRecorder{}, nil, nil, nil, nil, log)
			t.Cleanup(c.Stop)
			watcher := &watchRecorder{}
			require.NoError(t, setupConfigHotReload(t.Context(), watcher, c))

			require.NoError(t, os.WriteFile(path, []byte(tc.content), 0o600))
			watcher.onChange()

			var errorLines []string
			for line := range strings.Lines(output.String()) {
				if strings.Contains(line, `"level":"error"`) {
					errorLines = append(errorLines, line)
				}
			}
			require.Len(t, errorLines, 1, output.String())
			assert.Contains(t, errorLines[0], refusedMessage)
			assert.Contains(t, errorLines[0], tc.reason)
			assert.NotContains(t, output.String(), "S3CRET")
			assert.NotContains(t, output.String(), "U+0053")
			assert.NotContains(t, output.String(), "'S'")
		})
	}
}

// A reload that shutdown or startup keeps from running is not a refused file.
func TestWatcherReloadNotRunIsNotLogged(t *testing.T) {
	for name, keep := range map[string]func(*reloadCoordinator){
		"stopped": (*reloadCoordinator).Stop,
		"held":    (*reloadCoordinator).hold,
	} {
		var output bytes.Buffer
		log := zerowrap.New(zerowrap.Config{Level: "info", Format: "json", Output: &output})
		c := newReloadCoordinator(nil, nil, nil, nil, nil, nil, nil, log)
		t.Cleanup(c.Stop)
		keep(c)
		watcher := &watchRecorder{}
		require.NoError(t, setupConfigHotReload(t.Context(), watcher, c))
		watcher.onChange()
		assert.Empty(t, output.String(), name)
	}
}
