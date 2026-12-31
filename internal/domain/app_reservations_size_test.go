package domain_test

import (
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bnema/gordon/internal/domain"
)

func TestCheckReservationLimit_NetworkNameLength(t *testing.T) {
	spec := flatSpec("blog", 1, 1)
	spec.Networks[0].Network = strings.Repeat("n", domain.AppMaxSharedNetworkNameLen)
	require.NoError(t, domain.CheckReservationLimit(spec))

	spec.Networks[0].Network += "n"
	err := domain.CheckReservationLimit(spec)

	require.ErrorIs(t, err, domain.ErrInvalidAppSpec)
	assert.Contains(t, err.Error(), "129 bytes, the limit is 128")
	assert.Less(t, len(err.Error()), 200, "the name is not echoed whole")
}

// The name is copied into the claims of every service, so it is refused before
// any claim is built.
func TestCheckReservationLimit_RefusesHugeNetworkNameCheaply(t *testing.T) {
	spec := flatSpec("blog", 1000, 1)
	spec.Networks[0].Network = strings.Repeat("n", 500<<10)

	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	err := domain.CheckReservationLimit(spec)
	runtime.ReadMemStats(&after)

	require.ErrorIs(t, err, domain.ErrInvalidAppSpec)
	assert.Less(t, after.TotalAlloc-before.TotalAlloc, uint64(64<<10))
}

// The other strings copied into a claim are bounded by validation or here.
func TestAppClaimStringsAreBounded(t *testing.T) {
	long := strings.Repeat("a", 64)
	assert.Error(t, domain.ValidateAppName(long))
	assert.Error(t, domain.ValidateServiceName(long))
	// An alias is a DNS label of the same length.
	_, _, err := domain.ParsePublish("[" + strings.Repeat("0", 1000) + "::1]:80")
	assert.Error(t, err)

	// Validation trims a host before measuring it.
	spec := flatSpec("blog", 1, 0)
	spec.Services[0].HTTP = []domain.AppHTTPInterface{{Host: "a.example.com" + strings.Repeat(" ", 253), Port: 80}}
	err = domain.CheckReservationLimit(spec)
	require.ErrorIs(t, err, domain.ErrInvalidAppSpec)
	assert.Less(t, len(err.Error()), 200, "host "+strconv.Itoa(len(spec.Services[0].HTTP[0].Host))+" bytes")
}
