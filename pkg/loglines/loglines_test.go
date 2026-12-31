package loglines

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/stretchr/testify/require"
)

func frame(stream byte, payload string) []byte {
	header := make([]byte, frameHeaderBytes)
	header[0] = stream
	binary.BigEndian.PutUint32(header[4:], uint32(len(payload)))
	return append(header, payload...)
}

func decode(t *testing.T, r io.Reader) []Line {
	t.Helper()
	var lines []Line
	require.NoError(t, DecodeContainer(r, func(line Line) bool {
		lines = append(lines, line)
		return true
	}))
	return lines
}

func TestReadAllTruncatesOversizedLineAndContinues(t *testing.T) {
	input := "first\n" + strings.Repeat("x", 3*MaxLineBytes) + "\r\nlast"
	var lines []Line
	require.NoError(t, ReadAll(strings.NewReader(input), func(line Line) bool {
		lines = append(lines, line)
		return true
	}))
	require.Len(t, lines, 3)
	require.Equal(t, Line{Text: "first"}, lines[0])
	require.Len(t, lines[1].Text, MaxLineBytes)
	require.True(t, lines[1].Truncated)
	require.Equal(t, Line{Text: "last"}, lines[2])
}

func TestReaderKeepsUnfinishedLineAcrossEOF(t *testing.T) {
	var file bytes.Buffer
	r := NewReader(&file)
	file.WriteString("hel")
	_, err := r.Next()
	require.ErrorIs(t, err, io.EOF)
	file.WriteString("lo\n")
	line, err := r.Next()
	require.NoError(t, err)
	require.Equal(t, "hello", line.Text)
}

func TestDecodeContainer(t *testing.T) {
	const ts = "2026-12-31T08:00:00.123456789Z "
	stream := bytes.Join([][]byte{
		frame(1, ts+"out one\n"),
		frame(1, ts+"part-"),
		frame(2, ts+"err\n"),
		frame(1, ts+"joined\n"),
		frame(1, "\n"),
		frame(1, "a\nb"),
	}, nil)
	want := []Line{{Text: ts + "out one"}, {Text: ts + "err"}, {Text: ts + "part-joined"}, {Text: "a"}, {Text: "b"}}
	require.Equal(t, want, decode(t, bytes.NewReader(stream)))
	require.Equal(t, want, decode(t, iotest.OneByteReader(bytes.NewReader(stream))))

	require.Equal(t, []Line{{Text: "plain"}, {Text: "text"}}, decode(t, strings.NewReader("plain\n\ntext\n")))
	require.Empty(t, decode(t, strings.NewReader("")))
	// A stream cut inside a frame keeps what was read.
	require.Equal(t, []Line{{Text: "cut"}}, decode(t, bytes.NewReader(frame(1, "cut short")[:frameHeaderBytes+3])))
}

func TestDecodeContainerErrors(t *testing.T) {
	ignore := func(Line) bool { return true }
	require.Error(t, DecodeContainer(bytes.NewReader(append(frame(1, "a\n"), "garbage!"...)), ignore))
	boom := errors.New("boom")
	require.ErrorIs(t, DecodeContainer(io.MultiReader(bytes.NewReader(frame(1, "a\n")), iotest.ErrReader(boom)), ignore), boom)
}

// A frame header may announce up to 4 GiB; memory follows the line limit only.
func TestDecodeContainerIgnoresDeclaredSize(t *testing.T) {
	header := frame(1, "")
	binary.BigEndian.PutUint32(header[4:], 1<<32-1)
	lines := decode(t, io.MultiReader(bytes.NewReader(header), strings.NewReader(strings.Repeat("y", 2*MaxLineBytes))))
	require.Len(t, lines, 1)
	require.Len(t, lines[0].Text, MaxLineBytes)
	require.True(t, lines[0].Truncated)
}

func TestTailLimits(t *testing.T) {
	tail := NewTail(3, 10)
	for _, text := range []string{"a", "b", "c", "d"} {
		tail.Add(Line{Text: text})
	}
	require.Equal(t, []string{"b", "c", "d"}, tail.Strings())
	tail.Add(Line{Text: "12345678"})
	require.Equal(t, []string{"c", "d", "12345678"}, tail.Strings())
	tail.Add(Line{Text: "too long to keep"})
	require.Empty(t, tail.Strings())
	require.Zero(t, tail.bytes)
}
