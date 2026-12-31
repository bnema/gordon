package cli

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"unicode"

	"github.com/bnema/gordon/internal/adapters/in/cli/remote"
	"github.com/bnema/gordon/internal/domain"
)

// ansiEscapePattern matches CSI sequences, terminated OSC/DCS/SOS/PM/APC
// strings and two-character escapes.
var ansiEscapePattern = regexp.MustCompile(`\x1b(?:\[[0-?]*[ -/]*[@-~]|[\]PX^_][^\x07\x1b]*(?:\x07|\x1b\\)|[ -/]*[0-Z\\^-~])`)

type renderedDeployFailureError struct {
	message string
	err     error
}

func (e *renderedDeployFailureError) Error() string {
	return e.message
}

func (e *renderedDeployFailureError) Unwrap() error {
	return e.err
}

func formatDeployFailure(err error) error {
	if formatted, ok := structuredDeployFailure(err); ok {
		return formatted
	}

	return fmt.Errorf("failed to deploy: %w", err)
}

func structuredDeployFailure(err error) (error, bool) {
	var deployErr *domain.DeployFailureError
	if errors.As(err, &deployErr) {
		return &renderedDeployFailureError{
			message: renderDeployFailure(deployErr.Summary, deployErr.Cause, deployErr.Hint, deployErr.Logs),
			err:     deployErr,
		}, true
	}

	var httpErr *remote.HTTPError
	if errors.As(err, &httpErr) && (httpErr.Structured || httpErr.Cause != "" || httpErr.Hint != "" || len(httpErr.Logs) > 0) {
		return &renderedDeployFailureError{
			message: renderDeployFailure(httpErr.Body, httpErr.Cause, httpErr.Hint, httpErr.Logs),
			err:     httpErr,
		}, true
	}

	return nil, false
}

func renderDeployFailure(summary, cause, hint string, logs []string) string {
	if summary == "" {
		summary = domain.DefaultDeployFailureSummary
	}

	var b strings.Builder
	if summary == domain.DefaultDeployFailureSummary {
		b.WriteString(summary)
	} else {
		b.WriteString(domain.DefaultDeployFailureSummary)
		b.WriteString(": ")
		b.WriteString(summary)
	}

	if cause != "" {
		b.WriteString("\nCause: ")
		b.WriteString(cause)
	}
	if hint != "" {
		b.WriteString("\nHint: ")
		b.WriteString(hint)
	}
	cleanedLogs := make([]string, 0, len(logs))
	for _, line := range logs {
		if cleanedLine := sanitizeDeployLogLine(line); cleanedLine != "" {
			cleanedLogs = append(cleanedLogs, cleanedLine)
		}
	}
	if len(cleanedLogs) > 0 {
		b.WriteString("\n\nRecent container logs:")
		for _, cleanedLine := range cleanedLogs {
			b.WriteString("\n  ")
			b.WriteString(cleanedLine)
		}
	}

	return b.String()
}

func sanitizeDeployLogLine(line string) string {
	return strings.TrimSpace(sanitizeTerminalLine(line))
}

// sanitizeTerminalLine removes escape sequences and control characters from
// one line of untrusted text, such as workload logs, so it cannot move the
// cursor, rewrite earlier output or change the terminal. Tabs and leading
// spaces are kept.
func sanitizeTerminalLine(line string) string {
	line = ansiEscapePattern.ReplaceAllString(line, "")
	return strings.Map(func(r rune) rune {
		switch {
		case r == '\t':
			return r
		case !unicode.IsPrint(r):
			return -1
		default:
			return r
		}
	}, line)
}
