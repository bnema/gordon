package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"bnema.dev/zerowrap"
	"github.com/stretchr/testify/require"

	"github.com/bnema/gordon/internal/app"
	"github.com/bnema/gordon/internal/domain"
)

// A lower-trust user controls the working directory; it must never choose the
// root certificate that becomes trusted host-wide.
func TestCAInstallIgnoresWorkingDirectory(t *testing.T) {
	const systemConfig = "/etc/gordon/gordon.toml"
	if _, err := os.Stat(systemConfig); err == nil {
		t.Skip(systemConfig + " exists and would be read as the server config")
	}
	const edge = "\n[entrypoints.edge]\nprotocol = \"smart_tcp\"\n"
	stubCARemote(t, nil)
	t.Setenv("GORDON_SERVER_DATA_DIR", "")
	home, cwd := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Chdir(cwd)
	previous := cliConfigPath
	cliConfigPath = ""
	t.Cleanup(func() { cliConfigPath = previous })
	installed, _ := stubTrustStore(t)

	require.NoError(t, os.WriteFile("gordon.toml", []byte("[server]\ndata_dir = \""+cwd+"\"\n"+edge), 0o600))
	writeP256Root(t, cwd)
	writeP256Root(t, filepath.Join(cwd, "~", ".gordon"))
	_, _, err := runCA(t, "install")
	require.Error(t, err)
	require.Empty(t, *installed)

	configDir := filepath.Join(home, ".config", "gordon")
	require.NoError(t, os.MkdirAll(configDir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(configDir, "gordon.toml"), []byte("[server]\ndata_dir = \"~/.gordon\"\n"+edge), 0o600))
	want := testFingerprint(t, writeP256Root(t, filepath.Join(home, ".gordon")))
	_, _, err = runCA(t, "install")
	require.ErrorContains(t, err, filepath.Join(cwd, "~", ".gordon"))
	require.Empty(t, *installed)

	require.NoError(t, os.RemoveAll(filepath.Join(cwd, "~")))
	_, stderr, err := runCA(t, "install")
	require.NoError(t, err)
	require.Equal(t, []string{want}, *installed)
	require.Contains(t, stderr, want)
}

func TestGetLocalServices_RefusesLiteralTildeDirectory(t *testing.T) {
	t.Setenv("GORDON_SERVER_DATA_DIR", "")
	t.Setenv("HOME", t.TempDir())
	cwd := t.TempDir()
	t.Chdir(cwd)
	config := filepath.Join(t.TempDir(), "gordon.toml")
	require.NoError(t, os.WriteFile(config, []byte("[server]\ndata_dir = \"~\"\n"), 0o600))
	require.NoError(t, os.Mkdir("~", 0o700))

	_, err := GetLocalServices(config)
	require.ErrorContains(t, err, filepath.Join(cwd, "~"))
}

func TestTokenRevokeUsesServerDataDir(t *testing.T) {
	configured, effective := t.TempDir(), t.TempDir()
	config := filepath.Join(t.TempDir(), "gordon.toml")
	require.NoError(t, os.WriteFile(config, []byte("[server]\ndata_dir = \""+configured+"\"\n[auth]\nsecrets_backend = \"unsafe\"\n"), 0o600))
	t.Setenv("GORDON_SERVER_DATA_DIR", effective)
	t.Setenv(app.TokenSecretEnvVar, "test-token-secret-that-is-at-least-32-bytes-long")

	var out bytes.Buffer
	require.NoError(t, runTokenGenerate(t.Context(), "ci", "push,pull", "1h", config, "web", &out, true, false))
	raw := string(bytes.TrimSpace(out.Bytes()))

	log := zerowrap.Default()
	settings, err := app.LoadAuthSettings(t.Context(), config, log)
	require.NoError(t, err)
	require.Equal(t, effective, settings.DataDir)
	server, err := createAuthServiceForCLI(settings, log)
	require.NoError(t, err)
	claims, err := server.ValidateToken(t.Context(), raw)
	require.NoError(t, err)

	require.ErrorContains(t, runTokenRevoke(t.Context(), "unknown-id", config), "holds no such token")
	require.NoError(t, runTokenRevoke(t.Context(), claims.ID, config))
	server, err = createAuthServiceForCLI(settings, log)
	require.NoError(t, err)
	_, err = server.ValidateToken(t.Context(), raw)
	require.ErrorIs(t, err, domain.ErrRevokedToken)
	entries, err := os.ReadDir(configured)
	require.NoError(t, err)
	require.Empty(t, entries)

	// An unreadable entry: the token may or may not exist.
	require.NoError(t, os.WriteFile(filepath.Join(effective, "secrets", "gordon", "registry", "tokens", "broken.json"), []byte("{"), 0o600))
	err = runTokenRevoke(t.Context(), "other-id", config)
	require.ErrorContains(t, err, "other-id was revoked, but its presence")
	require.ErrorContains(t, err, "broken.json")
	require.NotContains(t, err.Error(), "holds no such token")
	require.NoError(t, runTokenRevoke(t.Context(), claims.ID, config))
}
