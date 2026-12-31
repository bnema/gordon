package deployment

import (
	"bytes"
	"encoding/binary"
	"io"
	"testing"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	outmocks "github.com/bnema/gordon/internal/boundaries/out/mocks"
)

func TestLogTailEndsWithEngineError(t *testing.T) {
	var stream []byte
	for _, frame := range []struct {
		kind    byte
		payload string
	}{{1, "starting\n"}, {2, "partial"}, {3, "log driver\x1b failed"}} {
		header := make([]byte, 8)
		header[0] = frame.kind
		binary.BigEndian.PutUint32(header[4:], uint32(len(frame.payload)))
		stream = append(append(stream, header...), frame.payload...)
	}
	runtime := outmocks.NewMockContainerRuntime(t)
	runtime.EXPECT().GetContainerLogs(mock.Anything, "c1", failLogTailLines, false).
		Return(io.NopCloser(bytes.NewReader(stream)), nil)
	s := &Service{deps: Deps{Runtime: runtime}}

	got := s.redactDiagnostics(t.Context(), "app", pinnedService{}, s.logTail(t.Context(), "c1"))

	require.Equal(t, []string{"starting", "partial", "container engine log error: log driver failed"}, got)
}
