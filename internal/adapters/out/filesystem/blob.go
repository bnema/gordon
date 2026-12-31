// Package filesystem implements storage adapters using the local filesystem.
package filesystem

import (
	"crypto/sha256"
	"crypto/sha512"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"bnema.dev/zerowrap"
	"github.com/google/uuid"

	"github.com/bnema/gordon/internal/domain"
	"github.com/bnema/gordon/pkg/validation"
)

// BlobStorage implements the BlobStorage interface using the local filesystem.
type BlobStorage struct {
	rootDir     string
	log         zerowrap.Logger
	uploadLocks sync.Map

	// pendingMu makes counting unfinished uploads and adding one atomic.
	pendingMu sync.Mutex
	lastSweep time.Time
}

// NewBlobStorage creates a new filesystem blob storage instance.
func NewBlobStorage(rootDir string, log zerowrap.Logger) (*BlobStorage, error) {
	// Create directory structure if it doesn't exist
	dirs := []string{
		filepath.Join(rootDir, "blobs"),
		filepath.Join(rootDir, "uploads"),
		filepath.Join(rootDir, "ownership"),
	}

	for _, dir := range dirs {
		if err := os.MkdirAll(dir, 0750); err != nil {
			return nil, fmt.Errorf("failed to create directory %s: %w", dir, err)
		}
	}

	log.Info().
		Str(zerowrap.FieldLayer, "adapter").
		Str(zerowrap.FieldAdapter, "filesystem").
		Str("root_dir", rootDir).
		Msg("blob storage initialized")

	return &BlobStorage{
		rootDir: rootDir,
		log:     log,
	}, nil
}

// GetBlob retrieves a blob by digest.
func (s *BlobStorage) GetBlob(digest string) (io.ReadCloser, error) {
	blobPath, err := s.getBlobPath(digest)
	if err != nil {
		return nil, fmt.Errorf("invalid path: %w", err)
	}

	file, err := os.Open(blobPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("blob not found: %s", digest)
		}
		return nil, fmt.Errorf("failed to open blob: %w", err)
	}

	return file, nil
}

// GetBlobPath returns the filesystem path to a blob.
func (s *BlobStorage) GetBlobPath(digest string) (string, error) {
	path, err := s.getBlobPath(digest)
	if err != nil {
		return "", fmt.Errorf("invalid path: %w", err)
	}
	if _, err := os.Stat(path); err != nil {
		if os.IsNotExist(err) {
			return "", fmt.Errorf("%w: %s", domain.ErrBlobNotFound, digest)
		}
		return "", err
	}
	return path, nil
}

// PutBlob stores a blob with the given digest.
func (s *BlobStorage) PutBlob(digest string, data io.Reader, size int64) error {
	blobPath, err := s.getBlobPath(digest)
	if err != nil {
		return fmt.Errorf("invalid path: %w", err)
	}

	// Create directory if it doesn't exist
	if err := os.MkdirAll(filepath.Dir(blobPath), 0750); err != nil {
		return fmt.Errorf("failed to create blob directory: %w", err)
	}

	// Create temporary file first. The name is unique: two writers of one
	// digest sharing a file could publish it while one still writes to it.
	tmpPath := blobPath + "." + uuid.NewString() + ".tmp"
	file, err := os.OpenFile(tmpPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0666) //nolint:gosec // same mode as os.Create, umask applies
	if err != nil {
		return fmt.Errorf("failed to create temporary blob file: %w", err)
	}
	defer file.Close()

	// Copy data to file
	written, err := io.Copy(file, data)
	if err != nil {
		os.Remove(tmpPath)
		return fmt.Errorf("failed to write blob data: %w", err)
	}

	// Verify size if provided
	if size > 0 && written != size {
		os.Remove(tmpPath)
		return fmt.Errorf("blob size mismatch: expected %d, got %d", size, written)
	}

	if err := syncAndClose(file); err != nil {
		os.Remove(tmpPath)
		return fmt.Errorf("failed to sync blob data: %w", err)
	}

	// Move to final location
	if err := os.Rename(tmpPath, blobPath); err != nil {
		os.Remove(tmpPath)
		return fmt.Errorf("failed to move blob to final location: %w", err)
	}
	syncDir(filepath.Dir(blobPath))

	s.log.Info().
		Str(zerowrap.FieldLayer, "adapter").
		Str(zerowrap.FieldAdapter, "filesystem").
		Str("digest", digest).
		Int64(zerowrap.FieldSize, written).
		Msg("blob stored")

	return nil
}

// DeleteBlob removes a blob by digest.
// Returns the size in bytes of the removed blob.
func (s *BlobStorage) DeleteBlob(digest string) (int64, error) {
	blobPath, err := s.getBlobPath(digest)
	if err != nil {
		return 0, fmt.Errorf("invalid path: %w", err)
	}

	info, err := os.Stat(blobPath)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, fmt.Errorf("blob not found: %s", digest)
		}
		return 0, fmt.Errorf("failed to stat blob: %w", err)
	}
	size := info.Size()

	if err := os.Remove(blobPath); err != nil {
		return 0, fmt.Errorf("failed to delete blob: %w", err)
	}

	s.log.Info().
		Str(zerowrap.FieldLayer, "adapter").
		Str(zerowrap.FieldAdapter, "filesystem").
		Str("digest", digest).
		Int64(zerowrap.FieldSize, size).
		Msg("blob deleted")

	return size, nil
}

// BlobExists checks if a blob exists.
func (s *BlobStorage) BlobExists(digest string) bool {
	blobPath, err := s.getBlobPath(digest)
	if err != nil {
		return false // Invalid path means blob doesn't exist
	}
	_, err = os.Stat(blobPath)
	return err == nil
}

// ListBlobs returns all blob digests.
func (s *BlobStorage) ListBlobs() ([]string, error) {
	blobsDir := filepath.Join(s.rootDir, "blobs")

	if _, err := os.Stat(blobsDir); err != nil {
		if os.IsNotExist(err) {
			return []string{}, nil
		}
		return nil, fmt.Errorf("failed to access blobs directory: %w", err)
	}

	digests := make([]string, 0)
	err := filepath.Walk(blobsDir, func(path string, info os.FileInfo, err error) error {
		// A vanished blob is only one prune candidate less.
		if vanished(blobsDir, path, err) {
			return nil
		}
		if err != nil {
			return err
		}

		if info.IsDir() {
			return nil
		}

		relPath, err := filepath.Rel(blobsDir, path)
		if err != nil {
			return err
		}

		parts := strings.Split(relPath, string(filepath.Separator))
		if len(parts) < 2 {
			return nil
		}

		digest := parts[0] + ":" + parts[len(parts)-1]
		if err := validation.ValidateDigest(digest); err != nil {
			return nil
		}

		digests = append(digests, digest)
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("failed to list blobs: %w", err)
	}

	return digests, nil
}

// GetBlobModTime returns the last modification time for a blob.
func (s *BlobStorage) GetBlobModTime(digest string) (time.Time, error) {
	blobPath, err := s.getBlobPath(digest)
	if err != nil {
		return time.Time{}, fmt.Errorf("invalid blob path: %w", err)
	}

	info, err := os.Stat(blobPath)
	if err != nil {
		if os.IsNotExist(err) {
			return time.Time{}, fmt.Errorf("blob not found: %s", digest)
		}
		return time.Time{}, fmt.Errorf("failed to stat blob: %w", err)
	}
	return info.ModTime(), nil
}

// StartBlobUpload starts a new blob upload and returns the upload UUID.
func (s *BlobStorage) StartBlobUpload(name string) (string, error) {
	s.pendingMu.Lock()
	defer s.pendingMu.Unlock()
	if err := s.admitUpload(name); err != nil {
		return "", err
	}

	uploadID := uuid.New().String()

	uploadPath, err := s.getUploadPath(uploadID)
	if err != nil {
		return "", fmt.Errorf("invalid upload path: %w", err)
	}

	// Create directory if it doesn't exist
	if err := os.MkdirAll(filepath.Dir(uploadPath), 0750); err != nil {
		return "", fmt.Errorf("failed to create upload directory: %w", err)
	}

	// Create empty upload file
	file, err := os.Create(uploadPath)
	if err != nil {
		return "", fmt.Errorf("failed to create upload file: %w", err)
	}
	file.Close()

	// Bind the upload to the repository that started it. Every later
	// operation on this UUID must present the same repository, so a known
	// upload UUID is not a bearer token for another repository.
	if err := os.WriteFile(uploadRepoPath(uploadPath), []byte(name), 0600); err != nil {
		_ = os.Remove(uploadPath)
		return "", fmt.Errorf("failed to record upload repository: %w", err)
	}

	s.log.Info().
		Str(zerowrap.FieldLayer, "adapter").
		Str(zerowrap.FieldAdapter, "filesystem").
		Str("uuid", uploadID).
		Str("name", name).
		Msg("blob upload started")

	return uploadID, nil
}

// verifyUploadRepository reports the repository that started an upload and
// fails closed when it does not match the requesting repository.
func (s *BlobStorage) verifyUploadRepository(uploadPath, name string) error {
	raw, err := os.ReadFile(uploadRepoPath(uploadPath))
	if err != nil {
		if os.IsNotExist(err) {
			return fmt.Errorf("%w: %s", domain.ErrUploadNotFound, filepath.Base(uploadPath))
		}
		return fmt.Errorf("read upload repository: %w", err)
	}
	if string(raw) != name {
		return fmt.Errorf("%w: %s", domain.ErrUploadNotFound, filepath.Base(uploadPath))
	}
	return nil
}

// uploadRepoSuffix names the sidecar recording an upload's repository.
const uploadRepoSuffix = ".repo"

func uploadRepoPath(uploadPath string) string {
	return uploadPath + uploadRepoSuffix
}

// AppendBlobChunk appends data to an in-progress upload.
func (s *BlobStorage) AppendBlobChunk(name, uuid string, data io.Reader, contentLength, maxBlobSize int64) (int64, error) {
	uploadPath, err := s.getUploadPath(uuid)
	if err != nil {
		return 0, fmt.Errorf("invalid upload path: %w", err)
	}
	if err := s.verifyUploadRepository(uploadPath, name); err != nil {
		return 0, err
	}

	// Clients send the chunks of one upload one after the other, so a held lock
	// is another request: refuse, or a final PUT waits behind a slow PATCH. The
	// lock is released before the caller can answer the client.
	mu, err := s.tryLockUpload(uuid)
	if err != nil {
		return 0, err
	}
	defer mu.Unlock()

	file, err := os.OpenFile(uploadPath, os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		if os.IsNotExist(err) {
			s.cleanupUploadLock(uuid)
			return 0, fmt.Errorf("upload not found: %s", uuid)
		}
		return 0, fmt.Errorf("failed to open upload file: %w", err)
	}
	defer file.Close()

	fi, err := file.Stat()
	if err != nil {
		return 0, fmt.Errorf("failed to get file info: %w", err)
	}
	written, err := writeChunk(file, data, fi.Size(), contentLength, maxBlobSize)
	if err != nil {
		return 0, err
	}

	fi, err = file.Stat()
	if err != nil {
		return 0, fmt.Errorf("failed to get file info: %w", err)
	}

	s.log.Debug().
		Str(zerowrap.FieldLayer, "adapter").
		Str(zerowrap.FieldAdapter, "filesystem").
		Str("uuid", uuid).
		Str("name", name).
		Int64("chunk_size", written).
		Int64("total_size", fi.Size()).
		Msg("appended chunk to blob upload")

	return fi.Size(), nil
}

// writeChunk appends data to an upload of originalSize bytes and returns the
// bytes written. A chunk that exceeds maxBlobSize is not kept.
func writeChunk(file *os.File, data io.Reader, originalSize, contentLength, maxBlobSize int64) (int64, error) {
	if maxBlobSize > 0 {
		remaining := maxBlobSize - originalSize
		if remaining < 0 || (contentLength >= 0 && contentLength > remaining) {
			return 0, domain.ErrBlobSizeExceeded
		}
		data = io.LimitReader(data, remaining+1)
	}

	written, err := io.Copy(file, data)
	if err != nil {
		return 0, fmt.Errorf("failed to write chunk to upload file: %w", err)
	}

	if maxBlobSize > 0 && originalSize+written > maxBlobSize {
		if err := file.Truncate(originalSize); err != nil {
			return 0, fmt.Errorf("failed to truncate oversized upload: %w", err)
		}
		return 0, domain.ErrBlobSizeExceeded
	}
	return written, nil
}

// GetBlobUpload returns a writer for the upload.
// The returned WriteCloser holds the per-upload lock; callers must Close it to release the lock.
func (s *BlobStorage) GetBlobUpload(uuid string) (io.WriteCloser, error) {
	uploadPath, err := s.getUploadPath(uuid)
	if err != nil {
		return nil, fmt.Errorf("invalid upload path: %w", err)
	}

	mu := s.getUploadLock(uuid)
	mu.Lock()

	file, err := os.OpenFile(uploadPath, os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		mu.Unlock()
		if os.IsNotExist(err) {
			s.cleanupUploadLock(uuid)
			return nil, fmt.Errorf("upload not found: %s", uuid)
		}
		return nil, fmt.Errorf("failed to open upload file: %w", err)
	}

	return &lockedWriteCloser{file: file, mu: mu}, nil
}

// lockedWriteCloser wraps an io.WriteCloser and releases a mutex on Close.
type lockedWriteCloser struct {
	file      io.WriteCloser
	mu        *sync.Mutex
	closeOnce sync.Once
	closeErr  error
}

func (lw *lockedWriteCloser) Write(p []byte) (int, error) {
	return lw.file.Write(p)
}

func (lw *lockedWriteCloser) Close() error {
	lw.closeOnce.Do(func() {
		defer lw.mu.Unlock()
		lw.closeErr = lw.file.Close()
	})
	return lw.closeErr
}

// FinishBlobUpload completes an upload for the named repository, moves it
// to blob storage, and records the repository/blob association. The
// association is written only after the content-addressed blob exists and
// only for the repository that started the upload.
func (s *BlobStorage) FinishBlobUpload(name, uuid, digest string) error {
	uploadPath, err := s.getUploadPath(uuid)
	if err != nil {
		return fmt.Errorf("invalid upload path: %w", err)
	}
	if err := s.verifyUploadRepository(uploadPath, name); err != nil {
		return err
	}

	// The caller holds the registry lock prune waits for, and an append holds
	// this one for as long as its client keeps sending: refuse, never wait.
	mu, err := s.tryLockUpload(uuid)
	if err != nil {
		return err
	}
	var gone bool
	defer func() {
		mu.Unlock()
		if gone {
			s.cleanupUploadLock(uuid)
		}
	}()

	// An upload file is never created again, so the lock of a missing one can go
	// even while another request still has it.
	if _, err := os.Stat(uploadPath); errors.Is(err, fs.ErrNotExist) {
		gone = true
		return fmt.Errorf("%w: %s", domain.ErrUploadNotFound, uuid)
	}

	blobPath, err := s.getBlobPath(digest)
	if err != nil {
		return fmt.Errorf("invalid blob path: %w", err)
	}

	// Verify digest before moving to ensure integrity
	if err := s.verifyUploadDigest(uploadPath, digest); err != nil {
		return fmt.Errorf("digest verification failed: %w", err)
	}

	// Create blob directory if it doesn't exist
	if err := os.MkdirAll(filepath.Dir(blobPath), 0750); err != nil {
		return fmt.Errorf("failed to create blob directory: %w", err)
	}

	// Update the timestamp before rename so it survives a restart even when the
	// upload has been open longer than the pending-blob grace period.
	now := time.Now()
	if err := os.Chtimes(uploadPath, now, now); err != nil {
		return fmt.Errorf("failed to mark blob as finalized: %w", err)
	}

	// Appends do not sync: flush the whole upload once, before publishing it.
	if err := syncFile(uploadPath); err != nil {
		return fmt.Errorf("failed to sync blob data: %w", err)
	}

	// Move upload file to blob location.
	if err := os.Rename(uploadPath, blobPath); err != nil {
		return fmt.Errorf("failed to move upload to blob location: %w", err)
	}
	syncDir(filepath.Dir(blobPath))
	gone = true
	_ = os.Remove(uploadRepoPath(uploadPath))

	if err := s.recordBlobOwnership(name, digest); err != nil {
		return err
	}

	s.log.Info().
		Str(zerowrap.FieldLayer, "adapter").
		Str(zerowrap.FieldAdapter, "filesystem").
		Str("uuid", uuid).
		Str("name", name).
		Str("digest", digest).
		Msg("blob upload finished")

	return nil
}

// CancelBlobUpload cancels an in-progress upload owned by the named
// repository.
func (s *BlobStorage) CancelBlobUpload(name, uuid string) error {
	uploadPath, err := s.getUploadPath(uuid)
	if err != nil {
		return fmt.Errorf("invalid upload path: %w", err)
	}
	if err := s.verifyUploadRepository(uploadPath, name); err != nil {
		return err
	}

	mu := s.getUploadLock(uuid)
	mu.Lock()
	var finalized bool
	defer func() {
		mu.Unlock()
		if finalized {
			s.cleanupUploadLock(uuid)
		}
	}()

	if err := os.Remove(uploadPath); err != nil {
		if os.IsNotExist(err) {
			s.cleanupUploadLock(uuid)
			return fmt.Errorf("%w: %s", domain.ErrUploadNotFound, uuid)
		}
		return fmt.Errorf("failed to cancel upload: %w", err)
	}
	_ = os.Remove(uploadRepoPath(uploadPath))
	finalized = true

	s.log.Info().
		Str(zerowrap.FieldLayer, "adapter").
		Str(zerowrap.FieldAdapter, "filesystem").
		Str("uuid", uuid).
		Str("name", name).
		Msg("blob upload cancelled")

	return nil
}

// BlobOwnedByRepository reports whether the repository completed an upload
// of the digest. Ownership comes only from that authenticated completion;
// a manifest that merely names a digest is not evidence of ownership.
func (s *BlobStorage) BlobOwnedByRepository(name, digest string) (bool, error) {
	if name == "" || digest == "" {
		return false, nil
	}
	path, err := s.getOwnershipPath(name, digest)
	if err != nil {
		return false, fmt.Errorf("invalid ownership path: %w", err)
	}
	if _, err := os.Stat(path); err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, fmt.Errorf("stat blob ownership: %w", err)
	}
	return true, nil
}

// recordBlobOwnership persists the repository/blob association as a durable
// marker file.
func (s *BlobStorage) recordBlobOwnership(name, digest string) error {
	path, err := s.getOwnershipPath(name, digest)
	if err != nil {
		return fmt.Errorf("invalid ownership path: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0750); err != nil {
		return fmt.Errorf("failed to create ownership directory: %w", err)
	}
	if err := os.WriteFile(path, []byte(name), 0600); err != nil {
		return fmt.Errorf("failed to record blob ownership: %w", err)
	}
	return nil
}

// CleanupStaleUploads removes upload files older than maxAge.
func (s *BlobStorage) CleanupStaleUploads(maxAge time.Duration) (int, int64, error) {
	uploadsDir := filepath.Join(s.rootDir, "uploads")

	entries, err := os.ReadDir(uploadsDir)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, 0, nil
		}
		return 0, 0, fmt.Errorf("failed to read uploads directory: %w", err)
	}

	cutoff := time.Now().Add(-maxAge)
	var removed int
	var bytesReclaimed int64

	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		if strings.HasSuffix(entry.Name(), uploadRepoSuffix) {
			uploadPath := filepath.Join(uploadsDir, strings.TrimSuffix(entry.Name(), uploadRepoSuffix))
			if _, err := os.Stat(uploadPath); os.IsNotExist(err) {
				if err := os.Remove(filepath.Join(uploadsDir, entry.Name())); err != nil && !os.IsNotExist(err) {
					s.log.Warn().Err(err).Str("file", entry.Name()).Msg("failed to remove orphan upload sidecar")
				}
			}
			continue
		}

		info, err := entry.Info()
		if err != nil {
			s.log.Warn().Err(err).Str("file", entry.Name()).Msg("failed to get file info for stale upload")
			continue
		}

		if !info.ModTime().Before(cutoff) {
			continue
		}
		if size, ok := s.removeStaleUpload(uploadsDir, entry.Name(), cutoff); ok {
			removed++
			bytesReclaimed += size
		}
	}

	return removed, bytesReclaimed, nil
}

// removeStaleUpload deletes one upload that is still older than cutoff and
// reports its size. Prune holds the process-wide GC locks here, and an append
// holds the upload lock for as long as its client keeps sending, so a locked
// upload counts as in use and is skipped, never waited for.
func (s *BlobStorage) removeStaleUpload(uploadsDir, name string, cutoff time.Time) (int64, bool) {
	path := filepath.Join(uploadsDir, name)
	mu := s.getUploadLock(name)
	if !mu.TryLock() {
		return 0, false
	}
	defer mu.Unlock()

	info, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			s.cleanupUploadLock(name)
		} else {
			s.log.Warn().Err(err).Str("file", name).Msg("failed to stat stale upload")
		}
		return 0, false
	}
	if !info.ModTime().Before(cutoff) {
		return 0, false
	}
	if err := os.Remove(path); err != nil {
		s.log.Warn().Err(err).Str("file", name).Msg("failed to remove stale upload")
		return 0, false
	}
	_ = os.Remove(uploadRepoPath(path))
	s.cleanupUploadLock(name)

	s.log.Info().
		Str(zerowrap.FieldLayer, "adapter").
		Str(zerowrap.FieldAdapter, "filesystem").
		Str("uuid", name).
		Int64("size", info.Size()).
		Msg("removed stale upload")
	return info.Size(), true
}

// Helper methods for path generation with security validation

func (s *BlobStorage) getBlobPath(digest string) (string, error) {
	// Validate digest to prevent path traversal (defense in depth)
	if err := validation.ValidateDigest(digest); err != nil {
		return "", fmt.Errorf("invalid digest: %w", err)
	}

	// Split digest into directory structure (e.g., sha256:abc123... -> sha256/ab/abc123...)
	parts := strings.SplitN(digest, ":", 2)
	if len(parts) != 2 {
		return "", fmt.Errorf("invalid digest format: missing algorithm separator")
	}

	algorithm := parts[0]
	hashPart := parts[1]

	var path string
	// Create two-level directory structure for better performance
	if len(hashPart) >= 2 {
		path = filepath.Join(s.rootDir, "blobs", algorithm, hashPart[:2], hashPart)
	} else {
		path = filepath.Join(s.rootDir, "blobs", algorithm, hashPart)
	}

	// Verify the path stays within root directory
	if err := validation.ValidatePathWithinRoot(s.rootDir, path); err != nil {
		return "", fmt.Errorf("path validation failed: %w", err)
	}

	return path, nil
}

func (s *BlobStorage) getUploadPath(uuid string) (string, error) {
	// Validate UUID to prevent path traversal
	if err := validation.ValidateUUID(uuid); err != nil {
		return "", fmt.Errorf("invalid UUID: %w", err)
	}

	path := filepath.Join(s.rootDir, "uploads", uuid)

	// Verify the path stays within root directory
	if err := validation.ValidatePathWithinRoot(s.rootDir, path); err != nil {
		return "", fmt.Errorf("path validation failed: %w", err)
	}

	return path, nil
}

// getOwnershipPath returns the durable marker path for a repository/blob
// association. The repository is hashed so its name never becomes a path
// component.
func (s *BlobStorage) getOwnershipPath(name, digest string) (string, error) {
	if err := validation.ValidateRepositoryName(name); err != nil {
		return "", fmt.Errorf("invalid repository name: %w", err)
	}
	if err := validation.ValidateDigest(digest); err != nil {
		return "", fmt.Errorf("invalid digest: %w", err)
	}
	sum := sha256.Sum256([]byte(name))
	parts := strings.SplitN(digest, ":", 2)
	path := filepath.Join(s.rootDir, "ownership", hex.EncodeToString(sum[:]), parts[0], parts[1])
	if err := validation.ValidatePathWithinRoot(s.rootDir, path); err != nil {
		return "", fmt.Errorf("path validation failed: %w", err)
	}
	return path, nil
}

func (s *BlobStorage) getUploadLock(uuid string) *sync.Mutex {
	v, _ := s.uploadLocks.LoadOrStore(uuid, &sync.Mutex{})
	return v.(*sync.Mutex)
}

// tryLockUpload locks one upload, or reports ErrUploadInUse without waiting.
func (s *BlobStorage) tryLockUpload(uuid string) (*sync.Mutex, error) {
	mu := s.getUploadLock(uuid)
	if !mu.TryLock() {
		return nil, fmt.Errorf("%w: %s", domain.ErrUploadInUse, uuid)
	}
	return mu, nil
}

func (s *BlobStorage) cleanupUploadLock(uuid string) {
	s.uploadLocks.Delete(uuid)
}

// verifyUploadDigest computes and verifies the digest of an uploaded file.
func (s *BlobStorage) verifyUploadDigest(uploadPath, expectedDigest string) error {
	parts := strings.SplitN(expectedDigest, ":", 2)
	if len(parts) != 2 {
		return fmt.Errorf("invalid digest format")
	}

	algorithm := parts[0]
	expectedHash := parts[1]

	var hasher hash.Hash
	switch algorithm {
	case "sha256":
		hasher = sha256.New()
	case "sha512":
		hasher = sha512.New()
	default:
		return fmt.Errorf("unsupported hash algorithm: %s", algorithm)
	}

	file, err := os.Open(uploadPath)
	if err != nil {
		return fmt.Errorf("failed to open upload file: %w", err)
	}
	defer file.Close()

	if _, err := io.Copy(hasher, file); err != nil {
		return fmt.Errorf("failed to compute digest: %w", err)
	}

	actualHash := hex.EncodeToString(hasher.Sum(nil))
	if actualHash != expectedHash {
		return fmt.Errorf("digest mismatch: expected %s, got %s", expectedHash, actualHash)
	}

	return nil
}
