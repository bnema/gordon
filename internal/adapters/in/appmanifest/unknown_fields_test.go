package appmanifest

import (
	"fmt"
	"runtime"
	"strings"
	"testing"
	"time"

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

// A deep key below a free-form value must not cost memory that grows with the
// square of its depth.
func TestParseDeepSecretKeyCostsLittleMemory(t *testing.T) {
	manifest := []byte("name=\"a\"\n[services.web]\nimage=\"i:1\"\nsecrets.K" + strings.Repeat(".a", 50_000) + "=1")
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	_, _, err := Parse(manifest, "")
	runtime.ReadMemStats(&after)
	require.ErrorIs(t, err, domain.ErrInvalidAppSpec)
	require.ErrorContains(t, err, `secret "K": unknown key "a"`)
	require.Less(t, len(err.Error()), 4<<10)
	require.Less(t, after.TotalAlloc-before.TotalAlloc, uint64(256<<20))
}

// Known fields must not cost memory for the names above them: a long service
// name is above every entry of its lists.
func TestParseLongServiceNameCostsLittleMemory(t *testing.T) {
	name := strings.Repeat("s", 100_000)
	manifest := []byte("name=\"a\"\n[services." + name + "]\nimage=\"i:1\"\nhttp=[" + strings.Repeat("{port=1},", 2000) + "]")
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	_, _, err := Parse(manifest, "")
	runtime.ReadMemStats(&after)
	require.ErrorIs(t, err, domain.ErrInvalidAppSpec)
	require.Less(t, after.TotalAlloc-before.TotalAlloc, uint64(32<<20))
}

// A field name is accepted only where the decoder also reads it.
func TestParseFieldNameCase(t *testing.T) {
	const head = "name=\"a\"\n[services.web]\nimage=\"i:1\"\n"
	spec, _, err := Parse([]byte(head+"STOP_GRACE=\"5s\""), "")
	require.NoError(t, err)
	require.Equal(t, 5*time.Second, spec.Services[0].StopGrace)

	_, _, err = Parse([]byte(head+"\"ſtop_grace\"=\"5s\""), "")
	require.ErrorIs(t, err, domain.ErrInvalidAppSpec)
	require.ErrorContains(t, err, "unknown TOML fields or tables: services.web.ſtop_grace")
}

// One table where a list of tables is declared is checked too.
func TestParseUnknownFieldInSingleTableList(t *testing.T) {
	const head = "name=\"a\"\n[services.web]\nimage=\"i:1\"\n[services.web.http]\nhost=\"h.example.com\"\nport=80\n"
	_, _, err := Parse([]byte(head), "")
	require.NoError(t, err)

	_, _, err = Parse([]byte(head+"bogus=1"), "")
	require.ErrorIs(t, err, domain.ErrInvalidAppSpec)
	require.ErrorContains(t, err, "unknown TOML fields or tables: services.web.http.bogus")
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
