package registry

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/bnema/gordon/internal/boundaries/out/mocks"
	"github.com/bnema/gordon/internal/domain"
	"github.com/bnema/gordon/pkg/manifest"
)

const childDigest = "sha256:a3ed95caeb02ffe68cdd9fd84406680ae93d633cb16422d00e8a7c22955b46d4"

func putManifest(ctx context.Context, svc *Service, name, reference, contentType, body string) error {
	_, err := svc.PutManifest(ctx, &domain.Manifest{Name: name, Reference: reference, ContentType: contentType, Data: []byte(body)})
	return err
}

// Prune cannot establish what an unknown document references, so one stored
// anywhere would stop garbage collection for every repository.
func TestPutManifest_RefusesDocumentsPruneCannotInterpret(t *testing.T) {
	for _, body := range []string{
		`{}`, `[]`, `{"schemaVersion":2}`, `{"schemaVersion":"2","config":{"digest":"` + childDigest + `"}}`,
		`{"schemaVersion":2,"mediaType":"application/vnd.example.unknown","layers":[]}`,
	} {
		svc := NewService(mocks.NewMockBlobStorage(t), mocks.NewMockManifestStorage(t), nil)
		require.ErrorIs(t, putManifest(testContext(), svc, "team/a", "x", manifest.MediaTypeOCIManifest, body), domain.ErrManifestUnsupported, body)
	}
}

func TestPutManifest_AcceptsEmptyIndex(t *testing.T) {
	manifests := mocks.NewMockManifestStorage(t)
	manifests.EXPECT().PutManifest("team/a", "x", mock.Anything, mock.Anything).Return(nil)
	svc := NewService(mocks.NewMockBlobStorage(t), manifests, nil)
	require.NoError(t, putManifest(testContext(), svc, "team/a", "x", manifest.MediaTypeOCIImageIndex, `{"schemaVersion":2,"manifests":[]}`))
}

// Storage keeps tags under <repository>/manifests and <repository>/tags.json,
// so these names would reach into another repository's metadata.
func TestPutManifest_RefusesNamesUsedByStorage(t *testing.T) {
	body := `{"schemaVersion":2,"manifests":[]}`
	for _, tc := range [][2]string{
		{"team/app/manifests/v2", "x"}, {"team/app/tags.json", "x"}, {"team/app/manifests", "x"},
		{"team/app", "latest.contenttype"},
	} {
		svc := NewService(mocks.NewMockBlobStorage(t), mocks.NewMockManifestStorage(t), nil)
		require.ErrorIs(t, putManifest(testContext(), svc, tc[0], tc[1], manifest.MediaTypeOCIImageIndex, body), domain.ErrManifestNameReserved, "%v", tc)
	}
}

// Validation runs under the registry lock: its cost must follow distinct
// content, not the number of entries a client repeats.
func TestPutManifest_ChecksEachReferenceOnce(t *testing.T) {
	entry := `{"digest":"` + childDigest + `"}`
	repeated := strings.TrimSuffix(strings.Repeat(entry+",", 1000), ",")
	blobs, manifests := mocks.NewMockBlobStorage(t), mocks.NewMockManifestStorage(t)
	manifests.EXPECT().ManifestExists("team/a", childDigest).Return(true, nil).Once()
	manifests.EXPECT().PutManifest("team/a", mock.Anything, mock.Anything, mock.Anything).Return(nil)
	blobs.EXPECT().BlobOwnedByRepository("team/a", childDigest).Return(true, nil).Once()
	blobs.EXPECT().GetBlobPath(childDigest).Return("/blob", nil).Once()
	svc := NewService(blobs, manifests, nil)
	require.NoError(t, putManifest(testContext(), svc, "team/a", "index", manifest.MediaTypeOCIImageIndex, `{"schemaVersion":2,"manifests":[`+repeated+`]}`))
	require.NoError(t, putManifest(testContext(), svc, "team/a", "image", manifest.MediaTypeOCIManifest, `{"schemaVersion":2,"layers":[`+repeated+`]}`))
}

func TestPutManifest_StopsWhenRequestIsCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(testContext())
	cancel()
	svc := NewService(mocks.NewMockBlobStorage(t), mocks.NewMockManifestStorage(t), nil)
	err := putManifest(ctx, svc, "team/a", "x", manifest.MediaTypeOCIImageIndex, `{"schemaVersion":2,"manifests":[{"digest":"`+childDigest+`"}]}`)
	require.ErrorIs(t, err, context.Canceled)
}
