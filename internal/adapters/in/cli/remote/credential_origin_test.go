package remote

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// useFakePass replaces pass with a file-backed script, so tests never reach
// the developer's password store, and isolates the remotes file.
func useFakePass(t *testing.T) string {
	t.Helper()
	binDir, dataDir := t.TempDir(), t.TempDir()
	script := `#!/bin/bash
DATA="` + dataDir + `"
cmd="$1"; shift
case "$cmd" in
ls) exit 0 ;;
show) f="$DATA/$(echo "$1" | tr '/' '_')"; [ -f "$f" ] || { echo "Error: $1 is not in the password store." >&2; exit 1; }; cat "$f" ;;
insert) cat > "$DATA/$(echo "$3" | tr '/' '_')" ;;
rm) [ -e "$DATA/FAIL" ] && { echo "gpg failure" >&2; exit 2; }
  f="$DATA/$(echo "$2" | tr '/' '_')"; [ -f "$f" ] || { echo "Error: $2 is not in the password store." >&2; exit 1; }; rm "$f" ;;
esac
`
	require.NoError(t, os.WriteFile(filepath.Join(binDir, "pass"), []byte(script), 0o755)) //nolint:gosec // test script must be executable
	t.Setenv("PATH", binDir+":/usr/bin")
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	passAvailableOnce, passAvailableResult = sync.Once{}, false
	t.Cleanup(func() { passAvailableOnce, passAvailableResult = sync.Once{}, false })
	return dataDir
}

// testStoredJWT returns a JWT carrying the subject the client needs.
func testStoredJWT(t *testing.T) string {
	t.Helper()
	token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{"sub": "ci-bot"}).SignedString([]byte("test"))
	require.NoError(t, err)
	return token
}

func savedToken(t *testing.T, name string) string {
	t.Helper()
	config, err := LoadRemotes("")
	require.NoError(t, err)
	return ResolveTokenForRemote(name, config.Remotes[name])
}

// A token belongs to the server it was saved for. Reusing the remote name for
// another server must not send the old token there.
func TestRemoteTokenDoesNotSurviveRemoveOrURLChange(t *testing.T) {
	t.Run("remove", func(t *testing.T) {
		useFakePass(t)
		require.NoError(t, AddRemote("prod", "https://one.example", "", false))
		require.NoError(t, UpdateRemoteToken("prod", "token-one"))
		require.Equal(t, "token-one", savedToken(t, "prod"))

		require.NoError(t, RemoveRemote("prod"))
		require.NoError(t, AddRemote("prod", "https://two.example", "", false))
		assert.Empty(t, savedToken(t, "prod"))
	})
	t.Run("entry left behind by an earlier removal", func(t *testing.T) {
		useFakePass(t)
		require.NoError(t, passWriteToken("prod", "token-one"))
		require.NoError(t, AddRemote("prod", "https://two.example", "", false))
		assert.Empty(t, savedToken(t, "prod"))
	})
	t.Run("url change", func(t *testing.T) {
		useFakePass(t)
		require.NoError(t, AddRemote("prod", "https://one.example", "", false))
		require.NoError(t, UpdateRemoteToken("prod", "token-one"))
		require.NoError(t, AddRemote("prod", "https://one.example", "", true))
		assert.Equal(t, "token-one", savedToken(t, "prod"), "same server keeps its token")
		require.NoError(t, AddRemoteWithTokenEnv("prod", "https://two.example", "UNSET_TOKEN_ENV", false))
		assert.Empty(t, savedToken(t, "prod"))
	})
	t.Run("failed deletion is reported", func(t *testing.T) {
		dataDir := useFakePass(t)
		require.NoError(t, AddRemote("prod", "https://one.example", "", false))
		require.NoError(t, UpdateRemoteToken("prod", "token-one"))
		require.NoError(t, os.WriteFile(filepath.Join(dataDir, "FAIL"), nil, 0o600))
		require.Error(t, RemoveRemote("prod"))
		require.Error(t, ClearRemoteToken("prod"))
	})
}

func TestSaveRemotesTightensExistingFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "remotes.toml")
	require.NoError(t, os.WriteFile(path, nil, 0o644)) //nolint:gosec // the loose mode is the point of the test
	require.NoError(t, SaveRemotes(path, &ClientConfig{Remotes: map[string]RemoteEntry{"p": {Token: "x"}}}))
	info, err := os.Stat(path)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
}

// Go forwards the Authorization header to subdomains and to plain HTTP on the
// same host, and replays a 307 body anywhere.
func TestStoredTokenRequestsStayOnTheirOrigin(t *testing.T) {
	withFastRetry(t)
	var leaked atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		leaked.Add(1)
		_, _ = w.Write([]byte(`{"token":"x"}`))
	}))
	defer other.Close()
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+r.URL.RequestURI(), http.StatusTemporaryRedirect)
	}))
	defer origin.Close()

	client := NewClient(origin.URL, WithToken(testStoredJWT(t)))
	_, err := client.ExchangeRegistryToken(context.Background(), "ci-bot")
	require.ErrorIs(t, err, ErrCrossOriginRedirect)
	_, err = client.GetStatus(context.Background())
	require.ErrorIs(t, err, ErrCrossOriginRedirect)
	assert.Zero(t, leaked.Load())
}

func TestStoredTokenRequestsFollowSameOriginRedirect(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/auth/token" {
			http.Redirect(w, r, "/moved", http.StatusTemporaryRedirect)
			return
		}
		_, _ = w.Write([]byte(`{"token":"short"}`))
	}))
	defer srv.Close()
	token, err := NewClient(srv.URL, WithToken(testStoredJWT(t))).ExchangeRegistryToken(context.Background(), "ci-bot")
	require.NoError(t, err)
	assert.Equal(t, "short", token)
}
