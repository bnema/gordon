package images

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bnema/gordon/internal/domain"
)

// A tag file that the tags index lacks still needs its blobs.
func TestPrune_TagFileMissingFromIndexKeepsBlobs(t *testing.T) {
	for name, tc := range map[string]struct {
		tagFiles []string
		filesErr error
		gap      bool
	}{
		"unindexed tag":        {tagFiles: []string{"latest", "lost"}, gap: true},
		"unreadable tag files": {filesErr: errors.New("denied"), gap: true},
		"indexed tags only":    {tagFiles: []string{"latest"}},
	} {
		t.Run(name, func(t *testing.T) {
			now := time.Now()
			config, orphan := testDigest("config"), testDigest("orphan")
			manifests := newFakeManifestStorage()
			manifests.repositories = []string{"app"}
			manifests.tagsByRepo["app"] = []string{"latest"}
			manifests.tagFiles = map[string][]string{"app": tc.tagFiles}
			manifests.tagFilesErr = tc.filesErr
			manifests.manifests[manifestRefKey("app", "latest")] = mustManifestJSON(t, config)
			manifests.modTimes[manifestRefKey("app", "latest")] = now.Add(-72 * time.Hour)
			blobs := &fakeBlobStorage{
				blobs:        []string{config, orphan},
				blobModTimes: map[string]time.Time{config: now.Add(-72 * time.Hour), orphan: now.Add(-72 * time.Hour)},
			}

			svc, _ := newPruneService(t, manifests, blobs, &fakeProtectionStore{}, &fakePruneRuntime{})
			report, err := svc.Prune(context.Background(), domain.ImagePruneOptions{KeepLast: 3, PruneRegistry: true})
			require.NoError(t, err)

			if tc.gap {
				assert.Empty(t, blobs.deletedBlobs)
				assert.NotEmpty(t, report.Plan.Gaps)
				return
			}
			assert.Equal(t, []string{orphan}, blobs.deletedBlobs)
			assert.Empty(t, report.Plan.Gaps)
		})
	}
}
