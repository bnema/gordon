package deployment

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
	"time"

	"bnema.dev/zerowrap"

	"github.com/bnema/gordon/internal/domain"
)

// startedCandidate is one freshly started replacement generation and its
// observed loopback backend binds (container port -> host port).
type startedCandidate struct {
	Container *domain.Container
	TCPBinds  map[int]int
	UDPBinds  map[int]int
	// StartedAt is the execution start observed right after the container
	// was started, before readiness ran. Zero when it could not be read.
	StartedAt       time.Time
	CleanupWarnings []CleanupWarning
}

// preparedCandidate has never run and has no native restart policy.
// Docker and podman-restart.service cannot start it; boot recovery removes
// the unpublished journaled candidate.
type preparedCandidate struct{ Container *domain.Container }

// createServiceVolumes reserves and creates the volumes of a service. It
// returns the writable and read-only mounts, keyed by container path.
func (s *Service) createServiceVolumes(ctx context.Context, app, appID, revision string, p pinnedService) (map[string]string, map[string]string, error) {
	volumes := map[string]string{}
	readOnlyVolumes := map[string]string{}
	for _, vol := range p.spec.Volumes {
		runtimeName := domain.RuntimeVolumeName(app, p.spec.Name, vol.Name)
		// Durable ownership is reserved BEFORE the runtime volume
		// exists: a crash in between leaves a protected record, never
		// an unowned volume that prune could later adopt. The
		// incarnation ID is already validated above, so the labels
		// carry the same ID without another ownership load.
		if err := s.reserveVolumeOwnership(ctx, app, appID, p.spec.Name, vol.Name, runtimeName); err != nil {
			return nil, nil, err
		}
		if err := s.deps.Runtime.CreateVolume(ctx, runtimeName, volumeProvenanceLabels(app, appID, p.spec.Name, revision)); err != nil {
			// CreateVolume is idempotent at the adapter; existence was
			// checked at preflight, so only real backend errors fail here.
			return nil, nil, fmt.Errorf("deployment: create volume %q: %w", vol.Name, err)
		}
		// A declared read-only mount must reach the runtime as read-only:
		// a writable mount would let the service modify protected data.
		if vol.ReadOnly {
			readOnlyVolumes[vol.Path] = runtimeName
			continue
		}
		volumes[vol.Path] = runtimeName
	}
	return volumes, readOnlyVolumes, nil
}

// prepareCandidate creates, journals and connects a candidate without starting
// it. No restart policy may be applied until its first explicit start.
func (s *Service) prepareCandidate(ctx context.Context, app, revision string, p pinnedService, opID string, journal candidateJournal) (preparedCandidate, error) {
	// Re-resolve binds from the current policy immediately before any
	// runtime mutation: a bind revoked since preflight must fail here,
	// before volume ownership or container creation.
	resources, err := s.deps.Limits.resolveServiceResources(p.spec)
	if err != nil {
		return preparedCandidate{}, err
	}
	resolvedBinds, err := s.resolveServiceBinds(app, p.spec)
	if err != nil {
		return preparedCandidate{}, err
	}
	// Re-resolve devices and capabilities from the current policy under
	// the same fail-closed rule: revoked grants never reach the runtime.
	resolvedDevices, resolvedCaps, err := s.resolveServiceGrants(app, p.spec)
	if err != nil {
		return preparedCandidate{}, err
	}
	env, files, err := s.serviceEnv(ctx, app, p)
	if err != nil {
		return preparedCandidate{}, err
	}
	image := runtimeImageRef(p)
	// The incarnation network is verified or created before any
	// container exists, so a workload is only ever started on a
	// Gordon-owned network that no other app shares.
	appID, err := s.ensureIncarnationID(ctx, app)
	if err != nil {
		return preparedCandidate{}, err
	}
	nets := s.resolveAppNetworks(appID, p.sharedNetworks)
	if err := s.ensureAppNetworks(ctx, app, appID, nets); err != nil {
		return preparedCandidate{}, err
	}
	volumes, readOnlyVolumes, err := s.createServiceVolumes(ctx, app, appID, revision, p)
	if err != nil {
		return preparedCandidate{}, err
	}
	dns, err := p.spec.DNSAddrs()
	if err != nil {
		return preparedCandidate{}, err
	}
	config := &domain.ContainerConfig{
		Image:             image,
		Name:              domain.LogicalServiceIdentity(app, p.spec.Name) + "--" + shortOp(opID),
		Env:               env,
		Entrypoint:        append([]string(nil), p.spec.Command...),
		Volumes:           volumes,
		ReadOnlyVolumes:   readOnlyVolumes,
		Binds:             resolvedBinds,
		CDIDevices:        resolvedDevices,
		AddedCapabilities: resolvedCaps,
		Labels:            appLabels(app, p.spec.Name, revision),
		AutoRemove:        false,
		RestartPolicy:     "",
		PortPublishes:     backendPublishes(p.spec),
		NetworkMode:       nets.private,
		Hostname:          containerHostname(app, p.spec.Name, p.sharedNetworks),
		Aliases:           []string{p.spec.Name},
		DNS:               dns,
		DNSOptions:        append([]string(nil), p.spec.DNSOptions...),
		MemoryLimit:       resources.Memory,
		MemorySwap:        resources.MemorySwap,
		NanoCPUs:          resources.NanoCPUs,
		PidsLimit:         s.deps.Limits.PidsLimit,
	}
	if s.deps.StrictProfile {
		config.ReadOnlyRootFS = true
		config.CapAdd = domain.StrictAppCapAdd()
	}
	created, err := s.createWithSecretFiles(ctx, app, p.name, config, files)
	if err != nil {
		return preparedCandidate{}, err
	}
	// The candidate ID is durably journaled before the container is started
	// or joins a shared network, so an interrupted deployment can be cleaned
	// up instead of leaving an untracked running generation.
	if err := s.recordCandidate(ctx, app, p.spec.Name, created.ID, journal); err != nil {
		return preparedCandidate{}, err
	}
	if err := s.connectSharedNetworks(ctx, created.ID, app, p.spec.Name, nets); err != nil {
		s.retireCandidate(ctx, app, p.spec.Name, created.ID)
		return preparedCandidate{Container: created}, err
	}
	return preparedCandidate{Container: created}, nil
}

// startPrepared starts before enabling native self-healing. Failure to enable
// it reduces availability, not data safety, and is an operator warning only.
func (s *Service) startPrepared(ctx context.Context, app string, p pinnedService, prepared preparedCandidate) (startedCandidate, error) {
	created := prepared.Container

	if err := s.deps.Runtime.StartContainer(ctx, created.ID); err != nil {
		s.retireCandidate(ctx, app, p.spec.Name, created.ID)
		return startedCandidate{Container: created}, fmt.Errorf("deployment: start container: %w", err)
	}
	var warnings []CleanupWarning
	if err := s.deps.Runtime.UpdateRestartPolicy(ctx, created.ID, domain.RestartPolicyAlways); err != nil {
		log := zerowrap.FromCtx(ctx)
		log.Warn().Err(err).Str("container", created.ID).Msg("native restart policy not applied")
		// Only a deployed candidate reports this warning. Leftover names the
		// container so the CLI can render it; the Detail states it is the
		// healthy serving generation, not garbage.
		warnings = append(warnings, CleanupWarning{Service: p.name, Leftover: created.ID, Detail: "container is healthy, running without native restart policy: " + err.Error()})
	}
	// The execution is observed before readiness runs: a native restart
	// between readiness and the verified-execution record then shows up as a
	// different start time, so it is still treated as a fresh execution.
	startedAt := s.executionStart(ctx, created.ID)
	binds, udpBinds, err := s.readBackendBinds(ctx, app, p.spec.Name, created.ID, backendPorts(p.spec))
	if err != nil {
		s.retireCandidate(ctx, app, p.spec.Name, created.ID)
		return startedCandidate{Container: created}, err
	}
	return startedCandidate{Container: created, TCPBinds: binds, UDPBinds: udpBinds, StartedAt: startedAt, CleanupWarnings: warnings}, nil
}

// runtimeImageRef resolves the exact runtime image reference of one pinned
// service: the image preflight resolved, else the manifest reference pinned to
// its digest.
func runtimeImageRef(p pinnedService) string {
	if p.runtimeImage != "" {
		return p.runtimeImage
	}
	if p.digest == "" {
		return p.spec.Image
	}
	return stripImageTag(p.spec.Image) + "@" + p.digest
}

// recordCandidate durably journals a freshly created candidate before it is
// started. A candidate whose ID cannot be recorded must not keep running:
// recovery could never find it, so it is removed and the failure surfaced.
func (s *Service) recordCandidate(ctx context.Context, app, service, containerID string, journal candidateJournal) error {
	if journal == nil {
		return nil
	}
	if err := journal(ctx, containerID); err != nil {
		retired := s.retireContainer(ctx, app, retireOptions{Service: service, Force: true}, containerID)
		if !retired.Gone {
			return fmt.Errorf("%w (candidate cleanup: %s)", err, cleanupDetail(retired))
		}
		return err
	}
	return nil
}

// createWithSecretFiles writes file-delivered secrets to the host, mounts
// each one read-only at /run/secrets/<KEY>, and creates the container.
// The files are removed again when the create fails. Values stay in
// memory and on the 0444 host files only; nothing is logged.
func (s *Service) createWithSecretFiles(ctx context.Context, app, service string, config *domain.ContainerConfig, files map[string]string) (*domain.Container, error) {
	if len(files) == 0 {
		return s.createContainer(ctx, service, config)
	}
	if s.deps.SecretFiles == nil {
		return nil, fmt.Errorf("deployment: service %q delivers secrets as files but no secret file store is configured", service)
	}
	paths, err := s.deps.SecretFiles.Write(ctx, app, config.Name, files)
	if err != nil {
		return nil, fmt.Errorf("deployment: write secret files for service %q: %w", service, err)
	}
	withFiles := *config
	withFiles.Binds = append([]domain.ContainerBind(nil), config.Binds...)
	for _, key := range slices.Sorted(maps.Keys(files)) {
		withFiles.Binds = append(withFiles.Binds, domain.ContainerBind{
			Name:        "secret-file-" + key,
			Source:      paths[key],
			Destination: domain.SecretFilePath(key),
			ReadOnly:    true,
		})
	}
	created, err := s.createContainer(ctx, service, &withFiles)
	if err != nil {
		if rmErr := s.deps.SecretFiles.Remove(ctx, app, config.Name); rmErr != nil {
			log := zerowrap.FromCtx(ctx)
			log.Warn().Str("app", app).Str("service", service).
				Msg("deployment: secret files cleanup after failed create failed")
		}
		return nil, err
	}
	return created, nil
}

func (s *Service) createContainer(ctx context.Context, service string, config *domain.ContainerConfig) (*domain.Container, error) {
	if err := s.deps.Guard.Check(config); err != nil {
		return nil, fmt.Errorf("deployment: create container for service %q: %w", service, err)
	}
	created, err := s.deps.Runtime.CreateContainer(ctx, config)
	if err == nil {
		return created, nil
	}
	// The engine-unsupported sentinel survives redaction so callers can
	// map it to the structured runtime-unsupported envelope. It carries
	// no host inventory (engine family/version only), and the device
	// gate runs only for device-bearing creates, so this branch also
	// covers services that declare both binds and devices.
	if errors.Is(err, domain.ErrRuntimeUnsupported) {
		return nil, fmt.Errorf("deployment: create container for service %q with administrative devices: %w", service, domain.ErrRuntimeUnsupported)
	}
	if len(config.Binds) > 0 {
		// A CreateContainer failure is a runtime error, not a bind policy
		// violation: policy was already enforced by resolveServiceBinds
		// before this call. Runtime errors may embed the resolved host
		// path, so redact the whole cause instead of mislabelling it and
		// keep it out of operation journals and API/CLI responses.
		return nil, fmt.Errorf("deployment: create container for service %q with administrative mounts: runtime error redacted", service)
	}
	if len(config.CDIDevices) > 0 {
		// Same redaction rule for device-bearing creates: runtime errors
		// may embed resolved CDI IDs, which are host inventory. Policy
		// was already enforced by resolveServiceDevices before this call.
		return nil, fmt.Errorf("deployment: create container for service %q with administrative devices: runtime error redacted", service)
	}
	return nil, fmt.Errorf("deployment: create container: %w", err)
}

// reserveVolumeOwnership durably records one app-owned volume as
// attached BEFORE the runtime volume is created, so a crash between the
// two leaves a protected record instead of an unowned volume. The
// caller passes the validated incarnation ID from ensureIncarnationID,
// which already assigned it, so no reload is needed for the labels.
func (s *Service) reserveVolumeOwnership(ctx context.Context, app, appID, service, volumeName, runtimeName string) error {
	ownership, err := s.deps.State.LoadOwnership(ctx, app)
	if err != nil {
		return fmt.Errorf("deployment: load ownership: %w", err)
	}
	if ownership.App == "" {
		ownership.App = app
	}
	if ownership.ID == "" {
		ownership.ID = appID
	}
	entry := domain.AppOwnedVolume{
		Name:        volumeName,
		Service:     service,
		RuntimeName: runtimeName,
		State:       domain.AppResourceAttached,
	}
	replaced := false
	for i, existing := range ownership.Volumes {
		if existing.RuntimeName == runtimeName {
			ownership.Volumes[i] = entry
			replaced = true
			break
		}
	}
	if !replaced {
		ownership.Volumes = append(ownership.Volumes, entry)
	}
	if err := s.deps.State.SaveOwnership(ctx, ownership); err != nil {
		return fmt.Errorf("deployment: reserve volume ownership: %w", err)
	}
	return nil
}

// volumeProvenanceLabels is the label set stamped on an app-created
// volume. Ownership is never inferred from the volume name, so the
// labels must carry the full provenance: app, incarnation UUID, and
// service. The managed marker is stamped here as well as merged by the
// adapter, so provenance never depends on adapter behaviour alone.
func volumeProvenanceLabels(app, appID, service, revision string) map[string]string {
	labels := map[string]string{
		domain.LabelManaged:     "true",
		domain.LabelApp:         app,
		domain.LabelAppService:  service,
		domain.LabelAppRevision: revision,
	}
	if appID != "" {
		labels[domain.LabelAppID] = appID
	}
	return labels
}

// appLabels stamps engine ownership on every created container.
func appLabels(app, service, revision string) map[string]string {
	return map[string]string{
		domain.LabelManaged:     "true",
		domain.LabelApp:         app,
		domain.LabelAppService:  service,
		domain.LabelAppRevision: revision,
	}
}

// shortOp keeps container names short but unique per op.
func shortOp(opID string) string {
	trimmed := strings.TrimPrefix(opID, "op-")
	if len(trimmed) > 12 {
		trimmed = trimmed[:12]
	}
	if trimmed == "" {
		return "op"
	}
	return trimmed
}

// serviceEnv resolves the service environment: the captured revision's
// app-wide public env on every service, overlaid by that service's own
// public env (the service value wins for the same key), plus its secret
// values (memory only, UUID-keyed paths). Keys are emitted sorted and
// deterministic. Overlapping public/secret keys are invalid with no
// precedence; preflight rejects them before any mutation.
//
// File-delivered secrets are returned in files (env key -> value, nil
// when none) and the env gets <KEY>_FILE=/run/secrets/<KEY> instead.
func (s *Service) serviceEnv(ctx context.Context, app string, p pinnedService) ([]string, map[string]string, error) {
	spec := p.spec
	envMap := make(map[string]string, len(p.appEnv)+len(spec.Env)+len(spec.Secrets))
	maps.Copy(envMap, p.appEnv)
	maps.Copy(envMap, spec.Env)
	keys := make([]string, 0, len(spec.Secrets))
	for envKey := range spec.Secrets {
		keys = append(keys, envKey)
	}
	sort.Strings(keys)
	if len(keys) == 0 {
		return sortedEnv(envMap), nil, nil
	}
	id, err := s.appSecretID(ctx, app)
	if err != nil {
		return nil, nil, err
	}
	var files map[string]string
	for _, envKey := range keys {
		if err := checkSecretEnvOverlap(envMap, spec, envKey); err != nil {
			return nil, nil, err
		}
		path := domain.AppSecretPathForID(id, app, spec.Name, spec.Secrets[envKey])
		value, err := s.deps.Secrets.GetSecret(ctx, path)
		if err != nil {
			return nil, nil, fmt.Errorf("deployment: secret %s (env %s) missing: %w", path, envKey, domain.ErrAppSecretMissing)
		}
		if !spec.SecretAsFile(envKey) {
			envMap[envKey] = value
			continue
		}
		if files == nil {
			files = make(map[string]string, len(spec.SecretFiles))
		}
		files[envKey] = value
		envMap[domain.SecretFileEnvKey(envKey)] = domain.SecretFilePath(envKey)
	}
	return sortedEnv(envMap), files, nil
}

// checkSecretEnvOverlap refuses a secret key (and, for file delivery, its
// <KEY>_FILE key) that is already set by public env or another secret.
func checkSecretEnvOverlap(envMap map[string]string, spec domain.AppService, envKey string) error {
	if _, overlap := envMap[envKey]; overlap {
		return fmt.Errorf("deployment: env key %q collides with a secret key in service %q: %w", envKey, spec.Name, domain.ErrInvalidAppSpec)
	}
	if !spec.SecretAsFile(envKey) {
		return nil
	}
	fileKey := domain.SecretFileEnvKey(envKey)
	if _, overlap := envMap[fileKey]; overlap {
		return fmt.Errorf("deployment: env key %q collides with a secret file key in service %q: %w", fileKey, spec.Name, domain.ErrInvalidAppSpec)
	}
	if _, overlap := spec.Secrets[fileKey]; overlap {
		return fmt.Errorf("deployment: secret key %q collides with a secret file key in service %q: %w", fileKey, spec.Name, domain.ErrInvalidAppSpec)
	}
	return nil
}

// sortedEnv renders a KEY=value list in sorted key order. Values stay in
// memory for container creation only; nothing is persisted or logged.
func sortedEnv(envMap map[string]string) []string {
	if len(envMap) == 0 {
		return nil
	}
	keys := make([]string, 0, len(envMap))
	for key := range envMap {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	env := make([]string, 0, len(keys))
	for _, key := range keys {
		env = append(env, key+"="+envMap[key])
	}
	return env
}

// pullImage fetches the pinned image from the installation registry.
// External refs pull anonymously; installation-registry refs use the
// internal credentials. A missing registry config disables pulling
// (tests and pre-pulled environments).
func (s *Service) pullImage(ctx context.Context, policy domain.ImageSourcePolicy, image string) (string, error) {
	if err := validateImageSource(policy, image, ""); err != nil {
		return "", err
	}
	if s.deps.Registry.Domain == "" {
		return image, nil
	}
	if !policy.IsInstallationImage(image) {
		if err := s.deps.Runtime.PullImage(ctx, image); err != nil {
			return "", fmt.Errorf("deployment: pull image %q: %w", image, err)
		}
		return image, nil
	}
	_, remainder, ok := strings.Cut(image, "/")
	if !ok || !strings.Contains(remainder, "@sha256:") {
		return "", fmt.Errorf("deployment: installation image must include an exact sha256 digest: %w", domain.ErrAppImageNotAllowed)
	}
	pullImage := s.deps.Registry.PullAddress + "/" + remainder
	request := domain.ImagePullRequest{Reference: pullImage, Username: s.deps.Registry.Username, Password: s.deps.Registry.Password, Transport: domain.ImagePullTransportHTTP}
	if err := s.deps.Runtime.PullImageWithOptions(ctx, request); err != nil {
		return "", fmt.Errorf("deployment: pull installation image %q via configured local HTTP transport %q: %w", image, s.deps.Registry.PullAddress, err)
	}
	digest := remainder[strings.LastIndex(remainder, "@")+1:]
	if err := s.deps.Runtime.VerifyImageDigest(ctx, pullImage, digest); err != nil {
		return "", fmt.Errorf("deployment: verify pulled installation image %q: %w", image, err)
	}
	return pullImage, nil
}

// stripImageTag removes any tag or digest suffix from an image reference.
// colon is a registry port (localhost:15500/e2e/web:v1 strips to
// localhost:15500/e2e/web).
func stripImageTag(ref string) string {
	if base, _, ok := strings.Cut(ref, "@"); ok {
		ref = base
	}
	lastSlash := strings.LastIndex(ref, "/")
	if idx := strings.LastIndex(ref, ":"); idx > lastSlash {
		return ref[:idx]
	}
	return ref
}
