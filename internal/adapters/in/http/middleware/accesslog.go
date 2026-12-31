package middleware

import (
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"bnema.dev/zerowrap"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/bnema/gordon/internal/adapters/in/http/httphelper"
	out "github.com/bnema/gordon/internal/boundaries/out"
)

// AccessLogger is a middleware that writes one access-log entry per HTTP request
// to the provided writer. It runs alongside (not instead of) RequestLogger.
//
// When excludeHealthChecks is true, direct loopback requests with the health
// check User-Agent are not logged (see isLocalHealthCheck). Gordon's own prober
// calls app backends directly and does not pass through this middleware.
//
// Write failures are reported as warnings through the application logger and
// never fail the HTTP response.
func AccessLogger(writer out.AccessLogWriter, excludeHealthChecks bool, log zerowrap.Logger, trustedNets []*net.IPNet) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			start := time.Now()

			// Ensure a request ID exists before calling inner handlers so both
			// this middleware and RequestLogger share the same value.
			requestID, r := ensureRequestID(w, r)

			// Wrap the response writer to capture status code and bytes written.
			rw := NewResponseWriter(w)

			// Resolve client IP before calling the inner handler so we see the
			// original remote address before any mutation.
			clientIP := GetClientIP(r, trustedNets)

			// Decide before the inner handler can change the request.
			skip := excludeHealthChecks && isLocalHealthCheck(r, trustedNets)

			// A handler that aborts the connection panics. That request must be
			// logged too, and the panic must continue.
			defer func() {
				panicked := recover()
				if panicked != nil {
					defer panic(panicked)
				}
				if skip {
					return
				}
				writeAccessLog(writer, log, newAccessLogEntry(r, rw, start, clientIP, requestID, rw.loggedStatus(panicked)))
			}()
			next.ServeHTTP(rw, r)
		})
	}
}

// forwardingHeaders are set by proxies and tunnels on the requests they relay.
var forwardingHeaders = []string{"X-Forwarded-For", "Forwarded", "X-Real-Ip", "Cf-Connecting-Ip", "Via"}

// isLocalHealthCheck reports whether a request is a health check made on this
// machine. The User-Agent is client-controlled and a loopback peer can be a
// local tunnel or proxy carrying public traffic, so a request that was relayed,
// or comes from a trusted proxy, never qualifies.
func isLocalHealthCheck(r *http.Request, trustedNets []*net.IPNet) bool {
	if !strings.HasPrefix(r.UserAgent(), out.HealthCheckUserAgentPrefix) ||
		!httphelper.IsLocalhostRequest(r) || httphelper.IsTrustedSource(r, trustedNets) {
		return false
	}
	return !slices.ContainsFunc(forwardingHeaders, func(name string) bool {
		_, present := r.Header[name]
		return present
	})
}

func newAccessLogEntry(r *http.Request, rw *ResponseWriter, start time.Time, clientIP, requestID string, status int) out.AccessLogEntry {
	// One end time for both the duration and the timestamp of the entry.
	end := time.Now()
	return out.AccessLogEntry{
		Time:       end.UTC(),
		ClientIP:   clientIP,
		Method:     httphelper.LogMethod(r.Method),
		Host:       httphelper.LogValue(r.Host),
		Path:       httphelper.LogValue(r.URL.Path),
		Query:      httphelper.LogValue(sanitizeLoggedQuery(r.URL.RawQuery)),
		Status:     status,
		BytesSent:  rw.BytesWritten(),
		DurationMS: float64(end.Sub(start).Microseconds()) / 1000.0,
		UserAgent:  httphelper.LogValue(r.UserAgent()),
		Referer:    httphelper.LogValue(sanitizeLoggedReferer(r.Referer())),
		RequestID:  requestID,
		Proto:      r.Proto,
	}
}

func writeAccessLog(writer out.AccessLogWriter, log zerowrap.Logger, entry out.AccessLogEntry) {
	if err := writer.Write(entry); err != nil {
		log.Warn().
			Str(zerowrap.FieldLayer, "adapter").
			Str(zerowrap.FieldAdapter, "http").
			Str(zerowrap.FieldRequestID, entry.RequestID).
			Str(zerowrap.FieldMethod, entry.Method).
			Str(zerowrap.FieldPath, entry.Path).
			Int(zerowrap.FieldStatus, entry.Status).
			Str(zerowrap.FieldClientIP, entry.ClientIP).
			Err(err).
			Msg("access log write failed")
	}
}

// RedactSpanQuery overwrites the query recorded on the current trace span with
// the redaction used for logs. It must run inside the otelhttp handler, whose
// own filter covers only a few cloud signature parameters.
func RedactSpanQuery(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if span := trace.SpanFromContext(r.Context()); r.URL.RawQuery != "" && span.IsRecording() {
			span.SetAttributes(attribute.String("url.query", sanitizeLoggedQuery(r.URL.RawQuery)))
		}
		next.ServeHTTP(w, r)
	})
}

func sanitizeLoggedReferer(referer string) string {
	if referer == "" {
		return ""
	}

	parsed, err := url.Parse(referer)
	if err != nil {
		return "[INVALID_REFERER]"
	}
	parsed.User = nil
	parsed.RawQuery = sanitizeLoggedQuery(parsed.RawQuery)
	parsed.Fragment = ""
	return parsed.String()
}

func sanitizeLoggedQuery(rawQuery string) string {
	if rawQuery == "" {
		return ""
	}

	parts := strings.Split(rawQuery, "&")
	for i, part := range parts {
		if part == "" {
			continue
		}

		key, _, found := strings.Cut(part, "=")
		decodedKey, err := url.QueryUnescape(key)
		if err != nil {
			if found {
				parts[i] = key + "=[REDACTED]"
			}
			continue
		}

		if !isSensitiveQueryKey(decodedKey) {
			continue
		}

		if found {
			parts[i] = key + "=[REDACTED]"
		} else {
			parts[i] = key
		}
	}

	return strings.Join(parts, "&")
}

func isSensitiveQueryKey(key string) bool {
	switch strings.ToLower(key) {
	case "x-amz-signature", "x-amz-credential", "x-amz-security-token", "x-goog-signature", "x-goog-credential":
		return true
	case "access_token", "api_key", "apikey", "auth", "bearer", "code", "credential", "credentials", "key", "password", "private_key", "refresh_token", "reset", "secret", "session", "session_id", "sig", "signature", "token":
		return true
	default:
		return false
	}
}
