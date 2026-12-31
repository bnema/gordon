package deployment

import (
	"bufio"
	"cmp"
	"context"
	"io"
	"slices"
	"strings"

	"github.com/bnema/gordon/internal/domain"
)

// logTail returns the bounded recent log tail of the failing container.
// The read is bounded by the caller's deadline and by an internal cap so
// a slow or hung log stream cannot stall the operation.
func (s *Service) logTail(ctx context.Context, containerID string) []string {
	if containerID == "" || ctx.Err() != nil {
		return nil
	}
	tailCtx, cancel := context.WithTimeout(ctx, failLogTailTimeout)
	defer cancel()
	stream, err := s.deps.Runtime.GetContainerLogs(tailCtx, containerID, false)
	if err != nil {
		return nil
	}
	defer func() { _ = stream.Close() }()
	lines, err := tailLines(stream, failLogTailLines)
	if err != nil {
		return nil
	}
	return lines
}

// redactDiagnostics replaces every value of this service's secrets in the
// given log lines. Secret values are read into memory only. When a secret
// cannot be read, diagnostics are dropped entirely: unredacted application
// output is never persisted.
func (s *Service) redactDiagnostics(ctx context.Context, app string, p pinnedService, lines []string) []string {
	if len(lines) == 0 {
		return nil
	}
	if len(p.spec.Secrets) == 0 || s.deps.Secrets == nil {
		return lines
	}
	id, err := s.appSecretID(ctx, app)
	if err != nil {
		return nil
	}
	values := make([]string, 0, len(p.spec.Secrets))
	for _, name := range p.spec.Secrets {
		path := domain.AppSecretPathForID(id, app, p.spec.Name, name)
		value, err := s.deps.Secrets.GetSecret(ctx, path)
		if err != nil || value == "" {
			return nil
		}
		// Logs are matched line by line, so a value holding line breaks (a
		// key, or a trailing newline) is matched as its separate lines.
		for line := range strings.FieldsFuncSeq(value, func(r rune) bool { return r == '\n' || r == '\r' }) {
			if line = strings.TrimSpace(line); line != "" {
				values = append(values, line)
			}
		}
	}
	redacted := make([]string, len(lines))
	for i, line := range lines {
		redacted[i] = redactValues(line, values)
	}
	return redacted
}

// redactValues replaces every occurrence of values in line. All matches are
// located in the original line and overlapping ones are merged: replacing one
// value after another would leave the rest of a secret that contains another.
func redactValues(line string, values []string) string {
	type span struct{ start, end int }
	var spans []span
	for _, value := range values {
		for from := 0; ; {
			at := strings.Index(line[from:], value)
			if at < 0 {
				break
			}
			spans = append(spans, span{from + at, from + at + len(value)})
			from += at + 1
		}
	}
	slices.SortFunc(spans, func(a, b span) int { return cmp.Compare(a.start, b.start) })
	var b strings.Builder
	done := 0
	for i := 0; i < len(spans); {
		end := spans[i].end
		next := i + 1
		for ; next < len(spans) && spans[next].start <= end; next++ {
			end = max(end, spans[next].end)
		}
		b.WriteString(line[done:spans[i].start])
		b.WriteString("[redacted]")
		done, i = end, next
	}
	b.WriteString(line[done:])
	return b.String()
}

// tailLines keeps the last N lines; logs are untrusted app output.
func tailLines(r io.Reader, n int) ([]string, error) {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 64*1024), 1024*1024)
	var lines []string
	for scanner.Scan() {
		lines = append(lines, scanner.Text())
		if len(lines) > n {
			lines = lines[len(lines)-n:]
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return lines, nil
}
