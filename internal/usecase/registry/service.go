// Package registry implements the container registry use case.
package registry

import (
	"context"
	"crypto/sha256"
	"crypto/sha512"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"bnema.dev/zerowrap"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/bnema/gordon/internal/boundaries/out"
	"github.com/bnema/gordon/internal/domain"
	"github.com/bnema/gordon/internal/usecase/registrystate"
	"github.com/bnema/gordon/pkg/manifest"
	"github.com/bnema/gordon/pkg/validation"
)

var registryTracer = otel.Tracer("gordon.registry")

// Service implements the RegistryService interface.
type Service struct {
	blobStorage     out.BlobStorage
	manifestStorage out.ManifestStorage
	eventBus        out.EventPublisher
	metrics         out.Metrics
	mutationMu      *sync.RWMutex
	registryState   *registrystate.State
}

// SetMetrics sets the telemetry metrics for the registry service.
func (s *Service) SetMetrics(m out.Metrics) {
	s.metrics = m
}

// NewService creates a new registry service.
func NewService(
	blobStorage out.BlobStorage,
	manifestStorage out.ManifestStorage,
	eventBus out.EventPublisher,
	states ...*registrystate.State,
) *Service {
	registryState := registrystate.New()
	if len(states) > 0 && states[0] != nil {
		registryState = states[0]
	}
	return &Service{
		blobStorage:     blobStorage,
		manifestStorage: manifestStorage,
		eventBus:        eventBus,
		mutationMu:      &registryState.MutationMu,
		registryState:   registryState,
	}
}

// GetManifest retrieves a manifest by name and reference.
func (s *Service) GetManifest(ctx context.Context, name, reference string) (*domain.Manifest, error) {
	ctx = zerowrap.CtxWithFields(ctx, map[string]any{
		zerowrap.FieldLayer:   "usecase",
		zerowrap.FieldUseCase: "GetManifest",
		"name":                name,
		"reference":           reference,
	})
	log := zerowrap.FromCtx(ctx)

	data, contentType, err := s.manifestStorage.GetManifest(name, reference)
	if err != nil {
		return nil, log.WrapErr(err, "failed to get manifest")
	}

	return &domain.Manifest{
		Name:        name,
		Reference:   reference,
		ContentType: contentType,
		Data:        data,
	}, nil
}

// PutManifest stores a manifest and returns the calculated digest.
func (s *Service) PutManifest(ctx context.Context, manifest *domain.Manifest) (string, error) {
	if err := validateStorageNames(manifest.Name, manifest.Reference); err != nil {
		return "", err
	}

	s.mutationMu.RLock()
	defer s.mutationMu.RUnlock()

	ctx, span := registryTracer.Start(ctx, "registry.put_manifest",
		trace.WithAttributes(
			attribute.String("name", manifest.Name),
			attribute.String("reference", manifest.Reference),
			attribute.Int("manifest_size", len(manifest.Data)),
		))
	defer span.End()

	ctx = zerowrap.CtxWithFields(ctx, map[string]any{
		zerowrap.FieldLayer:   "usecase",
		zerowrap.FieldUseCase: "PutManifest",
		"name":                manifest.Name,
		"reference":           manifest.Reference,
	})
	log := zerowrap.FromCtx(ctx)

	// Calculate and verify the digest before mutating storage. A digest-addressed
	// manifest must match its URL reference or clients could later retrieve
	// attacker-controlled bytes under a trusted content address.
	digest := fmt.Sprintf("sha256:%x", sha256.Sum256(manifest.Data))
	if validation.IsDigest(manifest.Reference) {
		matches, err := manifestDigestMatches(manifest.Reference, manifest.Data)
		if err != nil {
			return "", fmt.Errorf("validate manifest digest: %w", err)
		}
		if !matches {
			return "", fmt.Errorf("%w: manifest content does not match %s", domain.ErrDigestMismatch, manifest.Reference)
		}
		digest = manifest.Reference
	}

	referenced, err := s.validateManifest(ctx, manifest.Name, manifest.ContentType, manifest.Data)
	if err != nil {
		return "", log.WrapErr(err, "manifest refused")
	}

	if err := s.manifestStorage.PutManifest(manifest.Name, manifest.Reference, manifest.ContentType, manifest.Data); err != nil {
		return "", log.WrapErr(err, "failed to store manifest")
	}
	s.registryState.MarkPublished(referenced)

	// Record push metrics
	if s.metrics != nil {
		s.metrics.RecordImagePush(ctx, manifest.Name, manifest.Reference, int64(len(manifest.Data)))
	}

	// Publish image pushed event only for tag references (not digests).
	// A docker push sends manifests by both digest and tag; firing only on
	// tag prevents duplicate deploy triggers for the same push.
	if s.eventBus != nil && !validation.IsDigest(manifest.Reference) {
		if err := s.eventBus.Publish(domain.EventImagePushed, domain.ImagePushedPayload{
			Name:        manifest.Name,
			Reference:   manifest.Reference,
			Manifest:    manifest.Data,
			Annotations: manifest.Annotations,
		}); err != nil {
			log.Warn().Err(err).Msg("failed to publish image pushed event")
		}
	}

	log.Info().Str("digest", digest).Msg("manifest stored")
	return digest, nil
}

// DeleteManifest removes a manifest.
func (s *Service) DeleteManifest(ctx context.Context, name, reference string) error {
	s.mutationMu.RLock()
	defer s.mutationMu.RUnlock()

	ctx = zerowrap.CtxWithFields(ctx, map[string]any{
		zerowrap.FieldLayer:   "usecase",
		zerowrap.FieldUseCase: "DeleteManifest",
		"name":                name,
		"reference":           reference,
	})
	log := zerowrap.FromCtx(ctx)

	if err := s.manifestStorage.DeleteManifest(name, reference); err != nil {
		return log.WrapErr(err, "failed to delete manifest")
	}

	log.Info().Msg("manifest deleted")
	return nil
}

// GetBlob retrieves a blob by digest.
func (s *Service) GetBlob(ctx context.Context, digest string) (io.ReadCloser, error) {
	ctx = zerowrap.CtxWithFields(ctx, map[string]any{
		zerowrap.FieldLayer:   "usecase",
		zerowrap.FieldUseCase: "GetBlob",
		"digest":              digest,
	})
	log := zerowrap.FromCtx(ctx)

	reader, err := s.blobStorage.GetBlob(digest)
	if err != nil {
		return nil, log.WrapErr(err, "failed to get blob")
	}

	return reader, nil
}

// GetBlobPath returns the filesystem path to a blob only when the
// repository completed an upload of that digest. Ownership is never
// inferred from manifest references: a repository writer controls its own
// manifests, so a manifest naming a foreign digest must not confer access.
func (s *Service) GetBlobPath(ctx context.Context, name, digest string) (string, error) {
	ctx = zerowrap.CtxWithFields(ctx, map[string]any{
		zerowrap.FieldLayer:   "usecase",
		zerowrap.FieldUseCase: "GetBlobPath",
		"name":                name,
		"digest":              digest,
	})
	log := zerowrap.FromCtx(ctx)

	owned, err := s.blobStorage.BlobOwnedByRepository(name, digest)
	if err != nil {
		return "", log.WrapErr(err, "failed to verify blob ownership")
	}
	if !owned {
		return "", domain.ErrBlobNotFound
	}

	path, err := s.blobStorage.GetBlobPath(digest)
	if err != nil {
		return "", log.WrapErr(err, "failed to get blob path")
	}

	return path, nil
}

const maxManifestReferences = 10000

// validateManifest requires a document prune can interpret, every config and
// layer blob it references to be owned by the repository and still stored, and
// every child manifest to already exist in it. A manifest can therefore never
// manufacture access to content the repository did not receive through an
// authenticated push. It runs under the registry lock: each distinct digest is
// looked up once, and a canceled request stops the loop.
func (s *Service) validateManifest(ctx context.Context, name, contentType string, data []byte) ([]string, error) {
	refs, err := manifest.ParseReferences(data)
	if err != nil {
		return nil, fmt.Errorf("%w: not a manifest document", domain.ErrManifestUnsupported)
	}
	if !refs.Supported() {
		return nil, fmt.Errorf("%w: media type %q", domain.ErrManifestUnsupported, refs.MediaType)
	}
	if !contentTypeMatches(contentType, refs) {
		return nil, fmt.Errorf("%w: content type %q for a %q document", domain.ErrManifestUnsupported, contentType, refs.MediaType)
	}

	children := make([]string, 0, len(refs.Children))
	for _, child := range refs.Children {
		children = append(children, child.Digest)
	}
	blobs, children := distinct(refs.Blobs), distinct(children)
	if len(blobs) > maxManifestReferences || len(children) > maxManifestReferences {
		return nil, fmt.Errorf("%w: manifest references too much content", domain.ErrManifestBlobUnknown)
	}
	for _, digest := range blobs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if err := s.validateStoredBlob(name, digest); err != nil {
			return nil, err
		}
	}
	for _, digest := range children {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if err := validation.ValidateDigest(digest); err != nil {
			return nil, fmt.Errorf("%w: %s", domain.ErrManifestBlobUnknown, err)
		}
		exists, err := s.manifestStorage.ManifestExists(name, digest)
		if err != nil {
			return nil, fmt.Errorf("look up child manifest: %w", err)
		}
		if !exists {
			return nil, fmt.Errorf("%w: %s", domain.ErrManifestBlobUnknown, digest)
		}
	}
	return append(blobs, children...), nil
}

// contentTypeMatches reports whether the pushed content type, which is served
// back to clients, can describe the document: it must equal the media type the
// document declares. An OCI document may declare none: its shape then decides
// between index and image manifest. A manifests[] list makes it an index even
// when empty, though Podman sends the image type for that one.
func contentTypeMatches(contentType string, refs manifest.References) bool {
	if refs.Declared {
		return contentType == refs.MediaType
	}
	header := manifest.References{MediaType: contentType}
	return header.Supported() && header.IsIndex() == refs.IsIndex()
}

// distinct returns the first occurrence of every value, in order.
func distinct(values []string) []string {
	seen := make(map[string]struct{}, len(values))
	out := make([]string, 0, len(values))
	for _, value := range values {
		if _, ok := seen[value]; !ok {
			seen[value] = struct{}{}
			out = append(out, value)
		}
	}
	return out
}

// validateStorageNames refuses names that storage uses for its own metadata.
// Tags live in <repository>/manifests and <repository>/tags.json, so a nested
// repository with such a component would occupy paths of its parent, which the
// caller may have no access to. A ".contenttype" tag is the sidecar of another.
func validateStorageNames(repository, reference string) error {
	components := strings.Split(repository, "/")
	for _, component := range components[1:] {
		if component == "manifests" || component == "tags.json" {
			return fmt.Errorf("%w: repository component %q", domain.ErrManifestNameReserved, component)
		}
	}
	if strings.HasSuffix(reference, ".contenttype") {
		return fmt.Errorf("%w: tag suffix .contenttype", domain.ErrManifestNameReserved)
	}
	return nil
}

// validateStoredBlob requires one blob to be owned by the repository and
// still stored: the ownership marker outlives a pruned blob.
func (s *Service) validateStoredBlob(name, digest string) error {
	owned, err := s.blobStorage.BlobOwnedByRepository(name, digest)
	if err != nil {
		return fmt.Errorf("verify blob ownership: %w", err)
	}
	if !owned {
		return fmt.Errorf("%w: %s", domain.ErrManifestBlobUnknown, digest)
	}
	if _, err := s.blobStorage.GetBlobPath(digest); err != nil {
		if errors.Is(err, domain.ErrBlobNotFound) {
			return fmt.Errorf("%w: %s", domain.ErrManifestBlobUnknown, digest)
		}
		return fmt.Errorf("verify blob storage: %w", err)
	}
	return nil
}

func manifestDigestMatches(reference string, data []byte) (bool, error) {
	algorithm, _, ok := strings.Cut(reference, ":")
	if !ok {
		return false, domain.ErrInvalidDigest
	}
	switch algorithm {
	case "sha256":
		return reference == fmt.Sprintf("sha256:%x", sha256.Sum256(data)), nil
	case "sha512":
		return reference == fmt.Sprintf("sha512:%x", sha512.Sum512(data)), nil
	default:
		return false, domain.ErrInvalidDigest
	}
}

// PutBlob stores a blob with the given digest.
func (s *Service) PutBlob(ctx context.Context, digest string, data io.Reader, size int64) error {
	s.mutationMu.RLock()
	defer s.mutationMu.RUnlock()

	ctx = zerowrap.CtxWithFields(ctx, map[string]any{
		zerowrap.FieldLayer:   "usecase",
		zerowrap.FieldUseCase: "PutBlob",
		"digest":              digest,
		zerowrap.FieldSize:    size,
	})
	log := zerowrap.FromCtx(ctx)

	if err := s.blobStorage.PutBlob(digest, data, size); err != nil {
		return log.WrapErr(err, "failed to store blob")
	}
	s.registryState.AddPending(digest, time.Now().UTC())

	log.Info().Msg("blob stored")
	return nil
}

// BlobExists checks if a blob exists.
func (s *Service) BlobExists(_ context.Context, digest string) bool {
	return s.blobStorage.BlobExists(digest)
}

// StartUpload starts a new blob upload.
func (s *Service) StartUpload(ctx context.Context, name string) (string, error) {
	ctx = zerowrap.CtxWithFields(ctx, map[string]any{
		zerowrap.FieldLayer:   "usecase",
		zerowrap.FieldUseCase: "StartUpload",
		"name":                name,
	})
	log := zerowrap.FromCtx(ctx)

	uuid, err := s.blobStorage.StartBlobUpload(name)
	if err != nil {
		return "", log.WrapErr(err, "failed to start blob upload")
	}

	log.Info().Str("uuid", uuid).Msg("blob upload started")
	return uuid, nil
}

// AppendBlobChunk appends data to an in-progress blob upload.
func (s *Service) AppendBlobChunk(ctx context.Context, name, uuid string, data io.Reader, contentLength, maxBlobSize int64) (int64, error) {
	ctx = zerowrap.CtxWithFields(ctx, map[string]any{
		zerowrap.FieldLayer:   "usecase",
		zerowrap.FieldUseCase: "AppendBlobChunk",
		"name":                name,
		"uuid":                uuid,
	})
	log := zerowrap.FromCtx(ctx)

	length, err := s.blobStorage.AppendBlobChunk(name, uuid, data, contentLength, maxBlobSize)
	if err != nil {
		return 0, log.WrapErr(err, "failed to append blob chunk")
	}

	return length, nil
}

// FinishUpload completes a blob upload for the named repository and records
// the repository/blob association.
func (s *Service) FinishUpload(ctx context.Context, name, uuid, digest string) error {
	// Keep the transition from upload to blob storage atomic with respect to
	// registry garbage collection. PruneRegistry holds the exclusive lock, so
	// it cannot observe a finalized blob before it is marked pending.
	s.mutationMu.RLock()
	defer s.mutationMu.RUnlock()

	ctx = zerowrap.CtxWithFields(ctx, map[string]any{
		zerowrap.FieldLayer:   "usecase",
		zerowrap.FieldUseCase: "FinishUpload",
		"name":                name,
		"uuid":                uuid,
		"digest":              digest,
	})
	log := zerowrap.FromCtx(ctx)

	if err := s.blobStorage.FinishBlobUpload(name, uuid, digest); err != nil {
		return log.WrapErr(err, "failed to finish blob upload")
	}
	s.registryState.AddPending(digest, time.Now().UTC())

	log.Info().Msg("blob upload finished")
	return nil
}

// CancelUpload cancels an in-progress upload.
func (s *Service) CancelUpload(ctx context.Context, name, uuid string) error {
	ctx = zerowrap.CtxWithFields(ctx, map[string]any{
		zerowrap.FieldLayer:   "usecase",
		zerowrap.FieldUseCase: "CancelUpload",
		"name":                name,
		"uuid":                uuid,
	})
	log := zerowrap.FromCtx(ctx)

	if err := s.blobStorage.CancelBlobUpload(name, uuid); err != nil {
		return log.WrapErr(err, "failed to cancel blob upload")
	}

	log.Info().Msg("blob upload cancelled")
	return nil
}

// ListTags returns all tags for a repository.
func (s *Service) ListTags(ctx context.Context, name string) ([]string, error) {
	ctx = zerowrap.CtxWithFields(ctx, map[string]any{
		zerowrap.FieldLayer:   "usecase",
		zerowrap.FieldUseCase: "ListTags",
		"name":                name,
	})
	log := zerowrap.FromCtx(ctx)

	tags, err := s.manifestStorage.ListTags(name)
	if err != nil {
		return nil, log.WrapErr(err, "failed to list tags")
	}

	filtered := make([]string, 0, len(tags))
	for _, tag := range tags {
		if validation.IsDigest(tag) {
			continue
		}
		filtered = append(filtered, tag)
	}

	return filtered, nil
}

// ListRepositories returns all repository names.
func (s *Service) ListRepositories(ctx context.Context) ([]string, error) {
	ctx = zerowrap.CtxWithFields(ctx, map[string]any{
		zerowrap.FieldLayer:   "usecase",
		zerowrap.FieldUseCase: "ListRepositories",
	})
	log := zerowrap.FromCtx(ctx)

	repos, err := s.manifestStorage.ListRepositories()
	if err != nil {
		return nil, log.WrapErr(err, "failed to list repositories")
	}

	return repos, nil
}
