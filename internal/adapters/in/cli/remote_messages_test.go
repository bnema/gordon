package cli

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bnema/gordon/internal/adapters/in/cli/remote"
)

func TestInferSavedRemote_RefusesInvocationTokenForSeveralRemotes(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	t.Setenv("GORDON_REMOTE", "")
	t.Setenv("GORDON_TOKEN", "one-server-token")
	previousRemote, previousToken := remoteFlag, tokenFlag
	remoteFlag, tokenFlag = "", ""
	t.Cleanup(func() { remoteFlag, tokenFlag = previousRemote, previousToken })
	require.NoError(t, remote.SaveRemotes("", &remote.ClientConfig{Remotes: map[string]remote.RemoteEntry{
		"one": {URL: "https://one.example"},
		"two": {URL: "https://two.example"},
	}}))

	_, err := inferSavedRemote(t.Context(), "image", "app", func(context.Context, *remote.Client) (bool, error) {
		t.Fatal("no remote may receive the token")
		return false, nil
	})

	require.ErrorContains(t, err, "--token-file or GORDON_TOKEN")
	require.ErrorContains(t, err, "--remote")
}

func TestBackupFailureRemovesTerminalControlText(t *testing.T) {
	err := backupFailure("backup", "job-1", "dump \x1b[2Jfailed\r", "line one\n\x1b]0;title\x07line\x00 two")

	assert.Equal(t, "backup job-1 failed: dump failed\nline one\nline two", err.Error())
}
