package app

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Startup, config validate and the token commands print this error.
func TestStartupParseErrorNeverQuotesTheFile(t *testing.T) {
	for file, tc := range map[string]struct{ content, position string }{
		"gordon.toml": {"[telemetry]\nauth_token = S3CRET\n", "line 2, column 14"},
		"gordon.yaml": {"S3CRET\n", "syntax error"},
		"gordon.json": {`{"telemetry": S3CRET}`, "syntax error"},
	} {
		t.Run(file, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), file)
			require.NoError(t, os.WriteFile(path, []byte(tc.content), 0o600))
			_, _, err := initConfig(path)
			require.ErrorContains(t, err, tc.position)
			assert.ErrorContains(t, err, path)
			for _, quoted := range []string{"S3CRET", "U+0053", "'S'"} {
				assert.NotContains(t, err.Error(), quoted)
			}
		})
	}
}

func TestLoadConfigKeepsMissingFileErrors(t *testing.T) {
	_, _, err := initConfig(filepath.Join(t.TempDir(), "gordon.toml"))
	require.ErrorIs(t, err, os.ErrNotExist)

	var notFound viper.ConfigFileNotFoundError
	require.ErrorAs(t, RedactParseError(viper.ConfigFileNotFoundError{}, ""), &notFound)
}
