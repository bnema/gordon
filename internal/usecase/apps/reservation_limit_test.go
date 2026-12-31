package apps_test

import (
	"context"
	"strconv"
	"testing"

	"bnema.dev/zerowrap"
	"github.com/stretchr/testify/assert"

	outmocks "github.com/bnema/gordon/internal/boundaries/out/mocks"
	"github.com/bnema/gordon/internal/domain"
	"github.com/bnema/gordon/internal/usecase/apps"
)

// A manifest that expands to too many reservations is refused before any state
// is read, by dry runs too.
func TestApply_RefusesTooManyReservations(t *testing.T) {
	spec := testSpec("blog")
	spec.Services[0].HTTP = nil
	for i := 1; i < 101; i++ {
		service := spec.Services[0]
		service.Name = "s" + strconv.Itoa(i)
		spec.Services = append(spec.Services, service)
	}
	for i := range 100 {
		spec.Networks = append(spec.Networks, domain.AppSharedNetwork{Network: "n" + strconv.Itoa(i), Services: []string{"web"}})
	}
	svc := apps.NewService(outmocks.NewMockAppState(t), zerowrap.Default())

	for _, dryRun := range []bool{false, true} {
		_, _, err := svc.Apply(context.Background(), spec, []byte("manifest"), apps.ApplyOptions{DryRun: dryRun})

		assert.ErrorIs(t, err, domain.ErrInvalidAppSpec)
		assert.ErrorContains(t, err, "the limit is 10000")
	}
}
