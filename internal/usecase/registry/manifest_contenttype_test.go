package registry

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/bnema/gordon/pkg/manifest"
)

// A document without mediaType is served as the header says, so the header must
// be of the class the document's shape shows.
func TestContentTypeMatches_UndeclaredDocumentKeepsItsClass(t *testing.T) {
	const image = `{"schemaVersion":2,"config":{"digest":"sha256:config"}}`
	const index = `{"schemaVersion":2,"manifests":[{"digest":"sha256:child"}]}`
	const emptyIndex = `{"schemaVersion":2,"manifests":[]}`
	for _, tc := range []struct {
		body, contentType string
		want              bool
	}{
		{image, manifest.MediaTypeOCIManifest, true},
		{image, manifest.MediaTypeDockerManifest, true},
		{image, manifest.MediaTypeOCIImageIndex, false},
		{image, manifest.MediaTypeDockerManifestList, false},
		{index, manifest.MediaTypeOCIImageIndex, true},
		{index, manifest.MediaTypeDockerManifestList, true},
		{index, manifest.MediaTypeOCIManifest, false},
		{index, manifest.MediaTypeDockerManifest, false},
		{emptyIndex, manifest.MediaTypeOCIImageIndex, true},
		{emptyIndex, manifest.MediaTypeOCIManifest, false},
		{image, "application/json", false},
	} {
		refs, err := manifest.ParseReferences([]byte(tc.body))
		assert.NoError(t, err)
		assert.Equal(t, tc.want, contentTypeMatches(tc.contentType, refs), "%s as %s", tc.body, tc.contentType)
	}
}
