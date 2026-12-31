package filesystem

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A tag missing from the index looks unreferenced to prune, so a push that
// cannot index its tag must fail and be retried.
func TestManifestStorage_PutManifestFailsWhenTagCannotBeIndexed(t *testing.T) {
	root := t.TempDir()
	storage, err := NewManifestStorage(root, testLogger())
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Join(root, "repositories", "app", "tags.json"), 0o750))

	err = storage.PutManifest("app", "v1", "application/vnd.oci.image.manifest.v1+json", []byte("{}"))

	require.ErrorContains(t, err, "tags list")
}

func TestManifestStorage_ListTagFiles(t *testing.T) {
	root := t.TempDir()
	storage, err := NewManifestStorage(root, testLogger())
	require.NoError(t, err)

	tags, err := storage.ListTagFiles("app")
	require.NoError(t, err)
	assert.Empty(t, tags)

	// A tag push also stores a .contenttype file, a digest copy and tags.json.
	require.NoError(t, storage.PutManifest("app", "v1", "application/vnd.oci.image.manifest.v1+json", []byte("{}")))
	manifests := filepath.Join(root, "repositories", "app", "manifests")
	// A manifest stored without a content type and a leftover temporary file.
	require.NoError(t, os.WriteFile(filepath.Join(manifests, "old"), []byte("{}"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(manifests, ".tmp-123"), []byte("{"), 0o600))
	require.NoError(t, os.Mkdir(filepath.Join(manifests, "nested"), 0o750))

	tags, err = storage.ListTagFiles("app")

	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"v1", "old"}, tags)
}
