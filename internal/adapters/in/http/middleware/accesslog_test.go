package middleware

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"bnema.dev/zerowrap"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bnema/gordon/internal/adapters/in/http/httphelper"
	"github.com/bnema/gordon/internal/adapters/out/httpprober"
	out "github.com/bnema/gordon/internal/boundaries/out"
)

// mockAccessLogWriter records written entries and optionally returns an error.
type mockAccessLogWriter struct {
	entries []out.AccessLogEntry
	err     error
}

func (m *mockAccessLogWriter) Write(entry out.AccessLogEntry) error {
	m.entries = append(m.entries, entry)
	return m.err
}

func TestAccessLogger_EmitsEntryPerRequest(t *testing.T) {
	mock := &mockAccessLogWriter{}
	log := testLogger()

	handler := AccessLogger(mock, false, log, nil)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("hello"))
	}))

	req := httptest.NewRequest(http.MethodGet, "/some/path?foo=bar", nil)
	req.RemoteAddr = "192.168.1.100:12345"
	req.Header.Set("User-Agent", "test-agent")
	req.Header.Set("Referer", "https://example.com")
	req.RequestURI = "/some/path?foo=bar"
	req.Host = "example.com"
	req.Proto = "HTTP/1.1"
	rw := httptest.NewRecorder()

	handler.ServeHTTP(rw, req)

	require.Len(t, mock.entries, 1)
	e := mock.entries[0]
	assert.Equal(t, http.MethodGet, e.Method)
	assert.Equal(t, "/some/path", e.Path)
	assert.Equal(t, "foo=bar", e.Query)
	assert.Equal(t, "example.com", e.Host)
	assert.Equal(t, http.StatusOK, e.Status)
	assert.Equal(t, 5, e.BytesSent)
	assert.Equal(t, "test-agent", e.UserAgent)
	assert.Equal(t, "https://example.com", e.Referer)
	assert.Equal(t, "HTTP/1.1", e.Proto)
	assert.NotEmpty(t, e.RequestID)
	assert.Equal(t, "192.168.1.100", e.ClientIP)
}

func TestAccessLogger_RedactsSensitiveQueryParams(t *testing.T) {
	mock := &mockAccessLogWriter{}
	log := testLogger()

	handler := AccessLogger(mock, false, log, nil)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	server := httptest.NewServer(handler)
	defer server.Close()

	resp, err := http.Get(server.URL + "/oauth/callback?code=secret-code&state=ok&token=secret-token&api_key=top-secret&session_id=session-secret")
	require.NoError(t, err)
	defer func() {
		assert.NoError(t, resp.Body.Close())
	}()
	_, err = io.Copy(io.Discard, resp.Body)
	require.NoError(t, err)

	require.Len(t, mock.entries, 1)
	assert.Equal(t, "code=[REDACTED]&state=ok&token=[REDACTED]&api_key=[REDACTED]&session_id=[REDACTED]", mock.entries[0].Query)
}

func TestAccessLogger_RedactsSensitiveReferers(t *testing.T) {
	tests := []struct {
		name    string
		referer string
		want    string
	}{
		{
			name:    "query params",
			referer: "https://idp.example.com/callback?code=secret-code&state=ok&token=secret-token",
			want:    "https://idp.example.com/callback?code=[REDACTED]&state=ok&token=[REDACTED]",
		},
		{
			name:    "fragment removed",
			referer: "https://idp.example.com/callback?state=ok#access_token=secret-token",
			want:    "https://idp.example.com/callback?state=ok",
		},
		{
			name:    "userinfo removed",
			referer: "https://user:secret-password@idp.example.com/callback?code=secret-code",
			want:    "https://idp.example.com/callback?code=[REDACTED]",
		},
		{
			name:    "malformed query key redacted conservatively",
			referer: "https://idp.example.com/callback?token%ZZ=secret-token&state=ok",
			want:    "https://idp.example.com/callback?token%ZZ=[REDACTED]&state=ok",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mock := &mockAccessLogWriter{}
			log := testLogger()

			handler := AccessLogger(mock, false, log, nil)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusOK)
			}))

			req := httptest.NewRequest(http.MethodGet, "/target", nil)
			req.Header.Set("Referer", tt.referer)
			rw := httptest.NewRecorder()

			handler.ServeHTTP(rw, req)

			require.Len(t, mock.entries, 1)
			assert.Equal(t, tt.want, mock.entries[0].Referer)
			assert.NotContains(t, mock.entries[0].Referer, "secret")
		})
	}
}

func TestAccessLogger_RequestIDReused(t *testing.T) {
	mock := &mockAccessLogWriter{}
	log := testLogger()

	handler := AccessLogger(mock, false, log, nil)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("X-Request-ID", "fixed-id-123")
	rw := httptest.NewRecorder()

	handler.ServeHTTP(rw, req)

	require.Len(t, mock.entries, 1)
	assert.Equal(t, "fixed-id-123", mock.entries[0].RequestID)
}

func TestAccessLogger_ExcludeHealthCheckUA(t *testing.T) {
	mock := &mockAccessLogWriter{}
	log := testLogger()

	handler := AccessLogger(mock, true, log, nil)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	req := httptest.NewRequest(http.MethodGet, "/health", nil)
	req.RemoteAddr = "127.0.0.1:54321"
	req.Header.Set("User-Agent", "Gordon-HealthCheck/1.0")
	rw := httptest.NewRecorder()

	handler.ServeHTTP(rw, req)

	assert.Empty(t, mock.entries, "health-check request should not be logged")
}

// Neither the client-controlled User-Agent nor a loopback peer (a local
// tunnel) may keep public traffic out of the log.
// A tunnel or proxy on loopback carries public clients, which can send the
// health check User-Agent.
func TestAccessLogger_RelayedHealthCheckImitationsAreLogged(t *testing.T) {
	cases := map[string]func(*http.Request){
		"trusted proxy peer": func(r *http.Request) { r.RemoteAddr = "127.0.0.2:54321" },
	}
	for _, header := range []string{"X-Forwarded-For", "Forwarded", "X-Real-IP", "Cf-Connecting-IP", "Via"} {
		cases[header] = func(r *http.Request) { r.Header.Set(header, "") }
	}
	for name, set := range cases {
		t.Run(name, func(t *testing.T) {
			mock := &mockAccessLogWriter{}
			nets := httphelper.ParseTrustedProxies([]string{"127.0.0.2"})
			handler := AccessLogger(mock, true, testLogger(), nets)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				// The decision must not depend on what handlers leave behind.
				r.Header = http.Header{}
				w.WriteHeader(http.StatusOK)
			}))
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			req.RemoteAddr = "127.0.0.1:54321"
			req.Header.Set("User-Agent", "Gordon-HealthCheck/1.0")
			set(req)
			handler.ServeHTTP(httptest.NewRecorder(), req)

			assert.Len(t, mock.entries, 1)
		})
	}
}

func TestAccessLogger_RealProbe(t *testing.T) {
	for name, tc := range map[string]struct {
		exclude bool
		entries int
	}{
		"skipped when the option is on": {true, 0},
		"logged when the option is off": {false, 1},
	} {
		t.Run(name, func(t *testing.T) {
			mock := &mockAccessLogWriter{}
			server := httptest.NewServer(AccessLogger(mock, tc.exclude, testLogger(), nil)(
				http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })))

			status, _, err := httpprober.New().Probe(t.Context(), server.URL)
			server.Close() // waits for the handler to finish writing the entry

			require.NoError(t, err)
			assert.Equal(t, http.StatusNoContent, status)
			assert.Len(t, mock.entries, tc.entries)
		})
	}
}

func TestAccessLogger_ClientsCannotSkipTheirEntry(t *testing.T) {
	for name, set := range map[string]func(*http.Request){
		"spoofed user agent": func(r *http.Request) { r.Header.Set("User-Agent", "Gordon-HealthCheck/x scanner") },
		"local tunnel":       func(r *http.Request) { r.RemoteAddr = "127.0.0.1:54321" },
		"forwarded loopback": func(r *http.Request) {
			r.Header.Set("User-Agent", "Gordon-HealthCheck/x")
			r.Header.Set("X-Forwarded-For", "127.0.0.1")
		},
	} {
		t.Run(name, func(t *testing.T) {
			mock := &mockAccessLogWriter{}
			nets := httphelper.ParseTrustedProxies([]string{"192.0.2.1"})
			handler := AccessLogger(mock, true, testLogger(), nets)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusOK)
			}))
			req := httptest.NewRequest(http.MethodGet, "/wp-login.php", nil)
			set(req)
			handler.ServeHTTP(httptest.NewRecorder(), req)
			assert.Len(t, mock.entries, 1)
		})
	}
}

func TestAccessLogger_NoExcludeWhenDisabled(t *testing.T) {
	mock := &mockAccessLogWriter{}
	log := testLogger()

	handler := AccessLogger(mock, false, log, nil)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	req := httptest.NewRequest(http.MethodGet, "/health", nil)
	req.Header.Set("User-Agent", "Gordon-HealthCheck/1.0")
	rw := httptest.NewRecorder()

	handler.ServeHTTP(rw, req)

	assert.Len(t, mock.entries, 1, "health-check request should be logged when excludeHealthChecks=false")
}

func TestAccessLogger_WriteFailureDoesNotAffectResponse(t *testing.T) {
	mock := &mockAccessLogWriter{err: fmt.Errorf("disk full")}
	log := testLogger()

	handler := AccessLogger(mock, false, log, nil)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	rw := httptest.NewRecorder()

	// Should not panic or change the response.
	handler.ServeHTTP(rw, req)

	assert.Equal(t, http.StatusOK, rw.Code)
	assert.Equal(t, "ok", rw.Body.String())
}

func TestAccessLogger_PanicRecoveryChain_Captures500(t *testing.T) {
	mock := &mockAccessLogWriter{}
	log := testLogger()

	// Chain: AccessLogger (outer) → PanicRecovery → panicking handler
	panicHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		panic("test panic")
	})
	chain := AccessLogger(mock, false, log, nil)(PanicRecovery(log)(panicHandler))

	req := httptest.NewRequest(http.MethodGet, "/crash", nil)
	rw := httptest.NewRecorder()

	chain.ServeHTTP(rw, req)

	// PanicRecovery should have written 500.
	assert.Equal(t, http.StatusInternalServerError, rw.Code)

	// AccessLogger must have captured the 500.
	require.Len(t, mock.entries, 1)
	assert.Equal(t, http.StatusInternalServerError, mock.entries[0].Status)
}

// The reverse proxy aborts the connection by panicking when a client or a
// backend stops mid-response; such requests must still be logged.
func TestLoggersRecordAbortedResponses(t *testing.T) {
	for _, tc := range []struct {
		name  string
		write bool
		value any
		want  int
	}{
		{"abort after a partial response", true, http.ErrAbortHandler, http.StatusOK},
		{"abort before any response", false, http.ErrAbortHandler, statusNoResponse},
		{"other panic", false, "boom", http.StatusInternalServerError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mock := &mockAccessLogWriter{}
			var buf bytes.Buffer
			appLog := zerowrap.New(zerowrap.Config{Level: "info", Format: "json", Output: &buf})
			chain := Chain(AccessLogger(mock, false, appLog, nil), RequestLogger(appLog))(
				http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					if tc.write {
						_, _ = w.Write([]byte("partial"))
					}
					panic(tc.value)
				}))
			require.PanicsWithValue(t, tc.value, func() {
				chain.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/download", nil))
			})
			require.Len(t, mock.entries, 1)
			assert.Equal(t, tc.want, mock.entries[0].Status)
			assert.Contains(t, buf.String(), `"path":"/download"`)
		})
	}
}

func TestLoggersBoundClientFields(t *testing.T) {
	mock := &mockAccessLogWriter{}
	huge := strings.Repeat("a", 100<<10)
	handler := AccessLogger(mock, false, testLogger(), nil)(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	req := httptest.NewRequest(http.MethodGet, "/"+huge+"?q="+huge, nil)
	req.Host = huge
	for _, header := range []string{"User-Agent", "Referer", "X-Request-ID"} {
		req.Header.Set(header, huge)
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	require.Len(t, mock.entries, 1)
	entry := mock.entries[0]
	for _, field := range []string{entry.Host, entry.Path, entry.Query, entry.UserAgent, entry.Referer} {
		assert.LessOrEqual(t, len(field), httphelper.MaxLoggedValueBytes+len("[truncated]"))
	}
	assert.Len(t, entry.RequestID, 32, "an oversized client ID is replaced")
	assert.Equal(t, entry.RequestID, rec.Header().Get("X-Request-ID"))
}
