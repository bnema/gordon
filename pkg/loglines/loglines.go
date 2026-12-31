// Package loglines reads untrusted log output in bounded memory.
package loglines

import (
	"bufio"
	"encoding/binary"
	"errors"
	"io"
	"strings"
	"time"
	"unicode"
)

// MaxLineBytes bounds one line; the rest of a longer line is discarded.
const MaxLineBytes = 64 << 10

// Line is one log line without its line break. Truncated reports that the end
// of the line was discarded.
type Line struct {
	Text      string
	Truncated bool
}

// partial accumulates one line up to MaxLineBytes.
type partial struct {
	buf       []byte
	truncated bool
}

// EngineError is an error of the container engine or its log driver, which the
// engine reports inside the log stream.
type EngineError struct {
	// Message is printable and at most MaxLineBytes of the engine's input.
	Message string
	// Truncated reports that the end of the message was discarded.
	Truncated bool
}

func (e *EngineError) Error() string { return "container engine log error: " + e.Message }

// Printable returns line as valid UTF-8 without control characters other than
// tabs, so that it can be logged or stored.
func Printable(line string) string {
	return strings.Map(func(r rune) rune {
		if r != '\t' && unicode.IsControl(r) {
			return -1
		}
		return r
	}, strings.ToValidUTF8(line, "\uFFFD"))
}

func (p *partial) add(chunk []byte) {
	if room := MaxLineBytes - len(p.buf); len(chunk) > room {
		chunk = chunk[:room]
		p.truncated = true
	}
	p.buf = append(p.buf, chunk...)
}

func (p *partial) empty() bool { return len(p.buf) == 0 }

func (p *partial) take() Line {
	line := Line{Text: strings.TrimRight(string(p.buf), "\r\n"), Truncated: p.truncated}
	p.buf, p.truncated = p.buf[:0], false
	return line
}

// Reader splits a plain stream into lines.
type Reader struct {
	r       *bufio.Reader
	pending partial
}

// NewReader returns a Reader for r.
func NewReader(r io.Reader) *Reader { return &Reader{r: bufio.NewReader(r)} }

// Next returns the next complete line. After an error the start of an
// unfinished line is kept, so a caller following a growing file may call Next
// again after io.EOF.
func (r *Reader) Next() (Line, error) {
	for {
		chunk, err := r.r.ReadSlice('\n')
		complete := err == nil
		if complete {
			chunk = chunk[:len(chunk)-1]
		}
		r.pending.add(chunk)
		if complete {
			return r.pending.take(), nil
		}
		if !errors.Is(err, bufio.ErrBufferFull) {
			return Line{}, err
		}
	}
}

// Rest returns the unfinished last line, if any.
func (r *Reader) Rest() (Line, bool) {
	if r.pending.empty() {
		return Line{}, false
	}
	return r.pending.take(), true
}

// ReadAll calls emit for each line of r, including an unfinished last one,
// until the stream ends or emit returns false.
func ReadAll(r io.Reader, emit func(Line) bool) error {
	lines := NewReader(r)
	for {
		line, err := lines.Next()
		if err == nil {
			if !emit(line) {
				return nil
			}
			continue
		}
		if rest, ok := lines.Rest(); ok && !emit(rest) {
			return nil
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		return err
	}
}

const (
	frameHeaderBytes = 8
	// engineErrorStream is the frame type of an engine error, after stdin,
	// stdout and stderr.
	engineErrorStream = 3
)

// DecodeContainer calls emit for each non-empty line of a container log
// stream, until the stream ends or emit returns false. It removes the 8-byte
// frame headers container engines add (stream type, three zero bytes, size)
// and joins a long line the engine stored as several timestamped frames.
// A stream without frames is read as plain lines. An engine error frame ends
// the stream with an *EngineError, after the lines read before it were emitted.
func DecodeContainer(r io.Reader, emit func(Line) bool) error {
	br := bufio.NewReader(r)
	header, err := br.Peek(frameHeaderBytes)
	if len(header) < frameHeaderBytes || !isFrameHeader(header) {
		if err != nil && !errors.Is(err, io.EOF) {
			return err
		}
		return ReadAll(br, func(line Line) bool { return line.Text == "" || emit(line) })
	}

	return decodeFrames(br, emit)
}

// decodeFrames is DecodeContainer for a framed stream.
func decodeFrames(br *bufio.Reader, emit func(Line) bool) error {
	var pending [engineErrorStream]partial // indexed by stream type
	flush := func() bool {
		for i := range pending {
			if !pending[i].empty() && !emit(pending[i].take()) {
				return false
			}
		}
		return true
	}
	for {
		var header [frameHeaderBytes]byte
		if _, err := io.ReadFull(br, header[:]); err != nil {
			return endOfFrames(err, flush)
		}
		if !isFrameHeader(header[:]) {
			flush()
			return errors.New("malformed container log frame")
		}
		frame := io.LimitReader(br, int64(binary.BigEndian.Uint32(header[4:])))
		if header[0] == engineErrorStream {
			engineErr := readEngineError(frame)
			if !flush() {
				return nil
			}
			return engineErr
		}
		more, err := readFrame(frame, &pending[header[0]], emit)
		if err != nil {
			return endOfFrames(err, flush)
		}
		if !more {
			return nil
		}
	}
}

func isFrameHeader(h []byte) bool {
	return h[0] <= engineErrorStream && h[1] == 0 && h[2] == 0 && h[3] == 0
}

// endOfFrames emits what is left. A stream cut in the middle of a frame is a
// normal end: the container or the connection stopped while it was read.
func endOfFrames(err error, flush func() bool) error {
	flush()
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return nil
	}
	return err
}

// readEngineError reads the message of an engine error frame and skips what
// exceeds the line limit. A cut or failing stream keeps the part that was read:
// the engine error says more than the read error.
func readEngineError(frame io.Reader) *EngineError {
	message, _ := io.ReadAll(io.LimitReader(frame, MaxLineBytes))
	skipped, _ := io.Copy(io.Discard, frame)
	text := strings.ReplaceAll(strings.TrimRight(string(message), "\r\n"), "\n", " ")
	return &EngineError{Message: Printable(text), Truncated: skipped > 0}
}

// readFrame adds one frame to the pending line of its stream.
func readFrame(frame io.Reader, pending *partial, emit func(Line) bool) (bool, error) {
	br := bufio.NewReader(frame)
	if !pending.empty() {
		skipTimestamp(br)
	}
	for {
		chunk, err := br.ReadSlice('\n')
		complete := err == nil
		if complete {
			chunk = chunk[:len(chunk)-1]
		}
		pending.add(chunk)
		if complete {
			if line := pending.take(); line.Text != "" && !emit(line) {
				return false, nil
			}
			continue
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if errors.Is(err, io.EOF) {
			return true, nil
		}
		return false, err
	}
}

// skipTimestamp drops the timestamp the engine repeats on each part of a line.
func skipTimestamp(br *bufio.Reader) {
	prefix, _ := br.Peek(len(time.RFC3339Nano) + 1)
	stamp, _, ok := strings.Cut(string(prefix), " ")
	if !ok {
		return
	}
	if _, err := time.Parse(time.RFC3339Nano, stamp); err == nil {
		_, _ = br.Discard(len(stamp) + 1)
	}
}

// Tail keeps the last lines added to it, within a line and a byte limit.
type Tail struct {
	maxLines, maxBytes int
	lines              []Line
	bytes              int
}

// NewTail returns a Tail keeping at most maxLines lines and maxBytes bytes.
func NewTail(maxLines, maxBytes int) *Tail {
	return &Tail{maxLines: maxLines, maxBytes: maxBytes}
}

// Add appends a line and drops the oldest ones beyond the limits.
func (t *Tail) Add(line Line) {
	t.lines = append(t.lines, line)
	t.bytes += len(line.Text)
	drop := 0
	for drop < len(t.lines) && (len(t.lines)-drop > t.maxLines || t.bytes > t.maxBytes) {
		t.bytes -= len(t.lines[drop].Text)
		t.lines[drop] = Line{}
		drop++
	}
	t.lines = t.lines[drop:]
}

// Lines returns the kept lines, oldest first.
func (t *Tail) Lines() []Line { return t.lines }

// Strings returns the text of the kept lines, oldest first.
func (t *Tail) Strings() []string {
	out := make([]string, len(t.lines))
	for i, line := range t.lines {
		out[i] = line.Text
	}
	return out
}
