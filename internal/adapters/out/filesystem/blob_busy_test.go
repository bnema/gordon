package filesystem

import (
	"io"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bnema/gordon/internal/domain"
)

// An append that waited for another request would stall the PUT that must
// answer 409 while a slow client keeps sending.
func TestBlobStorage_AppendRefusesBusyUpload(t *testing.T) {
	storage, err := NewBlobStorage(t.TempDir(), testLogger())
	require.NoError(t, err)
	id, err := storage.StartBlobUpload("app")
	require.NoError(t, err)

	body, client := io.Pipe()
	slow := make(chan error, 1)
	go func() {
		_, err := storage.AppendBlobChunk("app", id, body, -1, 0)
		slow <- err
	}()
	// Returns once the slow append reads it, so that append holds the upload.
	_, err = client.Write([]byte("a"))
	require.NoError(t, err)

	second := make(chan error, 1)
	go func() {
		_, err := storage.AppendBlobChunk("app", id, strings.NewReader("b"), 1, 0)
		second <- err
	}()
	select {
	case err := <-second:
		assert.ErrorIs(t, err, domain.ErrUploadInUse)
	case <-time.After(2 * time.Second):
		t.Error("append waited for the busy upload")
	}

	require.NoError(t, client.Close())
	require.NoError(t, <-slow)
}
