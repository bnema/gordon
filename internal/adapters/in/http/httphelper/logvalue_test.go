package httphelper

import (
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestLogValueHelpers(t *testing.T) {
	long := strings.Repeat("a", 1<<20)
	assert.Equal(t, "short", LogValue("short"))
	assert.Len(t, LogValue(long), MaxLoggedValueBytes+len(truncatedMark))
	assert.Len(t, LogMethod(long), MaxLoggedMethodBytes+len(truncatedMark))

	short := errors.New("short")
	assert.Same(t, short, LogError(short))
	assert.NoError(t, LogError(nil))
	assert.Len(t, LogError(errors.New(long)).Error(), MaxLoggedValueBytes+len(truncatedMark))

	list := []string{"a", "b"}
	assert.Equal(t, list, LogValues(list))
	assert.Equal(t, []string{"a", truncatedMark}, LogValues([]string{"a", long}))
	assert.Less(t, len(LogValues(make([]string, 1<<20))), MaxLoggedValueBytes+2)
}
