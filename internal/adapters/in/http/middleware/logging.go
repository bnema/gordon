// Package middleware provides HTTP middleware for the adapters layer.
package middleware

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"bnema.dev/zerowrap"
	"go.opentelemetry.io/otel/trace"

	"github.com/bnema/gordon/internal/adapters/dto"
)

// ResponseWriter wraps http.ResponseWriter to capture status code and bytes written.
type ResponseWriter struct {
	http.ResponseWriter
	statusCode int
	bytes      int
	responded  bool
}

// NewResponseWriter creates a new wrapped response writer.
func NewResponseWriter(w http.ResponseWriter) *ResponseWriter {
	return &ResponseWriter{
		ResponseWriter: w,
		statusCode:     http.StatusOK, // Default status code
	}
}

// WriteHeader captures the status code.
func (rw *ResponseWriter) WriteHeader(code int) {
	rw.statusCode = code
	rw.responded = rw.responded || code >= http.StatusOK || code == http.StatusSwitchingProtocols
	rw.ResponseWriter.WriteHeader(code)
}

// Write captures bytes written.
func (rw *ResponseWriter) Write(b []byte) (int, error) {
	rw.responded = true
	n, err := rw.ResponseWriter.Write(b)
	rw.bytes += n
	return n, err
}

// StatusCode returns the captured status code.
func (rw *ResponseWriter) StatusCode() int {
	return rw.statusCode
}

// statusNoResponse is logged when a handler aborted the connection before it
// sent any response. It is never sent to a client.
const statusNoResponse = 499

// loggedStatus returns the status to log for a handler that ended with the
// given panic value, or nil. PanicRecovery answers 500 to any panic other than
// an abort.
func (rw *ResponseWriter) loggedStatus(panicked any) int {
	switch {
	case panicked == nil || rw.responded:
		return rw.statusCode
	case isAbortHandlerPanic(panicked):
		return statusNoResponse
	default:
		return http.StatusInternalServerError
	}
}

// BytesWritten returns the number of bytes written.
func (rw *ResponseWriter) BytesWritten() int {
	return rw.bytes
}

// Flush implements http.Flusher by delegating to the underlying ResponseWriter.
func (rw *ResponseWriter) Flush() {
	if f, ok := rw.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// Unwrap returns the underlying ResponseWriter.
func (rw *ResponseWriter) Unwrap() http.ResponseWriter {
	return rw.ResponseWriter
}

const (
	maxRequestIDBytes   = 128
	maxLoggedFieldBytes = 2 << 10
)

// truncateLogged bounds a client-controlled value: headers may hold up to
// 1 MiB, and one request must not write that much to the logs.
func truncateLogged(value string) string {
	if len(value) <= maxLoggedFieldBytes {
		return value
	}
	return strings.ToValidUTF8(value[:maxLoggedFieldBytes], "") + "[truncated]"
}

func validRequestID(id string) bool {
	if id == "" || len(id) > maxRequestIDBytes {
		return false
	}
	for i := range len(id) {
		if id[i] <= ' ' || id[i] > '~' {
			return false
		}
	}
	return true
}

// ensureRequestID returns the X-Request-ID from the request if it is short
// printable text, or generates a new one. It sets X-Request-ID on both the request and response headers and returns
// the ID along with the (potentially updated) request.
func ensureRequestID(w http.ResponseWriter, r *http.Request) (string, *http.Request) {
	requestID := r.Header.Get("X-Request-ID")
	if !validRequestID(requestID) {
		requestID = generateRequestID()
		r.Header.Set("X-Request-ID", requestID)
	}
	w.Header().Set("X-Request-ID", requestID)
	return requestID, r
}

// RequestLogger is a middleware that logs HTTP requests using zerowrap.
// It also attaches the logger to the request context for downstream handlers.
// The trustedNets parameter controls which proxy headers are trusted for IP extraction.
// Pass nil to only use RemoteAddr (safest default when not behind a trusted proxy).
func RequestLogger(log zerowrap.Logger, trustedNets ...[]*net.IPNet) func(http.Handler) http.Handler {
	var nets []*net.IPNet
	if len(trustedNets) > 0 {
		nets = trustedNets[0]
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			start := time.Now()

			// Generate or reuse X-Request-ID for request tracing
			requestID, r := ensureRequestID(w, r)

			// Wrap the response writer to capture status and bytes
			rw := NewResponseWriter(w)

			// SECURITY: Use trusted-proxy-aware IP extraction to prevent
			// IP spoofing via X-Forwarded-For from untrusted sources.
			clientIP := GetClientIP(r, nets)

			// Attach the logger to the request context for downstream handlers.
			// If an OTel span is active (from otelhttp middleware), inject
			// trace_id and span_id into the logger for log↔trace correlation.
			reqLog := log
			spanCtx := trace.SpanFromContext(r.Context()).SpanContext()
			if spanCtx.HasTraceID() {
				reqLog = reqLog.WithFields(map[string]any{
					"trace_id": spanCtx.TraceID().String(),
					"span_id":  spanCtx.SpanID().String(),
				})
			}
			ctx := zerowrap.WithCtx(r.Context(), reqLog)
			r = r.WithContext(ctx)

			// A handler that aborts the connection panics. That request must be
			// logged too, and the panic must continue.
			defer func() {
				panicked := recover()
				logRequest(reqLog, r, rw, requestID, clientIP, rw.loggedStatus(panicked), time.Since(start))
				if panicked != nil {
					panic(panicked)
				}
			}()
			next.ServeHTTP(rw, r)
		})
	}
}

func logRequest(log zerowrap.Logger, r *http.Request, rw *ResponseWriter, requestID, clientIP string, status int, duration time.Duration) {
	log.Info().
		Str(zerowrap.FieldLayer, "adapter").
		Str(zerowrap.FieldAdapter, "http").
		Str("request_id", requestID).
		Str(zerowrap.FieldMethod, r.Method).
		Str(zerowrap.FieldPath, truncateLogged(r.URL.Path)).
		Str("query", truncateLogged(sanitizeLoggedQuery(r.URL.RawQuery))).
		Str(zerowrap.FieldHost, truncateLogged(r.Host)).
		Str("user_agent", truncateLogged(r.UserAgent())).
		Str("referer", truncateLogged(sanitizeLoggedReferer(r.Referer()))).
		Str(zerowrap.FieldClientIP, clientIP).
		Int(zerowrap.FieldStatus, status).
		Int("bytes", rw.BytesWritten()).
		Dur(zerowrap.FieldDuration, duration).
		Str("proto", r.Proto).
		Msg("HTTP request")
}

// fallbackCounter ensures uniqueness when crypto/rand is unavailable.
var fallbackCounter atomic.Uint64

// generateRequestID creates a random 16-byte hex-encoded request ID.
func generateRequestID() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		// Fallback to timestamp + monotonic counter if RNG is unavailable
		return fmt.Sprintf("%x-%x", time.Now().UnixNano(), fallbackCounter.Add(1))
	}
	return hex.EncodeToString(b)
}

// PanicRecovery middleware recovers from panics and logs them.
func PanicRecovery(log zerowrap.Logger) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer func() {
				if err := recover(); err != nil {
					if isAbortHandlerPanic(err) {
						panic(http.ErrAbortHandler)
					}

					log.Error().
						Str(zerowrap.FieldLayer, "adapter").
						Str(zerowrap.FieldAdapter, "http").
						Interface("panic", err).
						Str(zerowrap.FieldMethod, r.Method).
						Str(zerowrap.FieldPath, truncateLogged(r.URL.Path)).
						Str(zerowrap.FieldHost, truncateLogged(r.Host)).
						Msg("panic recovered")

					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusInternalServerError)
					_ = json.NewEncoder(w).Encode(dto.ErrorResponse{Error: "Internal Server Error"})
				}
			}()

			next.ServeHTTP(w, r)
		})
	}
}

func isAbortHandlerPanic(v any) bool {
	err, ok := v.(error)
	return ok && errors.Is(err, http.ErrAbortHandler)
}

// CORS middleware adds permissive CORS headers.
// NOTE: This is intentionally NOT used on the proxy chain (backends control their own CORS).
// Available for use on specific endpoints (e.g., registry API) where CORS is needed.
func CORS(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization")

		// Handle preflight OPTIONS request
		if r.Method == "OPTIONS" {
			w.WriteHeader(http.StatusOK)
			return
		}

		next.ServeHTTP(w, r)
	})
}

// Chain combines multiple middleware functions.
func Chain(middlewares ...func(http.Handler) http.Handler) func(http.Handler) http.Handler {
	return func(final http.Handler) http.Handler {
		for i := len(middlewares) - 1; i >= 0; i-- {
			final = middlewares[i](final)
		}
		return final
	}
}
