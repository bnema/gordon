package remote

import (
	"context"
	"io"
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

	"github.com/bnema/gordon/internal/adapters/dto"
)

// useFakePass replaces pass with a file-backed script, so tests never reach
// the developer's password store, and isolates the remotes file. It returns the
// password store. Files named FAIL and FAIL_LS there make rm and ls fail.
func useFakePass(t *testing.T) string {
	t.Helper()
	binDir, dataDir := t.TempDir(), t.TempDir()
	script := `#!/bin/bash
DATA="` + dataDir + `"
export PATH=/usr/bin:/bin
cmd="$1"; shift
case "$cmd" in
ls) [ ! -e "$DATA/FAIL_LS" ] ;;
show) f="$DATA/$1.gpg"; [ -f "$f" ] || { echo "Error: $1 is not in the password store." >&2; exit 1; }; cat "$f" ;;
insert) mkdir -p "$(dirname "$DATA/$3")"; cat > "$DATA/$3.gpg" ;;
rm) [ -e "$DATA/FAIL" ] && { echo "gpg failure" >&2; exit 2; }
  f="$DATA/$2.gpg"; [ -f "$f" ] || { echo "Error: $2 is not in the password store." >&2; exit 1; }; rm "$f" ;;
esac
`
	require.NoError(t, os.WriteFile(filepath.Join(binDir, "pass"), []byte(script), 0o755)) //nolint:gosec // test script must be executable
	t.Setenv("PATH", binDir+":/usr/bin")
	t.Setenv("PASSWORD_STORE_DIR", dataDir)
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

// Without a working pass, an entry left in the store must block everything that
// would later send it to another server.
func TestRemoteTokenThatCannotBeDeleted(t *testing.T) {
	broken := map[string]func(t *testing.T, store string){
		"pass missing from PATH": func(t *testing.T, _ string) {
			t.Setenv("PATH", t.TempDir())
			passAvailableOnce = sync.Once{}
		},
		"pass failing": func(t *testing.T, store string) {
			for _, name := range []string{"FAIL", "FAIL_LS"} {
				require.NoError(t, os.WriteFile(filepath.Join(store, name), nil, 0o600))
			}
			passAvailableOnce = sync.Once{}
		},
	}
	for name, breakPass := range broken {
		t.Run(name, func(t *testing.T) {
			store := useFakePass(t)
			require.NoError(t, AddRemote("prod", "https://one.example", "", false))
			require.NoError(t, UpdateRemoteToken("prod", "token-one"))
			require.NoError(t, AddRemote("empty", "https://one.example", "", false))
			breakPass(t, store)

			err := AddRemote("prod", "https://two.example", "", false)
			require.ErrorContains(t, err, "was not saved")
			require.ErrorContains(t, err, "pass rm gordon/remotes/prod/token")
			require.ErrorContains(t, RemoveRemote("prod"), "was not removed")
			require.ErrorContains(t, ClearRemoteToken("prod"), "is unchanged")
			remotes, _, err := ListRemotes()
			require.NoError(t, err)
			assert.Equal(t, "https://one.example", remotes["prod"].URL)
			assert.FileExists(t, filepath.Join(store, "gordon", "remotes", "prod", "token.gpg"))

			// No entry file: nothing is stored.
			require.NoError(t, AddRemote("empty", "https://two.example", "", false))
			require.NoError(t, RemoveRemote("empty"))
		})
	}
	t.Run("only pass ls fails", func(t *testing.T) {
		store := useFakePass(t)
		require.NoError(t, AddRemote("prod", "https://one.example", "", false))
		require.NoError(t, UpdateRemoteToken("prod", "token-one"))
		require.NoError(t, os.WriteFile(filepath.Join(store, "FAIL_LS"), nil, 0o600))
		passAvailableOnce = sync.Once{}

		require.NoError(t, AddRemote("prod", "https://two.example", "", false))
		assert.NoFileExists(t, filepath.Join(store, "gordon", "remotes", "prod", "token.gpg"))
	})
	t.Run("no password store", func(t *testing.T) {
		useFakePass(t)
		t.Setenv("PATH", t.TempDir())
		t.Setenv("PASSWORD_STORE_DIR", "")
		require.NoError(t, AddRemote("prod", "https://one.example", "", false))
		require.NoError(t, AddRemote("prod", "https://two.example", "", false))
		require.NoError(t, ClearRemoteToken("prod"))
		require.NoError(t, RemoveRemote("prod"))
	})
}

func TestSaveRemotesTightensExistingFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "remotes.toml")
	require.NoError(t, os.WriteFile(path, nil, 0o600))
	require.NoError(t, os.Chmod(path, 0o644)) //nolint:gosec // the loose mode is the point of the test
	before, err := os.Stat(path)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o644), before.Mode().Perm())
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
	redirect := func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+r.URL.RequestURI(), http.StatusTemporaryRedirect)
	}

	t.Run("token exchange", func(t *testing.T) {
		origin := httptest.NewServer(http.HandlerFunc(redirect))
		defer origin.Close()

		client := NewClient(origin.URL, WithToken(testStoredJWT(t)))
		_, err := client.ExchangeRegistryToken(context.Background(), "ci-bot")
		require.ErrorIs(t, err, ErrCrossOriginRedirect)
		_, err = client.GetStatus(context.Background())
		require.ErrorIs(t, err, ErrCrossOriginRedirect)
		assert.Zero(t, leaked.Load())
	})
	t.Run("authenticated request with a body", func(t *testing.T) {
		var redirected atomic.Int32
		origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/auth/token" {
				_, _ = w.Write([]byte(`{"token":"short","expires_in":300}`))
				return
			}
			assert.Equal(t, "Bearer short", r.Header.Get("Authorization"))
			redirected.Add(1)
			redirect(w, r)
		}))
		defer origin.Close()

		client := NewClient(origin.URL, WithToken(testStoredJWT(t)))
		_, _, err := client.SetImageApp(context.Background(), "web", dto.AppSetImageRequest{Service: "web"})
		require.ErrorIs(t, err, ErrCrossOriginRedirect)
		assert.Equal(t, int32(1), redirected.Load())
		assert.Zero(t, leaked.Load())
	})
}

// An upgrade to HTTPS on the same host keeps the credentials and the body.
func TestStoredTokenRequestsFollowUpgradeToHTTPS(t *testing.T) {
	var served atomic.Int32
	secure := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/auth/token" {
			_, _ = w.Write([]byte(`{"token":"short","expires_in":300}`))
			return
		}
		served.Add(1)
		assert.Equal(t, "Bearer short", r.Header.Get("Authorization"))
		body, err := io.ReadAll(r.Body)
		assert.NoError(t, err)
		assert.Contains(t, string(body), `"service":"web"`)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer secure.Close()
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, secure.URL+r.URL.RequestURI(), http.StatusTemporaryRedirect)
	}))
	defer plain.Close()

	client := NewClient(plain.URL, WithHTTPClient(secure.Client()), WithToken(testStoredJWT(t)))
	_, _, err := client.SetImageApp(context.Background(), "web", dto.AppSetImageRequest{Service: "web"})
	require.NoError(t, err)
	assert.Equal(t, int32(1), served.Load())
}

func TestStoredTokenRequestsRefuseDowngradeToHTTP(t *testing.T) {
	var leaked atomic.Int32
	plain := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		leaked.Add(1)
	}))
	defer plain.Close()
	secure := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/auth/token" {
			_, _ = w.Write([]byte(`{"token":"short","expires_in":300}`))
			return
		}
		http.Redirect(w, r, plain.URL+r.URL.RequestURI(), http.StatusTemporaryRedirect)
	}))
	defer secure.Close()

	client := NewClient(secure.URL, WithHTTPClient(secure.Client()), WithToken(testStoredJWT(t)))
	_, _, err := client.SetImageApp(context.Background(), "web", dto.AppSetImageRequest{Service: "web"})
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
