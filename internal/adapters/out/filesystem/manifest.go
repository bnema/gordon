package filesystem

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"bnema.dev/zerowrap"

	"github.com/bnema/gordon/internal/domain"
	"github.com/bnema/gordon/pkg/validation"
)

// ManifestStorage implements the ManifestStorage interface using the local filesystem.
type ManifestStorage struct {
	rootDir string
	log     zerowrap.Logger
	// tagsMu makes the read-modify-write of a tags list atomic: a lost tag
	// would leave its content looking unreferenced.
	tagsMu sync.Mutex
}

// NewManifestStorage creates a new filesystem manifest storage instance.
func NewManifestStorage(rootDir string, log zerowrap.Logger) (*ManifestStorage, error) {
	// Create directory structure if it doesn't exist
	reposDir := filepath.Join(rootDir, "repositories")
	if err := os.MkdirAll(reposDir, 0750); err != nil {
		return nil, fmt.Errorf("failed to create repositories directory: %w", err)
	}

	log.Info().
		Str(zerowrap.FieldLayer, "adapter").
		Str(zerowrap.FieldAdapter, "filesystem").
		Str("root_dir", rootDir).
		Msg("manifest storage initialized")

	return &ManifestStorage{
		rootDir: rootDir,
		log:     log,
	}, nil
}

// GetManifest retrieves a manifest by name and reference.
// Returns the manifest data and content type.
func (s *ManifestStorage) GetManifest(name, reference string) ([]byte, string, error) {
	manifestPath, err := s.getManifestPath(name, reference)
	if err != nil {
		return nil, "", fmt.Errorf("invalid path: %w", err)
	}

	data, err := os.ReadFile(manifestPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, "", fmt.Errorf("%w: %s/%s", domain.ErrManifestNotFound, name, reference)
		}
		return nil, "", fmt.Errorf("failed to read manifest: %w", err)
	}

	contentType, err := s.getManifestContentType(name, reference)
	if err != nil {
		// Fallback for manifests stored before content type tracking
		s.log.Warn().
			Str(zerowrap.FieldLayer, "adapter").
			Str(zerowrap.FieldAdapter, "filesystem").
			Err(err).
			Str("name", name).
			Str("reference", reference).
			Msg("could not get manifest content type, falling back to default")
		contentType = "application/vnd.docker.distribution.manifest.v2+json"
	}

	return data, contentType, nil
}

// ManifestExists reports whether a manifest is stored, without reading it.
func (s *ManifestStorage) ManifestExists(name, reference string) (bool, error) {
	manifestPath, err := s.getManifestPath(name, reference)
	if err != nil {
		return false, fmt.Errorf("invalid path: %w", err)
	}
	info, err := os.Stat(manifestPath)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("failed to stat manifest: %w", err)
	}
	return info.Mode().IsRegular(), nil
}

// PutManifest stores a manifest.
func (s *ManifestStorage) PutManifest(name, reference, contentType string, data []byte) error {
	manifestPath, err := s.getManifestPath(name, reference)
	if err != nil {
		return fmt.Errorf("invalid path: %w", err)
	}

	// Create directory if it doesn't exist
	if err := os.MkdirAll(filepath.Dir(manifestPath), 0750); err != nil {
		return fmt.Errorf("failed to create manifest directory: %w", err)
	}

	// Write manifest file
	if err := writeFileAtomic(manifestPath, data); err != nil {
		return fmt.Errorf("failed to write manifest: %w", err)
	}

	// Store content type
	if err := s.putManifestContentType(name, reference, contentType); err != nil {
		// Don't fail the whole operation, but log a warning
		s.log.Warn().
			Str(zerowrap.FieldLayer, "adapter").
			Str(zerowrap.FieldAdapter, "filesystem").
			Err(err).
			Str("name", name).
			Str("reference", reference).
			Msg("failed to store manifest content type")
	}

	// Prune treats a tag missing from the list as unreferenced content, so the
	// push fails and the client retries it.
	if err := s.updateTagsList(name, reference); err != nil {
		return fmt.Errorf("failed to update tags list: %w", err)
	}

	// Mirror tag-addressed manifests under their content digest so
	// digest-addressed pulls (the pinned deploy path) resolve.
	if !validation.IsDigest(reference) {
		digest := fmt.Sprintf("sha256:%x", sha256.Sum256(data))
		if digest != reference {
			if err := s.putManifestByDigest(name, digest, contentType, data); err != nil {
				s.log.Warn().
					Str(zerowrap.FieldLayer, "adapter").
					Str(zerowrap.FieldAdapter, "filesystem").
					Err(err).
					Str("name", name).
					Str("digest", digest).
					Msg("failed to mirror manifest by digest")
			}
		}
	}

	s.log.Info().
		Str(zerowrap.FieldLayer, "adapter").
		Str(zerowrap.FieldAdapter, "filesystem").
		Str("name", name).
		Str("reference", reference).
		Msg("manifest stored")

	return nil
}

// DeleteManifest removes a manifest.
func (s *ManifestStorage) DeleteManifest(name, reference string) error {
	manifestPath, err := s.getManifestPath(name, reference)
	if err != nil {
		return fmt.Errorf("invalid path: %w", err)
	}

	if err := os.Remove(manifestPath); err != nil {
		if os.IsNotExist(err) {
			return fmt.Errorf("manifest not found: %s/%s", name, reference)
		}
		return fmt.Errorf("failed to delete manifest: %w", err)
	}

	// Delete content type file
	if err := s.deleteManifestContentType(name, reference); err != nil {
		s.log.Warn().
			Str(zerowrap.FieldLayer, "adapter").
			Str(zerowrap.FieldAdapter, "filesystem").
			Err(err).
			Str("name", name).
			Str("reference", reference).
			Msg("failed to delete manifest content type")
	}

	// Remove from tags list
	if err := s.removeFromTagsList(name, reference); err != nil {
		s.log.Warn().
			Str(zerowrap.FieldLayer, "adapter").
			Str(zerowrap.FieldAdapter, "filesystem").
			Err(err).
			Str("name", name).
			Str("reference", reference).
			Msg("failed to update tags list")
	}

	s.log.Info().
		Str(zerowrap.FieldLayer, "adapter").
		Str(zerowrap.FieldAdapter, "filesystem").
		Str("name", name).
		Str("reference", reference).
		Msg("manifest deleted")

	return nil
}

// ListTags returns all tags for a repository.
func (s *ManifestStorage) ListTags(name string) ([]string, error) {
	tagsPath, err := s.getTagsPath(name)
	if err != nil {
		return nil, fmt.Errorf("invalid path: %w", err)
	}

	data, err := os.ReadFile(tagsPath)
	if err != nil {
		if os.IsNotExist(err) {
			return []string{}, nil // No tags file means no tags
		}
		return nil, fmt.Errorf("failed to read tags file: %w", err)
	}

	var tags []string
	if err := json.Unmarshal(data, &tags); err != nil {
		return nil, fmt.Errorf("failed to parse tags file: %w", err)
	}

	return tags, nil
}

// ListTagFiles returns the tags that have a stored manifest file. Content
// type sidecars, digest manifests and temporary files are not tags.
func (s *ManifestStorage) ListTagFiles(name string) ([]string, error) {
	tagsPath, err := s.getTagsPath(name)
	if err != nil {
		return nil, fmt.Errorf("invalid path: %w", err)
	}

	entries, err := os.ReadDir(filepath.Join(filepath.Dir(tagsPath), "manifests"))
	if errors.Is(err, fs.ErrNotExist) {
		return []string{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to read manifests directory: %w", err)
	}

	tags := make([]string, 0, len(entries))
	for _, entry := range entries {
		file := entry.Name()
		if entry.IsDir() || strings.HasSuffix(file, ".contenttype") ||
			validation.IsDigest(file) || validation.ValidateReference(file) != nil {
			continue
		}
		tags = append(tags, file)
	}
	return tags, nil
}

// ListRepositories returns all repository names.
func (s *ManifestStorage) ListRepositories() ([]string, error) {
	reposDir := filepath.Join(s.rootDir, "repositories")

	var repositories []string
	err := filepath.Walk(reposDir, repositoryCollector(reposDir, &repositories))

	if err != nil {
		return nil, fmt.Errorf("failed to list repositories: %w", err)
	}

	return repositories, nil
}

// repositoryCollector appends every directory below reposDir that holds
// manifests. Gordon never removes or renames these directories, so ignoring a
// vanished entry cannot hide a repository, and its blobs, from prune.
func repositoryCollector(reposDir string, repositories *[]string) filepath.WalkFunc {
	return func(path string, info os.FileInfo, err error) error {
		if vanished(reposDir, path, err) {
			return nil
		}
		if err != nil {
			return err
		}

		if info.IsDir() && path != reposDir {
			// Get relative path from repositories directory
			relPath, err := filepath.Rel(reposDir, path)
			if err != nil {
				return err
			}

			// Check if this directory contains manifests
			manifestsDir := filepath.Join(path, "manifests")
			if _, err := os.Stat(manifestsDir); err == nil {
				*repositories = append(*repositories, relPath)
			}
		}

		return nil
	}
}

// GetManifestModTime returns the manifest modification time.
func (s *ManifestStorage) GetManifestModTime(name, reference string) (time.Time, error) {
	manifestPath, err := s.getManifestPath(name, reference)
	if err != nil {
		return time.Time{}, fmt.Errorf("invalid path: %w", err)
	}

	info, err := os.Stat(manifestPath)
	if err != nil {
		if os.IsNotExist(err) {
			return time.Time{}, fmt.Errorf("%w: %s/%s", domain.ErrManifestNotFound, name, reference)
		}
		return time.Time{}, fmt.Errorf("failed to stat manifest: %w", err)
	}

	return info.ModTime(), nil
}

// Helper methods for path generation with security validation

func (s *ManifestStorage) getManifestPath(name, reference string) (string, error) {
	// Validate name to prevent path traversal (defense in depth)
	if strings.Contains(name, "..") || strings.Contains(reference, "..") {
		return "", fmt.Errorf("path traversal not allowed")
	}
	if _, err := validation.ValidatePath(name); err != nil {
		return "", fmt.Errorf("invalid repository name: %w", err)
	}
	if _, err := validation.ValidatePath(reference); err != nil {
		return "", fmt.Errorf("invalid reference: %w", err)
	}

	path := filepath.Join(s.rootDir, "repositories", name, "manifests", reference)

	// Verify the path stays within root directory
	if err := validation.ValidatePathWithinRoot(s.rootDir, path); err != nil {
		return "", fmt.Errorf("path validation failed: %w", err)
	}

	return path, nil
}

func (s *ManifestStorage) getManifestContentTypePath(name, reference string) (string, error) {
	manifestPath, err := s.getManifestPath(name, reference)
	if err != nil {
		return "", err
	}
	return manifestPath + ".contenttype", nil
}

func (s *ManifestStorage) getTagsPath(name string) (string, error) {
	// Validate name to prevent path traversal
	if _, err := validation.ValidatePath(name); err != nil {
		return "", fmt.Errorf("invalid repository name: %w", err)
	}

	path := filepath.Join(s.rootDir, "repositories", name, "tags.json")

	// Verify the path stays within root directory
	if err := validation.ValidatePathWithinRoot(s.rootDir, path); err != nil {
		return "", fmt.Errorf("path validation failed: %w", err)
	}

	return path, nil
}

// Content type helpers

func (s *ManifestStorage) getManifestContentType(name, reference string) (string, error) {
	contentTypePath, err := s.getManifestContentTypePath(name, reference)
	if err != nil {
		return "", err
	}
	data, err := os.ReadFile(contentTypePath)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

func (s *ManifestStorage) putManifestContentType(name, reference, contentType string) error {
	contentTypePath, err := s.getManifestContentTypePath(name, reference)
	if err != nil {
		return err
	}
	return writeFileAtomic(contentTypePath, []byte(contentType))
}

// putManifestByDigest mirrors one manifest under its content digest so
// digest-addressed pulls resolve.
func (s *ManifestStorage) putManifestByDigest(name, digest, contentType string, data []byte) error {
	manifestPath, err := s.getManifestPath(name, digest)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(manifestPath), 0750); err != nil {
		return fmt.Errorf("failed to create manifest directory: %w", err)
	}
	if err := writeFileAtomic(manifestPath, data); err != nil {
		return fmt.Errorf("failed to write digest manifest: %w", err)
	}
	return s.putManifestContentType(name, digest, contentType)
}

func (s *ManifestStorage) deleteManifestContentType(name, reference string) error {
	contentTypePath, err := s.getManifestContentTypePath(name, reference)
	if err != nil {
		return err
	}
	err = os.Remove(contentTypePath)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// Tags management helpers

// filterOutDigests removes digest entries from a tag list.
func filterOutDigests(tags []string) []string {
	filtered := make([]string, 0, len(tags))
	for _, tag := range tags {
		if !validation.IsDigest(tag) {
			filtered = append(filtered, tag)
		}
	}
	return filtered
}

func (s *ManifestStorage) updateTagsList(name, reference string) error {
	if validation.IsDigest(reference) {
		return nil
	}
	s.tagsMu.Lock()
	defer s.tagsMu.Unlock()

	tags, err := s.ListTags(name)
	if err != nil {
		return err
	}

	tags = filterOutDigests(tags)

	// Add tag if not already present
	for _, tag := range tags {
		if tag == reference {
			return nil // Already exists
		}
	}

	tags = append(tags, reference)
	return s.saveTagsList(name, tags)
}

func (s *ManifestStorage) removeFromTagsList(name, reference string) error {
	s.tagsMu.Lock()
	defer s.tagsMu.Unlock()

	tags, err := s.ListTags(name)
	if err != nil {
		return err
	}

	tags = filterOutDigests(tags)

	// Remove tag if present
	var newTags []string
	for _, tag := range tags {
		if tag != reference {
			newTags = append(newTags, tag)
		}
	}

	return s.saveTagsList(name, newTags)
}

func (s *ManifestStorage) saveTagsList(name string, tags []string) error {
	tagsPath, err := s.getTagsPath(name)
	if err != nil {
		return fmt.Errorf("invalid path: %w", err)
	}

	// Create directory if it doesn't exist
	if err := os.MkdirAll(filepath.Dir(tagsPath), 0750); err != nil {
		return fmt.Errorf("failed to create tags directory: %w", err)
	}

	data, err := json.Marshal(tags)
	if err != nil {
		return fmt.Errorf("failed to marshal tags: %w", err)
	}

	if err := writeFileAtomic(tagsPath, data); err != nil {
		return fmt.Errorf("failed to write tags file: %w", err)
	}

	return nil
}
