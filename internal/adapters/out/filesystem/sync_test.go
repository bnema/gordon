package filesystem

import (
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// Publication depends on these errors: a failed sync must not be swallowed.
func TestSyncFailureIsReported(t *testing.T) {
	f, err := os.Create(filepath.Join(t.TempDir(), "f"))
	require.NoError(t, err)
	require.NoError(t, f.Close())

	require.ErrorIs(t, syncAndClose(f), fs.ErrClosed)
	require.ErrorIs(t, syncFile(filepath.Join(t.TempDir(), "missing")), fs.ErrNotExist)
}
