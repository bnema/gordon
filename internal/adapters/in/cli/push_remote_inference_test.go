package cli

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestInferPushRemote_UsesUniqueMatchingSavedRemote(t *testing.T) {
	prod := newTagsTestServer(t, func(image string) ([]string, int) {
		assert.Equal(t, "myapp", image)
		return []string{"latest"}, http.StatusOK
	})
	staging := newTagsTestServer(t, func(image string) ([]string, int) {
		assert.Equal(t, "myapp", image)
		return nil, http.StatusOK
	})

	configurePushRemoteInferenceTestEnv(t, `
[remotes.prod]
url = "`+prod.URL+`"

[remotes.staging]
url = "`+staging.URL+`"
`)

	resolved, err := inferPushRemote(context.Background(), "myapp", "", "Dockerfile")
	require.NoError(t, err)
	require.NotNil(t, resolved)
	assert.Equal(t, "prod", resolved.Name)
	assert.Equal(t, prod.URL, resolved.URL)
}

func TestInferPushRemote_ReturnsAmbiguousErrorWhenMultipleRemotesMatch(t *testing.T) {
	prod := newTagsTestServer(t, func(image string) ([]string, int) {
		return []string{"latest"}, http.StatusOK
	})
	staging := newTagsTestServer(t, func(image string) ([]string, int) {
		return []string{"latest"}, http.StatusOK
	})

	configurePushRemoteInferenceTestEnv(t, `
[remotes.prod]
url = "`+prod.URL+`"

[remotes.staging]
url = "`+staging.URL+`"
`)

	resolved, err := inferPushRemote(context.Background(), "myapp", "", "Dockerfile")
	require.Error(t, err)
	assert.Nil(t, resolved)
	assert.Contains(t, err.Error(), `multiple saved remotes match image "myapp"`)
	assert.Contains(t, err.Error(), "prod")
	assert.Contains(t, err.Error(), "staging")
}

func TestInferPushRemote_SkipsGuessWhenExplicitRemoteSelected(t *testing.T) {
	originalRemoteFlag := remoteFlag
	t.Cleanup(func() {
		remoteFlag = originalRemoteFlag
	})

	called := false
	prod := newTagsTestServer(t, func(image string) ([]string, int) {
		called = true
		return []string{"latest"}, http.StatusOK
	})

	configurePushRemoteInferenceTestEnv(t, `
[remotes.prod]
url = "`+prod.URL+`"
`)
	t.Setenv("GORDON_REMOTE", "")
	remoteFlag = "prod"

	resolved, err := inferPushRemote(context.Background(), "myapp", "", "Dockerfile")
	require.NoError(t, err)
	assert.Nil(t, resolved)
	assert.False(t, called)
}

func TestInferPushRemote_SkipsGuessWhenActiveRemoteConfigured(t *testing.T) {
	called := false
	prod := newTagsTestServer(t, func(image string) ([]string, int) {
		called = true
		return []string{"latest"}, http.StatusOK
	})

	configurePushRemoteInferenceTestEnv(t, `
active = "prod"

[remotes.prod]
url = "`+prod.URL+`"
`)

	resolved, err := inferPushRemote(context.Background(), "myapp", "", "Dockerfile")
	require.NoError(t, err)
	assert.Nil(t, resolved)
	assert.False(t, called)
}

func TestInferPushRemote_FailsSafeWhenSomeRemotesCannotBeProbed(t *testing.T) {
	prod := newTagsTestServer(t, func(image string) ([]string, int) {
		return []string{"latest"}, http.StatusOK
	})
	broken := newTagsTestServer(t, func(image string) ([]string, int) {
		return nil, http.StatusInternalServerError
	})

	configurePushRemoteInferenceTestEnv(t, `
[remotes.prod]
url = "`+prod.URL+`"

[remotes.broken]
url = "`+broken.URL+`"
`)

	resolved, err := inferPushRemote(context.Background(), "myapp", "", "Dockerfile")
	require.Error(t, err)
	assert.Nil(t, resolved)
	assert.Contains(t, err.Error(), `could not safely infer remote for image "myapp"`)
	assert.Contains(t, err.Error(), "broken")
}

func TestInferRemoteForRepository_ReturnsAmbiguousErrorWhenMultipleRemotesMatch(t *testing.T) {
	prod := newTagsTestServer(t, func(repository string) ([]string, int) {
		return []string{"latest", "v1.0.0"}, http.StatusOK
	})
	staging := newTagsTestServer(t, func(repository string) ([]string, int) {
		return []string{"latest"}, http.StatusOK
	})

	configurePushRemoteInferenceTestEnv(t, `
[remotes.prod]
url = "`+prod.URL+`"

[remotes.staging]
url = "`+staging.URL+`"
`)

	resolved, err := inferRemoteForRepository(context.Background(), "myapp")
	require.Error(t, err)
	assert.Nil(t, resolved)
	assert.Contains(t, err.Error(), `multiple saved remotes match repository "myapp"`)
}

// GORDON_TOKEN belongs to one server: probing must not hand it to the others.
func TestInferRemote_NeverSendsInvocationTokenToSeveralRemotes(t *testing.T) {
	const global = "global-token"
	newServer := func(tags []string, seen *[]string) *httptest.Server {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if _, password, ok := r.BasicAuth(); ok {
				*seen = append(*seen, password)
			}
			w.Header().Set("Content-Type", "application/json")
			if r.URL.Path == "/auth/token" {
				_ = json.NewEncoder(w).Encode(map[string]any{"token": "short", "expires_in": 300})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"repository": "myapp", "tags": tags})
		}))
		t.Cleanup(srv.Close)
		return srv
	}
	jwtFor := func(id string) string {
		token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{"sub": id}).SignedString([]byte("k"))
		require.NoError(t, err)
		return token
	}
	var prodSeen, otherSeen []string
	prod, other := newServer([]string{"latest"}, &prodSeen), newServer(nil, &otherSeen)
	prodToken, otherToken, globalToken := jwtFor("prod"), jwtFor("other"), jwtFor(global)
	config := "[remotes.prod]\nurl = \"" + prod.URL + "\"\ntoken = \"" + prodToken + "\"\n"

	configurePushRemoteInferenceTestEnv(t, config+"[remotes.other]\nurl = \""+other.URL+"\"\ntoken = \""+otherToken+"\"\n")
	t.Setenv("GORDON_TOKEN", globalToken)
	_, err := inferRemoteForRepository(context.Background(), "myapp")
	require.ErrorContains(t, err, "--remote")
	assert.Empty(t, prodSeen)
	assert.Empty(t, otherSeen)

	// With one saved remote the target is unambiguous.
	prodSeen = nil
	configurePushRemoteInferenceTestEnv(t, config)
	t.Setenv("GORDON_TOKEN", globalToken)
	resolved, err := inferRemoteForRepository(context.Background(), "myapp")
	require.NoError(t, err)
	require.NotNil(t, resolved)
	assert.Equal(t, globalToken, resolved.Token)
	assert.Equal(t, []string{globalToken}, prodSeen)
}

func configurePushRemoteInferenceTestEnv(t *testing.T, remotesTOML string) {
	t.Helper()

	originalRemoteFlag := remoteFlag
	originalTokenFlag := tokenFlag
	originalInsecureTLSFlag := insecureTLSFlag
	t.Cleanup(func() {
		remoteFlag = originalRemoteFlag
		tokenFlag = originalTokenFlag
		insecureTLSFlag = originalInsecureTLSFlag
	})

	remoteFlag = ""
	tokenFlag = ""
	insecureTLSFlag = false
	t.Setenv("GORDON_REMOTE", "")
	t.Setenv("GORDON_TOKEN", "")
	t.Setenv("GORDON_INSECURE", "")
	t.Setenv("HOME", t.TempDir())

	configHome := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", configHome)
	cliConfigPath := filepath.Join(configHome, "gordon", "remotes.toml")
	require.NoError(t, os.MkdirAll(filepath.Dir(cliConfigPath), 0o755))
	require.NoError(t, os.WriteFile(cliConfigPath, []byte(strings.TrimSpace(remotesTOML)), 0o600))
}

func newTagsTestServer(t *testing.T, handler func(repository string) ([]string, int)) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handleListTagsProbe(t, w, r, handler)
	}))
	t.Cleanup(server.Close)
	return server
}

func handleListTagsProbe(t *testing.T, w http.ResponseWriter, r *http.Request, handler func(repository string) ([]string, int)) {
	t.Helper()
	if handler == nil {
		http.NotFound(w, r)
		return
	}
	repository, err := url.PathUnescape(strings.TrimPrefix(r.URL.Path, "/admin/tags/"))
	if !assert.NoError(t, err) {
		return
	}
	tags, status := handler(repository)
	if status >= http.StatusBadRequest {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		if status == http.StatusNotFound {
			if !assert.NoError(t, json.NewEncoder(w).Encode(map[string]string{"error": "repository not found"})) {
				return
			}
			return
		}
		if !assert.NoError(t, json.NewEncoder(w).Encode(map[string]string{"error": "boom"})) {
			return
		}
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if !assert.NoError(t, json.NewEncoder(w).Encode(map[string]any{"repository": repository, "tags": tags})) {
		return
	}
}
