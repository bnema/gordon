package filesystem

import (
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"bnema.dev/zerowrap"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBlobStorage_CleanupStaleUploads_RemovesOldFiles(t *testing.T) {
	tmpDir := t.TempDir()
	bs, err := NewBlobStorage(tmpDir, zerowrap.Default())
	require.NoError(t, err)

	uploadsDir := filepath.Join(tmpDir, "uploads")
	stalePath := filepath.Join(uploadsDir, "stale-uuid-1234")
	require.NoError(t, os.WriteFile(stalePath, make([]byte, 1024), 0600))
	staleTime := time.Now().Add(-48 * time.Hour)
	require.NoError(t, os.Chtimes(stalePath, staleTime, staleTime))

	removed, bytes, err := bs.CleanupStaleUploads(24 * time.Hour)
	require.NoError(t, err)
	assert.Equal(t, 1, removed)
	assert.Equal(t, int64(1024), bytes)
	assert.NoFileExists(t, stalePath)
}

// blockingBody is a request body whose client has not sent anything yet.
type blockingBody struct{ started, release chan struct{} }

func (b *blockingBody) Read([]byte) (int, error) {
	close(b.started)
	<-b.release
	return 0, io.EOF
}

// Cleanup runs while prune holds the process-wide GC locks. An upload whose
// client is still sending must be skipped, never waited for.
func TestBlobStorage_CleanupStaleUploads_SkipsUploadInUse(t *testing.T) {
	bs, err := NewBlobStorage(t.TempDir(), zerowrap.Default())
	require.NoError(t, err)
	id, err := bs.StartBlobUpload("team/a")
	require.NoError(t, err)
	uploadPath, err := bs.getUploadPath(id)
	require.NoError(t, err)
	stale := time.Now().Add(-48 * time.Hour)
	require.NoError(t, os.Chtimes(uploadPath, stale, stale))

	body := &blockingBody{started: make(chan struct{}), release: make(chan struct{})}
	appended := make(chan error, 1)
	go func() {
		_, err := bs.AppendBlobChunk("team/a", id, body, -1, 1<<20)
		appended <- err
	}()
	<-body.started

	cleaned := make(chan int, 1)
	go func() {
		removed, _, err := bs.CleanupStaleUploads(24 * time.Hour)
		assert.NoError(t, err)
		cleaned <- removed
	}()
	select {
	case removed := <-cleaned:
		assert.Zero(t, removed)
	case <-time.After(5 * time.Second):
		t.Error("cleanup waits for a client-paced upload")
	}
	close(body.release)
	require.NoError(t, <-appended)
	assert.FileExists(t, uploadPath)
}

func TestBlobStorage_CleanupStaleUploads_PreservesRecentFiles(t *testing.T) {
	tmpDir := t.TempDir()
	bs, err := NewBlobStorage(tmpDir, zerowrap.Default())
	require.NoError(t, err)

	uploadsDir := filepath.Join(tmpDir, "uploads")
	recentPath := filepath.Join(uploadsDir, "recent-uuid-5678")
	require.NoError(t, os.WriteFile(recentPath, make([]byte, 512), 0600))

	removed, bytes, err := bs.CleanupStaleUploads(24 * time.Hour)
	require.NoError(t, err)
	assert.Equal(t, 0, removed)
	assert.Equal(t, int64(0), bytes)
	assert.FileExists(t, recentPath)
}

func TestBlobStorage_CleanupStaleUploads_EmptyUploadsDir(t *testing.T) {
	tmpDir := t.TempDir()
	bs, err := NewBlobStorage(tmpDir, zerowrap.Default())
	require.NoError(t, err)

	removed, bytes, err := bs.CleanupStaleUploads(24 * time.Hour)
	require.NoError(t, err)
	assert.Equal(t, 0, removed)
	assert.Equal(t, int64(0), bytes)
}

func TestBlobStorage_CleanupStaleUploads_MixedAges(t *testing.T) {
	tmpDir := t.TempDir()
	bs, err := NewBlobStorage(tmpDir, zerowrap.Default())
	require.NoError(t, err)

	uploadsDir := filepath.Join(tmpDir, "uploads")

	stalePath := filepath.Join(uploadsDir, "stale-uuid")
	require.NoError(t, os.WriteFile(stalePath, make([]byte, 2048), 0600))
	staleTime := time.Now().Add(-72 * time.Hour)
	require.NoError(t, os.Chtimes(stalePath, staleTime, staleTime))

	recentPath := filepath.Join(uploadsDir, "recent-uuid")
	require.NoError(t, os.WriteFile(recentPath, make([]byte, 512), 0600))

	removed, bytes, err := bs.CleanupStaleUploads(24 * time.Hour)
	require.NoError(t, err)
	assert.Equal(t, 1, removed)
	assert.Equal(t, int64(2048), bytes)
	assert.NoFileExists(t, stalePath)
	assert.FileExists(t, recentPath)
}
