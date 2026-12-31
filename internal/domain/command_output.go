package domain

import (
	"errors"
	"strings"
	"unicode"
)

// maxCommandOutputBytes bounds the output kept from one failed command.
const maxCommandOutputBytes = 8 << 10

// CommandOutputError is a failed command run for or inside a workload. Its
// message is stable and free of workload output, which is untrusted and may
// hold sensitive data: Output is shown only to callers that may read logs.
type CommandOutputError struct {
	message string
	// Output is the redacted end of the command output.
	Output string
}

// NewCommandOutputError redacts and bounds output.
func NewCommandOutputError(message string, output []byte) *CommandOutputError {
	// Redact before cutting, so that a cut cannot separate a key from its value.
	// Only the end matters, but keep a margin to redact values that cross it.
	if extra := len(output) - 8*maxCommandOutputBytes; extra > 0 {
		output = output[extra:]
		if _, rest, ok := strings.Cut(string(output), "\n"); ok {
			output = []byte(rest)
		} else {
			output = nil
		}
	}
	lines := strings.Split(strings.ToValidUTF8(string(output), "\uFFFD"), "\n")
	for i, line := range lines {
		lines[i] = strings.Map(func(r rune) rune {
			if r != '\t' && unicode.IsControl(r) {
				return -1
			}
			return r
		}, line)
	}
	text := strings.TrimSpace(strings.Join(RedactSecretLines(lines), "\n"))
	if extra := len(text) - maxCommandOutputBytes; extra > 0 {
		text = "[truncated]" + strings.ToValidUTF8(text[extra:], "")
	}
	return &CommandOutputError{message: message, Output: text}
}

func (e *CommandOutputError) Error() string { return e.message }

// CommandOutput returns the command output carried by err, or "".
func CommandOutput(err error) string {
	var outputErr *CommandOutputError
	if errors.As(err, &outputErr) {
		return outputErr.Output
	}
	return ""
}
