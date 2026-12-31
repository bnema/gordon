package deployment

import (
	"cmp"
	"context"
	"slices"
	"strings"
	"unicode"

	"github.com/bnema/gordon/internal/domain"
	"github.com/bnema/gordon/pkg/loglines"
)

// logTail returns the bounded recent log tail of the failing container.
// The read is bounded by the caller's deadline and by an internal cap so
// a slow or hung log stream cannot stall the operation.
func (s *Service) logTail(ctx context.Context, containerID string) []loglines.Line {
	if containerID == "" || ctx.Err() != nil {
		return nil
	}
	tailCtx, cancel := context.WithTimeout(ctx, failLogTailTimeout)
	defer cancel()
	stream, err := s.deps.Runtime.GetContainerLogs(tailCtx, containerID, failLogTailLines, false)
	if err != nil {
		return nil
	}
	defer func() { _ = stream.Close() }()
	tail := loglines.NewTail(failLogTailLines, failLogTailLines*loglines.MaxLineBytes)
	if err := loglines.DecodeContainer(stream, func(line loglines.Line) bool {
		tail.Add(line)
		return true
	}); err != nil {
		return nil
	}
	return tail.Lines()
}

// redactDiagnostics replaces every value of this service's secrets in the
// given log lines. Secret values are read into memory only. When a secret
// cannot be read, diagnostics are dropped entirely: unredacted application
// output is never persisted. The result is bounded for storage.
func (s *Service) redactDiagnostics(ctx context.Context, app string, p pinnedService, lines []loglines.Line) []string {
	if len(lines) == 0 {
		return nil
	}
	values, ok := s.secretLines(ctx, app, p)
	if !ok {
		return nil
	}
	redacted := make([]string, len(lines))
	for i, line := range lines {
		text := line.Text
		if line.Truncated {
			text = redactCutSecret(text, values)
		}
		// The raw text first: a secret may itself hold control characters.
		redacted[i] = redactValues(printableLine(redactValues(text, values)), values)
	}
	return boundDiagnostics(redacted)
}

// secretLines returns every line of the service's secret values. It reports
// false when a secret cannot be read.
func (s *Service) secretLines(ctx context.Context, app string, p pinnedService) ([]string, bool) {
	if len(p.spec.Secrets) == 0 || s.deps.Secrets == nil {
		return nil, true
	}
	id, err := s.appSecretID(ctx, app)
	if err != nil {
		return nil, false
	}
	values := make([]string, 0, len(p.spec.Secrets))
	for _, name := range p.spec.Secrets {
		path := domain.AppSecretPathForID(id, app, p.spec.Name, name)
		value, err := s.deps.Secrets.GetSecret(ctx, path)
		if err != nil || value == "" {
			return nil, false
		}
		// Logs are matched line by line, so a value holding line breaks (a
		// key, or a trailing newline) is matched as its separate lines.
		for line := range strings.FieldsFuncSeq(value, func(r rune) bool { return r == '\n' || r == '\r' }) {
			if line = strings.TrimSpace(line); line != "" {
				values = append(values, line)
			}
		}
	}
	return values, true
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

// boundDiagnostics makes redacted lines safe to persist: valid UTF-8 without
// control characters, at most maxDiagnosticLineBytes each and
// maxDiagnosticBytes in total, keeping the newest lines.
func boundDiagnostics(lines []string) []string {
	total, first := 0, len(lines)
	for i := len(lines) - 1; i >= 0; i-- {
		line := printableLine(lines[i])
		if len(line) > maxDiagnosticLineBytes {
			line = strings.ToValidUTF8(line[:maxDiagnosticLineBytes], "") + "[truncated]"
		}
		if total += len(line); total > maxDiagnosticBytes {
			break
		}
		lines[i], first = line, i
	}
	return lines[first:]
}

// printableLine removes control characters other than tabs. It runs before
// redaction too: control bytes inside a secret would otherwise hide it.
func printableLine(line string) string {
	return strings.Map(func(r rune) rune {
		if r != '\t' && unicode.IsControl(r) {
			return -1
		}
		return r
	}, strings.ToValidUTF8(line, "\uFFFD"))
}

// redactCutSecret hides the start of a secret left at the end of a line whose
// remainder was discarded, which no longer matches the whole value.
func redactCutSecret(line string, values []string) string {
	cut := 0
	for _, value := range values {
		for n := min(len(value)-1, len(line)); n > cut; n-- {
			if strings.HasSuffix(line, value[:n]) {
				cut = n
			}
		}
	}
	if cut == 0 {
		return line
	}
	return line[:len(line)-cut] + "[redacted]"
}
