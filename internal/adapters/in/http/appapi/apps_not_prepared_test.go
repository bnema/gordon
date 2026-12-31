package appapi

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/bnema/gordon/internal/domain"
)

func TestWriteErrorAppsNotPrepared(t *testing.T) {
	rec := httptest.NewRecorder()
	WriteError(rec, fmt.Errorf("deployment: %w", domain.ErrAppsNotPrepared))

	assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
	assert.Equal(t, "15", rec.Header().Get("Retry-After"))
	assert.Contains(t, rec.Body.String(), `"apps-not-ready"`)
}
