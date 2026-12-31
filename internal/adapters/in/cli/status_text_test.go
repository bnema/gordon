package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bnema/gordon/internal/adapters/dto"
)

// A successful response can quote the server too: none of its free texts may
// write to the terminal.
func TestRenderersRemoveControlCharactersFromRemoteTexts(t *testing.T) {
	const hostile = "bad\x1b[2J\u202etext"
	step := dto.AppStepDTO{ID: "s", State: "pending"}
	withDetail, withError, withDiagnostic := step, step, step
	withDetail.Detail, withError.Error, withDiagnostic.Diagnostics = hostile, hostile, []string{hostile}
	tests := map[string]func(out io.Writer) error{
		"step detail":     func(out io.Writer) error { return renderDeploySteps(out, []dto.AppStepDTO{withDetail}) },
		"step error":      func(out io.Writer) error { return renderDeploySteps(out, []dto.AppStepDTO{withError}) },
		"step diagnostic": func(out io.Writer) error { return renderDeploySteps(out, []dto.AppStepDTO{withDiagnostic}) },
		"progress detail": func(out io.Writer) error {
			return renderOperationProgress(out, &dto.AppDeployResponse{Steps: []dto.AppStepDTO{withDetail}})
		},
		"progress error": func(out io.Writer) error {
			return renderOperationProgress(out, &dto.AppDeployResponse{Steps: []dto.AppStepDTO{withError}})
		},
		"polling error": func(out io.Writer) error {
			transient := 0
			return handlePollError(t.Context(), out, "app", "key", errors.New(hostile), &transient)
		},
		"service error": func(out io.Writer) error {
			return renderDeployServices(out, &dto.AppDeployResponse{Services: map[string]dto.AppServiceResultDTO{"web": {Error: hostile}}})
		},
		"cleanup warning": func(out io.Writer) error {
			return renderDeployServices(out, &dto.AppDeployResponse{CleanupWarnings: []dto.AppCleanupWarningDTO{{Detail: hostile}}})
		},
		"apply intent": func(out io.Writer) error {
			return renderAppApply(out, &dto.AppApplyResponse{Pending: true, Intent: hostile}, false)
		},
		"revert principal": func(out io.Writer) error {
			return renderSetImageRevertWarning(out, []dto.AppSetImageRevertDTO{{Principal: hostile}})
		},
		"TLS reason": func(out io.Writer) error {
			return renderTLSStatusText(out, &dto.TLSStatusResponse{SelectionReason: hostile})
		},
		"TLS certificate error": func(out io.Writer) error {
			return renderTLSStatusText(out, &dto.TLSStatusResponse{Certificates: []dto.TLSCertificateEntry{{LastError: hostile}}})
		},
		"TLS route error": func(out io.Writer) error {
			return renderTLSStatusText(out, &dto.TLSStatusResponse{Routes: []dto.TLSRouteCoverage{{Error: hostile}}})
		},
		"TLS errors": func(out io.Writer) error {
			return renderTLSStatusText(out, &dto.TLSStatusResponse{Errors: []string{hostile}})
		},
		"traffic reload error": func(out io.Writer) error {
			return renderTrafficStatus(out, &dto.TrafficStatusResponse{LastReloadError: hostile}, false)
		},
		"prune failure": func(out io.Writer) error {
			return cliRenderPruneSummary(out, dto.PruneSummary{Failures: []dto.PruneFailure{{Error: hostile}}})
		},
		"prune gap": func(out io.Writer) error {
			return cliRenderPruneSummary(out, dto.PruneSummary{Gaps: []dto.PruneGap{{Detail: hostile}}})
		},
		"prune warning": func(out io.Writer) error {
			return cliRenderPruneSummary(out, dto.PruneSummary{Warnings: []string{hostile}})
		},
		"restart required": func(out io.Writer) error {
			isolateRemoteEnv(t)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				assert.NoError(t, json.NewEncoder(w).Encode(dto.ReloadResponse{RestartRequired: []string{hostile}}))
			}))
			t.Cleanup(server.Close)
			root := NewRootCmd()
			root.SetOut(out)
			root.SetArgs([]string{"daemon", "reload", "--remote", server.URL})
			return root.Execute()
		},
		"CA common name": func(out io.Writer) error { return runCAInfo(out, &caDetails{rootCN: hostile}, false) },
	}
	for name, render := range tests {
		t.Run(name, func(t *testing.T) {
			var out bytes.Buffer
			require.NoError(t, render(&out))
			assert.Contains(t, out.String(), "badtext")
			assert.NotContains(t, out.String(), "\x1b[2J")
			assert.NotContains(t, out.String(), "\u202e")
		})
	}
}
