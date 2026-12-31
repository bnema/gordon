package domain

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCommandOutputError(t *testing.T) {
	output := strings.Repeat("filler line\n", 100_000) + "PGPASSWORD=hunter2\n\x1b[31mlast\x00\n"
	err := fmt.Errorf("wrapped: %w", NewCommandOutputError("pg_dump failed with exit code 1", []byte(output)))
	require.Equal(t, "wrapped: pg_dump failed with exit code 1", err.Error())
	got := CommandOutput(err)
	require.LessOrEqual(t, len(got), maxCommandOutputBytes+len("[truncated]"))
	require.True(t, strings.HasSuffix(got, "PGPASSWORD=[REDACTED]\n[31mlast"), got)

	oneLine := NewCommandOutputError("x", []byte("TOKEN="+strings.Repeat("s", 1<<20)))
	require.Empty(t, oneLine.Output, "a line whose start was cut cannot be redacted")
	require.Empty(t, CommandOutput(fmt.Errorf("plain")))
}
