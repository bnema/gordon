package images

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bnema/gordon/internal/domain"
)

// A manifest prune cannot interpret makes the shared blobs unknown, but tag
// retention of other repositories does not depend on it.
func TestPrune_UnsupportedManifestOnlyAffectsItsRepository(t *testing.T) {
	now := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	manifests := newFakeManifestStorage()
	manifests.repositories = []string{"team/a", "team/b"}
	manifests.tagsByRepo["team/a"] = []string{"bad", "v1", "v2"}
	manifests.tagsByRepo["team/b"] = []string{"v1", "v2"}
	for repo, tags := range manifests.tagsByRepo {
		for i, tag := range tags {
			manifests.manifests[manifestRefKey(repo, tag)] = mustManifestJSON(t, testDigest(repo+tag))
			manifests.modTimes[manifestRefKey(repo, tag)] = now.Add(time.Duration(i) * time.Hour)
		}
	}
	manifests.manifests[manifestRefKey("team/a", "bad")] = []byte(`{}`)
	orphan := testDigest("orphan")
	blobs := &fakeBlobStorage{blobs: []string{orphan}, blobModTimes: map[string]time.Time{orphan: now.Add(-72 * time.Hour)}}

	svc, _ := newPruneService(t, manifests, blobs, &fakeProtectionStore{}, &fakePruneRuntime{})
	report, err := svc.Prune(context.Background(), domain.ImagePruneOptions{KeepLast: 1, PruneRegistry: true})
	require.NoError(t, err)
	assert.Equal(t, []manifestRef{{name: "team/b", reference: "v1"}}, manifests.deletedManifests)
	assert.Empty(t, blobs.deletedBlobs)
	assert.NotEmpty(t, report.Plan.Gaps)
}

// The walk runs under process-wide locks, so a child shared by many indexes
// is read once.
func TestPrune_ReadsSharedChildOnce(t *testing.T) {
	now := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	manifests := newFakeManifestStorage()
	manifests.repositories = []string{"app"}
	child := mustManifestJSON(t, testDigest("cfg"))
	childDigest := manifestBodyDigest(child)
	manifests.manifests[manifestRefKey("app", childDigest)] = child
	for i := range 20 {
		tag := fmt.Sprintf("v%02d", i)
		manifests.tagsByRepo["app"] = append(manifests.tagsByRepo["app"], tag)
		manifests.manifests[manifestRefKey("app", tag)] = fmt.Appendf(nil,
			`{"schemaVersion":2,"annotations":{"n":"%d"},"manifests":[{"digest":"%s"}]}`, i, childDigest)
		manifests.modTimes[manifestRefKey("app", tag)] = now
	}
	svc, _ := newPruneService(t, manifests, &fakeBlobStorage{}, &fakeProtectionStore{}, &fakePruneRuntime{})
	_, err := svc.Prune(context.Background(), domain.ImagePruneOptions{KeepLast: 50, PruneRegistry: true, DryRun: true})
	require.NoError(t, err)
	assert.Equal(t, 1, manifests.reads[manifestRefKey("app", childDigest)])
}
