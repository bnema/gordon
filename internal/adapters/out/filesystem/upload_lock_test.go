//go:build unix

package filesystem

import (
	"os"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bnema/gordon/internal/domain"
)

func uploadLockCount(s *BlobStorage) (count int) {
	s.uploadLocks.Range(func(any, any) bool { count++; return true })
	return count
}

func TestBlobStorage_FinishMissingUploadLeavesNoLock(t *testing.T) {
	storage, err := NewBlobStorage(t.TempDir(), testLogger())
	require.NoError(t, err)
	id, err := storage.StartBlobUpload("app")
	require.NoError(t, err)
	path, err := storage.getUploadPath(id)
	require.NoError(t, err)
	require.NoError(t, os.Remove(path))

	err = storage.FinishBlobUpload("app", id, digestForData(nil))

	assert.ErrorIs(t, err, domain.ErrUploadNotFound)
	assert.Zero(t, uploadLockCount(storage))
}

// An upload can finish between the directory listing and its removal.
func TestBlobStorage_RemoveVanishedStaleUploadLeavesNoLock(t *testing.T) {
	storage, err := NewBlobStorage(t.TempDir(), testLogger())
	require.NoError(t, err)

	_, removed := storage.removeStaleUpload(filepath.Join(storage.rootDir, "uploads"), "550e8400-e29b-41d4-a716-446655440000", time.Now())

	assert.False(t, removed)
	assert.Zero(t, uploadLockCount(storage))
}

// Reading a FIFO blocks, which shows whether an ownership file is read.
func TestBlobStorage_FullUploadLimitReadsNoOwnershipFile(t *testing.T) {
	storage, err := NewBlobStorage(t.TempDir(), testLogger())
	require.NoError(t, err)
	storage.lastSweep = time.Now()
	uploads := filepath.Join(storage.rootDir, "uploads")
	fifo := filepath.Join(uploads, "0"+uploadRepoSuffix)
	require.NoError(t, syscall.Mkfifo(fifo, 0o600))
	for i := 1; i < maxPendingUploads; i++ {
		require.NoError(t, os.WriteFile(filepath.Join(uploads, strconv.Itoa(i)+uploadRepoSuffix), []byte("app"), 0o600))
	}

	done := make(chan error, 1)
	go func() {
		_, err := storage.StartBlobUpload("app")
		done <- err
	}()

	select {
	case err := <-done:
		assert.ErrorIs(t, err, domain.ErrTooManyUploads)
	case <-time.After(2 * time.Second):
		t.Error("an ownership file was read")
		writer, err := os.OpenFile(fifo, os.O_WRONLY, 0)
		require.NoError(t, err)
		require.NoError(t, writer.Close())
		<-done
	}
}
