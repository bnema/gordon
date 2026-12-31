package cli

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLocalServicesParseErrorNeverQuotesTheFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "gordon.toml")
	require.NoError(t, os.WriteFile(path, []byte("[telemetry]\nauth_token = S3CRET\n"), 0o600))
	_, err := GetLocalServices(path)
	require.ErrorContains(t, err, "line 2, column 14")
	assert.ErrorContains(t, err, path)
	assert.NotContains(t, err.Error(), "U+0053")
}
