package appmanifest

import (
	"fmt"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/bnema/gordon/internal/domain"
)

// Refusing a small manifest must not cost memory out of proportion to its size.
func TestParseUnknownFieldsCostLittleMemory(t *testing.T) {
	const fields = 3000
	keys := make([]string, fields)
	for i := range keys {
		keys[i] = fmt.Sprintf("k%d=1", i)
	}
	for name, manifest := range map[string]string{
		"one line":         "x = {" + strings.Join(keys, ",") + "}",
		"one key per line": strings.Join(keys, "\n"),
		"in a service":     "name=\"a\"\n[services.web]\nimage=\"i:1\"\n" + strings.Join(keys, "\n"),
		"in an http table": "name=\"a\"\n[services]\nweb={image=\"i:1\",http=[{" + strings.Join(keys, ",") + "}]}",
	} {
		t.Run(name, func(t *testing.T) {
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			_, _, err := Parse([]byte(manifest), "")
			runtime.ReadMemStats(&after)
			require.ErrorIs(t, err, domain.ErrInvalidAppSpec)
			require.ErrorContains(t, err, "unknown TOML fields or tables")
			require.Less(t, len(err.Error()), 4<<10)
			require.Less(t, after.TotalAlloc-before.TotalAlloc, uint64(16<<20))
		})
	}
}

func TestCheckUnknownFields(t *testing.T) {
	require.NoError(t, checkUnknownFields(map[string]any{
		"Name": "a", "env": map[string]any{"ANY": "x"},
		"services": map[string]any{"web": map[string]any{
			"image": "i", "secrets": map[string]any{"K": map[string]any{"name": "n", "as": "file"}},
			"http": []any{map[string]any{"host": "h", "tls": "auto"}},
		}},
	}))
	err := checkUnknownFields(map[string]any{"services": map[string]any{"web": map[string]any{
		"http": []any{map[string]any{"bogus": 1}}, strings.Repeat("k", 1000): 1,
	}}})
	require.ErrorContains(t, err, "services.web.http.bogus")
	require.Less(t, len(err.Error()), 400)
}
