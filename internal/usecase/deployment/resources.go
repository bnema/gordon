package deployment

import (
	"context"
	"fmt"

	"github.com/bnema/gordon/internal/domain"
)

// ResolveServiceResources validates installation ceilings and fills unset limits.
// Swap's ceiling is the installation memory ceiling (total memory plus swap).
func (l ResourceLimits) ResolveServiceResources(svc domain.AppService) (domain.AppResources, error) {
	resources, err := l.resolveServiceResources(svc)
	return resources.AppResources, err
}

// resolvedResources keeps the exact quota alongside its reporting projection.
type resolvedResources struct {
	domain.AppResources
	NanoCPUs int64
}

func (l ResourceLimits) resolveServiceResources(svc domain.AppService) (resolvedResources, error) {
	r := resolvedResources{AppResources: svc.Resources}
	if err := r.Validate(svc.Name); err != nil {
		return r, err
	}
	requested, err := domain.CPUsToNanoCPUs(r.CPUs)
	if err != nil {
		return r, fmt.Errorf("%w: service %q resources.cpus: %v", domain.ErrInvalidAppSpec, svc.Name, err)
	}
	if l.NanoCPUs > 0 && requested > l.NanoCPUs {
		return r, fmt.Errorf("%w: service %q resources.cpus requested %g exceeds installation limit %g", domain.ErrInvalidAppSpec, svc.Name, float64(requested)/1e9, float64(l.NanoCPUs)/1e9)
	}
	r.NanoCPUs = requested
	if r.NanoCPUs == 0 {
		r.NanoCPUs = l.NanoCPUs
	}
	r.CPUs = float64(r.NanoCPUs) / 1e9
	for _, limit := range []struct {
		key       string
		requested int64
	}{
		{"memory", r.Memory}, {"memory_swap", r.MemorySwap},
	} {
		if l.MemoryBytes > 0 && limit.requested > l.MemoryBytes {
			return r, fmt.Errorf("%w: service %q resources.%s requested %d bytes exceeds installation limit %d bytes", domain.ErrInvalidAppSpec, svc.Name, limit.key, limit.requested, l.MemoryBytes)
		}
	}
	if r.Memory == 0 {
		r.Memory = l.MemoryBytes
	}
	return r, nil
}

// ValidateResourceSpec is shared by apply and deployment preflight.
func (l ResourceLimits) ValidateResourceSpec(spec domain.AppSpec) error {
	for _, svc := range spec.Services {
		if _, err := l.ResolveServiceResources(svc); err != nil {
			return err
		}
	}
	return nil
}

// containerPolicy returns the installation settings a container of spec would
// be created with now.
func (s *Service) containerPolicy(spec domain.AppService) (domain.AppContainerPolicy, error) {
	resources, err := s.deps.Limits.resolveServiceResources(spec)
	if err != nil {
		return domain.AppContainerPolicy{}, err
	}
	return domain.AppContainerPolicy{
		Memory: resources.Memory, MemorySwap: resources.MemorySwap, NanoCPUs: resources.NanoCPUs,
		PidsLimit: s.deps.Limits.PidsLimit, Strict: s.deps.StrictProfile,
	}, nil
}

// containerPolicyChanged reports whether the recorded policy of a container
// differs from the current one. Records written before policies were stored
// are unknown: heldBy then checks the container itself.
func (s *Service) containerPolicyChanged(spec domain.AppService, eff domain.AppEffectiveService) bool {
	policy, err := s.containerPolicy(spec)
	if err != nil {
		return true
	}
	if eff.Policy != nil {
		return *eff.Policy != policy
	}
	if eff.Resources == nil && spec.Resources == (domain.AppResources{}) {
		return false
	}
	var recorded domain.AppResources
	if eff.Resources != nil {
		recorded = *eff.Resources
	}
	resources, err := s.deps.Limits.ResolveServiceResources(spec)
	return err != nil || resources != recorded
}

// checkVolumeDestinations refuses stored volume paths that an older version
// accepted. The runtime guard refuses them only at create time, which is after
// the serving container was retired.
func checkVolumeDestinations(svc domain.AppService) error {
	for _, vol := range svc.Volumes {
		if err := domain.ValidateMountDestination(vol.Path); err != nil {
			return fmt.Errorf("deployment: service %q volume path %q is refused, change it in the manifest and apply again: %w", svc.Name, vol.Path, err)
		}
	}
	return nil
}

// preflightServicePolicies keeps all installation grants and ceilings ahead of mutation.
func (s *Service) preflightServicePolicies(ctx context.Context, app string, svc domain.AppService, pinned []pinnedService) error {
	if _, err := s.deps.Limits.ResolveServiceResources(svc); err != nil {
		return err
	}
	if _, err := s.resolveServiceBinds(app, svc); err != nil {
		return err
	}
	if err := checkVolumeDestinations(svc); err != nil {
		return err
	}
	if err := s.preflightServiceDevices(ctx, app, svc, pinned); err != nil {
		return err
	}
	_, err := s.resolveServiceCapabilities(app, svc)
	return err
}
