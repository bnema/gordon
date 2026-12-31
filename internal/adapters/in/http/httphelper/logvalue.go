package httphelper

import (
	"errors"
	"strings"
)

// Headers may hold up to 1 MiB per request: every client-controlled value
// goes through one of these helpers before it is written to a log. Short
// values are returned unchanged, without allocating. They are for logging
// only, never for routing or other decisions.
const (
	// MaxLoggedValueBytes bounds one logged value, and a logged list.
	MaxLoggedValueBytes = 2 << 10
	// MaxLoggedMethodBytes bounds a logged method: Go accepts any token.
	MaxLoggedMethodBytes = 32

	truncatedMark = "[truncated]"
)

// LogValue bounds a client-controlled value.
func LogValue(value string) string {
	return truncate(value, MaxLoggedValueBytes)
}

// LogMethod bounds a request method.
func LogMethod(method string) string {
	return truncate(method, MaxLoggedMethodBytes)
}

// LogError bounds the text of an error that may quote client values.
func LogError(err error) error {
	if err == nil {
		return nil
	}
	text := err.Error()
	if len(text) <= MaxLoggedValueBytes {
		return err
	}
	return errors.New(LogValue(text))
}

// LogValues bounds a list of client-controlled values as a whole.
func LogValues(values []string) []string {
	size := 0
	for i, value := range values {
		// The separator counts too, or empty values would be free.
		size += len(value) + 1
		if size > MaxLoggedValueBytes {
			return append(append([]string{}, values[:i]...), truncatedMark)
		}
	}
	return values
}

func truncate(value string, limit int) string {
	if len(value) <= limit {
		return value
	}
	return strings.ToValidUTF8(value[:limit], "") + truncatedMark
}
