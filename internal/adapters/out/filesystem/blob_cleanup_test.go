package filesystem

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"bnema.dev/zerowrap"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bnema/gordon/internal/domain"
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

// blockedUpload is an upload held open by a client that has not sent anything.
type blockedUpload struct {
	bs       *BlobStorage
	id       string
	appended chan error
	// release lets the client finish. It is safe to call more than once.
	release func()
	// workers holds every goroutine that the test cleanup joins.
	workers sync.WaitGroup
}

// newBlockedUpload returns once the append is reading the request body. The
// cleanup releases the upload and joins the workers, also when the test fails.
func newBlockedUpload(t *testing.T) *blockedUpload {
	t.Helper()
	bs, err := NewBlobStorage(t.TempDir(), zerowrap.Default())
	require.NoError(t, err)
	id, err := bs.StartBlobUpload("team/a")
	require.NoError(t, err)
	body := &blockingBody{started: make(chan struct{}), release: make(chan struct{})}
	u := &blockedUpload{
		bs: bs, id: id,
		appended: make(chan error, 1),
		release:  sync.OnceFunc(func() { close(body.release) }),
	}
	t.Cleanup(func() {
		u.release()
		u.workers.Wait()
	})
	u.workers.Go(func() {
		_, err := bs.AppendBlobChunk("team/a", id, body, -1, 1<<20)
		u.appended <- err
	})
	select {
	case <-body.started:
	case err := <-u.appended:
		t.Fatalf("append ended before reading the body: %v", err)
	}
	return u
}

// Cleanup runs while prune holds the process-wide GC locks. An upload whose
// client is still sending must be skipped, never waited for.
func TestBlobStorage_CleanupStaleUploads_SkipsUploadInUse(t *testing.T) {
	u := newBlockedUpload(t)
	uploadPath, err := u.bs.getUploadPath(u.id)
	require.NoError(t, err)
	stale := time.Now().Add(-48 * time.Hour)
	require.NoError(t, os.Chtimes(uploadPath, stale, stale))

	cleaned := make(chan int, 1)
	u.workers.Go(func() {
		removed, _, err := u.bs.CleanupStaleUploads(24 * time.Hour)
		assert.NoError(t, err)
		cleaned <- removed
	})
	select {
	case removed := <-cleaned:
		assert.Zero(t, removed)
	case <-time.After(5 * time.Second):
		t.Fatal("cleanup waits for a client-paced upload")
	}
	u.release()
	require.NoError(t, <-u.appended)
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

// Finalizing runs under the registry lock prune waits for, so it must not
// wait for another request that is still sending to the same upload.
func TestBlobStorage_FinishBlobUpload_RefusesUploadInUse(t *testing.T) {
	u := newBlockedUpload(t)

	finished := make(chan error, 1)
	const empty = "sha256:e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
	u.workers.Go(func() { finished <- u.bs.FinishBlobUpload("team/a", u.id, empty) })
	select {
	case err := <-finished:
		require.ErrorIs(t, err, domain.ErrUploadInUse)
	case <-time.After(5 * time.Second):
		t.Fatal("finalizing waits for a client-paced upload")
	}
	u.release()
	require.NoError(t, <-u.appended)
	require.NoError(t, u.bs.FinishBlobUpload("team/a", u.id, empty))
}

func TestBlobStorage_StartBlobUpload_BoundsPendingUploads(t *testing.T) {
	root := t.TempDir()
	bs, err := NewBlobStorage(root, zerowrap.Default())
	require.NoError(t, err)
	var first string
	for i := range maxPendingUploadsPerRepository {
		id, err := bs.StartBlobUpload("team/a")
		require.NoError(t, err)
		if i == 0 {
			first = id
		}
	}
	_, err = bs.StartBlobUpload("team/a")
	require.ErrorIs(t, err, domain.ErrTooManyUploads)
	_, err = bs.StartBlobUpload("team/b")
	require.NoError(t, err, "other repositories are not affected")

	require.NoError(t, bs.CancelBlobUpload("team/a", first))
	second, err := bs.StartBlobUpload("team/a")
	require.NoError(t, err, "a finished or canceled upload frees its place")

	// Abandoned uploads expire without a prune run, also after a restart.
	uploadPath, err := bs.getUploadPath(second)
	require.NoError(t, err)
	stale := time.Now().Add(-48 * time.Hour)
	require.NoError(t, os.Chtimes(uploadPath, stale, stale))
	bs, err = NewBlobStorage(root, zerowrap.Default())
	require.NoError(t, err)
	_, err = bs.StartBlobUpload("team/a")
	require.NoError(t, err)
	assert.NoFileExists(t, uploadPath)
}

func TestBlobStorage_StartBlobUpload_BoundsPendingUploadsAcrossRepositories(t *testing.T) {
	bs, err := NewBlobStorage(t.TempDir(), zerowrap.Default())
	require.NoError(t, err)
	var last, lastRepository string
	for i := range maxPendingUploads {
		lastRepository = fmt.Sprintf("team/%d", i/maxPendingUploadsPerRepository)
		last, err = bs.StartBlobUpload(lastRepository)
		require.NoError(t, err)
	}
	_, err = bs.StartBlobUpload("team/new")
	require.ErrorIs(t, err, domain.ErrTooManyUploads)

	require.NoError(t, bs.CancelBlobUpload(lastRepository, last))
	_, err = bs.StartBlobUpload("team/new")
	require.NoError(t, err, "a removed upload returns capacity")
}
