package registry

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bnema/gordon/internal/adapters/out/filesystem"
	registryusecase "github.com/bnema/gordon/internal/usecase/registry"
	"github.com/bnema/gordon/pkg/manifest"
)

// The pushed Content-Type is served back to every client, so it is normalized
// and must agree with the document.
func TestHandler_PutManifest_ChecksContentType(t *testing.T) {
	const declared = `{"schemaVersion":2,"mediaType":"application/vnd.oci.image.index.v1+json","manifests":[]}`
	const undeclared = `{"schemaVersion":2,"manifests":[]}`
	for _, tc := range []struct {
		name, header, body string
		status             int
		served             string
	}{
		{"exact", manifest.MediaTypeOCIImageIndex, declared, http.StatusCreated, manifest.MediaTypeOCIImageIndex},
		{"parameters and case", "Application/VND.OCI.Image.Index.v1+JSON; charset=utf-8", declared, http.StatusCreated, manifest.MediaTypeOCIImageIndex},
		{"document without mediaType", manifest.MediaTypeOCIImageIndex, undeclared, http.StatusCreated, manifest.MediaTypeOCIImageIndex},
		{"unsupported", "text/html", declared, http.StatusBadRequest, ""},
		{"unsupported for document without mediaType", "application/json", undeclared, http.StatusBadRequest, ""},
		{"conflict", manifest.MediaTypeDockerManifestList, declared, http.StatusBadRequest, ""},
		{"malformed", "a/b/c;;", declared, http.StatusBadRequest, ""},
		{"absent", "", declared, http.StatusBadRequest, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			blobs, err := filesystem.NewBlobStorage(root, testLogger())
			require.NoError(t, err)
			manifests, err := filesystem.NewManifestStorage(root, testLogger())
			require.NoError(t, err)
			handler := NewHandler(registryusecase.NewService(blobs, manifests, nil), testLogger(), 1<<20)

			req := httptest.NewRequest(http.MethodPut, "/v2/app/manifests/v1", strings.NewReader(tc.body))
			if tc.header != "" {
				req.Header.Set("Content-Type", tc.header)
			}
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			require.Equal(t, tc.status, rec.Code, rec.Body.String())

			get := httptest.NewRecorder()
			handler.ServeHTTP(get, httptest.NewRequest(http.MethodGet, "/v2/app/manifests/v1", nil))
			if tc.served == "" {
				assert.Contains(t, rec.Body.String(), "MANIFEST_INVALID")
				assert.Equal(t, http.StatusNotFound, get.Code)
				return
			}
			assert.Equal(t, tc.served, get.Header().Get("Content-Type"))
		})
	}
}
