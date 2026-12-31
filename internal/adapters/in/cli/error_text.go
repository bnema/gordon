package cli

import (
	"strings"

	"github.com/spf13/cobra"
)

// terminalError shows an error without terminal control text. An error message
// can quote a remote server, which must not write to the operator's terminal.
// Gordon styles no returned error: a style belongs around sanitizeErrorText.
type terminalError struct{ err error }

func (e *terminalError) Error() string { return sanitizeErrorText(e.err.Error()) }

// Unwrap keeps the original error for decisions.
func (e *terminalError) Unwrap() error { return e.err }

// sanitizeErrorText applies sanitizeTerminalLine to each line of text.
func sanitizeErrorText(text string) string {
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		lines[i] = sanitizeTerminalLine(line)
	}
	return strings.Join(lines, "\n")
}

// sanitizeCommandErrors makes every error returned by cmd and its subcommands
// safe to print. Cobra prints errors itself, so they are wrapped where they
// leave the commands.
func sanitizeCommandErrors(cmd *cobra.Command) {
	for _, run := range []*func(*cobra.Command, []string) error{&cmd.PersistentPreRunE, &cmd.PreRunE, &cmd.RunE} {
		inner := *run
		if inner == nil {
			continue
		}
		*run = func(c *cobra.Command, args []string) error {
			if err := inner(c, args); err != nil {
				return &terminalError{err: err}
			}
			return nil
		}
	}
	for _, sub := range cmd.Commands() {
		sanitizeCommandErrors(sub)
	}
}
