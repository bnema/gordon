package registry

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/bnema/gordon/internal/adapters/out/filesystem"
	inmocks "github.com/bnema/gordon/internal/boundaries/in/mocks"
	"github.com/bnema/gordon/internal/domain"
	registryusecase "github.com/bnema/gordon/internal/usecase/registry"
)

// A busy upload is refused without canceling what the other request sends.
func TestHandler_AppendToBusyUploadConflicts(t *testing.T) {
	const upload = "550e8400-e29b-41d4-a716-446655440000"
	for _, method := range []string{http.MethodPatch, http.MethodPut} {
		svc := inmocks.NewMockRegistryService(t)
		svc.EXPECT().AppendBlobChunk(mock.Anything, "app", upload, mock.Anything, mock.Anything, mock.Anything).Return(0, domain.ErrUploadInUse)
		rec := httptest.NewRecorder()

		NewHandler(svc, testLogger(), 1<<20).ServeHTTP(rec, httptest.NewRequest(method, "/v2/app/blobs/uploads/"+upload, strings.NewReader("a")))

		assert.Equal(t, http.StatusConflict, rec.Code, method)
		assert.Contains(t, rec.Body.String(), "BLOB_UPLOAD_INVALID")
	}
}

// Clients send the next chunk as soon as they have the response, so the upload
// must be free by then.
func TestHandler_SequentialChunksNeverConflict(t *testing.T) {
	root := t.TempDir()
	blobs, err := filesystem.NewBlobStorage(root, testLogger())
	require.NoError(t, err)
	manifests, err := filesystem.NewManifestStorage(root, testLogger())
	require.NoError(t, err)
	server := httptest.NewServer(NewHandler(registryusecase.NewService(blobs, manifests, nil), testLogger(), 1<<20))
	defer server.Close()

	start, err := server.Client().Post(server.URL+"/v2/app/blobs/uploads/", "", nil)
	require.NoError(t, err)
	require.NoError(t, start.Body.Close())
	location := server.URL + start.Header.Get("Location")

	for range 200 {
		req, err := http.NewRequest(http.MethodPatch, location, strings.NewReader("chunk"))
		require.NoError(t, err)
		response, err := server.Client().Do(req)
		require.NoError(t, err)
		require.NoError(t, response.Body.Close())
		require.Equal(t, http.StatusAccepted, response.StatusCode)
	}
}
