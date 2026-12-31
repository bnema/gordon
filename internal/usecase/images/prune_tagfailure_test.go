package images

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bnema/gordon/internal/domain"
)

// A tag that could not be deleted still needs its blobs.
func TestPrune_TagDeletionFailureKeepsEveryBlob(t *testing.T) {
	now := time.Now()
	manifests := newFakeManifestStorage()
	manifests.repositories = []string{"app"}
	manifests.tagsByRepo["app"] = []string{"older", "newer", "latest"}
	manifests.deleteErr = errors.New("permission denied")
	blobs := &fakeBlobStorage{blobModTimes: map[string]time.Time{}}
	for i, tag := range manifests.tagsByRepo["app"] {
		config := testDigest(tag + "-config")
		manifests.manifests[manifestRefKey("app", tag)] = mustManifestJSON(t, config)
		manifests.modTimes[manifestRefKey("app", tag)] = now.Add(time.Duration(i-10) * 24 * time.Hour)
		blobs.blobs = append(blobs.blobs, config)
		blobs.blobModTimes[config] = now.Add(-72 * time.Hour)
	}

	svc, _ := newPruneService(t, manifests, blobs, &fakeProtectionStore{}, &fakePruneRuntime{})
	report, err := svc.Prune(context.Background(), domain.ImagePruneOptions{KeepLast: 1, PruneRegistry: true})
	require.NoError(t, err)

	require.NotEmpty(t, report.Plan.Failures)
	assert.Empty(t, blobs.deletedBlobs)
	assert.Zero(t, report.Registry.BlobsRemoved)
	assert.Contains(t, strings.Join(report.Plan.Warnings, "\n"), "no blob was deleted")
}
