package cli

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/charmbracelet/lipgloss"
	"github.com/muesli/termenv"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bnema/gordon/internal/adapters/in/cli/remote"
	"github.com/bnema/gordon/internal/adapters/in/cli/ui/styles"
)

// hostileText clears the screen, rewrites the line and reverses the text.
const hostileText = "\x1b[2Jbad\rrequest \u202eoverride\n\tsecond \x1b]0;title\x07line"

const cleanText = "badrequest override\n\tsecond line"

func isolateRemoteEnv(t *testing.T) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("GORDON_REMOTE", "")
	t.Setenv("GORDON_TOKEN", "")
	previousRemote, previousToken, previousInsecure := remoteFlag, tokenFlag, insecureTLSFlag
	t.Cleanup(func() { remoteFlag, tokenFlag, insecureTLSFlag = previousRemote, previousToken, previousInsecure })
}

func TestRootCommandSanitizesRemoteErrors(t *testing.T) {
	isolateRemoteEnv(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		assert.NoError(t, json.NewEncoder(w).Encode(map[string]string{"error": hostileText}))
	}))
	defer server.Close()

	var stderr bytes.Buffer
	root := NewRootCmd()
	root.SetOut(&bytes.Buffer{})
	root.SetErr(&stderr)
	root.SetArgs([]string{"daemon", "status", "--remote", server.URL})
	err := root.Execute()

	require.Error(t, err)
	assert.Contains(t, stderr.String(), cleanText)
	assert.NotContains(t, stderr.String(), "\x1b")
	assert.NotContains(t, stderr.String(), "\r")
	assert.NotContains(t, stderr.String(), "\u202e")
	var httpErr *remote.HTTPError
	require.ErrorAs(t, err, &httpErr)
	assert.Equal(t, hostileText, httpErr.Body, "decisions keep the original value")
}

func TestSanitizedDeployFailure(t *testing.T) {
	root := &cobra.Command{Use: "gordon", SilenceUsage: true}
	root.AddCommand(&cobra.Command{Use: "deploy", RunE: func(*cobra.Command, []string) error {
		return formatDeployFailure(&remote.HTTPError{Body: "sum\x1b[31mmary", Cause: "ca\ruse", Hint: "hi\u202ent", Structured: true})
	}})
	sanitizeCommandErrors(root)
	var stderr bytes.Buffer
	root.SetErr(&stderr)
	root.SetArgs([]string{"deploy"})
	require.Error(t, root.Execute())

	assert.Contains(t, stderr.String(), "summary\nCause: cause\nHint: hint\n")
	assert.NotContains(t, stderr.String(), "\x1b")
}

func TestStyledVerificationWarningKeepsItsStyle(t *testing.T) {
	previous := lipgloss.ColorProfile()
	lipgloss.SetColorProfile(termenv.ANSI256)
	t.Cleanup(func() { lipgloss.SetColorProfile(previous) })
	isolateRemoteEnv(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		assert.NoError(t, json.NewEncoder(w).Encode(map[string]string{"error": "no\x1b[2Jpe"}))
	}))
	defer server.Close()
	remoteFlag, tokenFlag = server.URL, "token"

	var out bytes.Buffer
	require.Error(t, runAuthLoginVerify(t.Context(), &out, false))

	want := styles.RenderWarning("Token verification failed for '" + server.URL + "': ephemeral token exchange: 400 Bad Request: nope")
	require.Contains(t, want, "\x1b[", "the style is active")
	assert.Equal(t, want+"\n", out.String())
}
