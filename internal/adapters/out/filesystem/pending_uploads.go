package filesystem

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/bnema/gordon/internal/domain"
)

const (
	// maxPendingUploadsPerRepository and maxPendingUploads bound unfinished
	// uploads, so one push credential cannot fill the disk or its inodes.
	// Clients upload a few layers of one image in parallel.
	maxPendingUploadsPerRepository = 100
	maxPendingUploads              = 1000

	// staleUploadAge is how long an abandoned upload keeps its place.
	staleUploadAge = 24 * time.Hour
	// staleUploadSweepInterval spaces the sweeps that starting uploads trigger.
	staleUploadSweepInterval = time.Hour
)

// admitUpload checks the limits of unfinished uploads. Caller must hold
// pendingMu until the new upload is recorded. Counting reads the directory:
// it is bounded by maxPendingUploads and needs no state across restarts.
func (s *BlobStorage) admitUpload(name string) error {
	if time.Since(s.lastSweep) >= staleUploadSweepInterval {
		s.lastSweep = time.Now()
		if _, _, err := s.CleanupStaleUploads(staleUploadAge); err != nil {
			s.log.Warn().Err(err).Msg("failed to clean up stale uploads")
		}
	}

	uploadsDir := filepath.Join(s.rootDir, "uploads")
	entries, err := os.ReadDir(uploadsDir)
	if err != nil {
		return fmt.Errorf("failed to read uploads directory: %w", err)
	}
	total, repository := 0, 0
	for _, entry := range entries {
		if !strings.HasSuffix(entry.Name(), uploadRepoSuffix) {
			continue
		}
		total++
		owner, err := os.ReadFile(filepath.Join(uploadsDir, entry.Name()))
		if err == nil && string(owner) == name {
			repository++
		}
	}
	if total >= maxPendingUploads || repository >= maxPendingUploadsPerRepository {
		return fmt.Errorf("%w: %d in repository, %d in total", domain.ErrTooManyUploads, repository, total)
	}
	return nil
}
