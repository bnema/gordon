package manifest

import "encoding/json"

// Media types of the manifests Gordon stores and garbage-collects.
const (
	MediaTypeDockerManifest     = "application/vnd.docker.distribution.manifest.v2+json"
	MediaTypeDockerManifestList = "application/vnd.docker.distribution.manifest.list.v2+json"
	MediaTypeOCIManifest        = "application/vnd.oci.image.manifest.v1+json"
	MediaTypeOCIImageIndex      = "application/vnd.oci.image.index.v1+json"
)

// References is the content one manifest refers to. Push validation and
// garbage collection share it: content that one of them ignores could be
// deleted while a stored manifest still needs it.
type References struct {
	// MediaType is the declared media type, or the one inferred from the
	// document shape. Empty when neither is known.
	MediaType string
	// Declared reports whether the document names its media type itself.
	Declared bool
	// Blobs are the config, layer and blob digests, in document order.
	Blobs []string
	// Children are the manifests[] entries, followed by the subject.
	Children []Child
}

// Child is one manifest referenced by another manifest.
type Child struct {
	Digest string
	// IndexEntry is true for a manifests[] entry, false for a subject.
	IndexEntry bool
	// Platform describes the entry, e.g. linux/amd64 or attestation.
	Platform string
}

// Supported reports whether the reference set can be trusted to be complete.
func (r References) Supported() bool {
	return r.MediaType == MediaTypeDockerManifest || r.MediaType == MediaTypeOCIManifest || r.IsIndex()
}

// IsIndex reports whether the document is a multi-platform index.
func (r References) IsIndex() bool {
	return r.MediaType == MediaTypeDockerManifestList || r.MediaType == MediaTypeOCIImageIndex
}

// ParseReferences parses the references of one manifest document.
func ParseReferences(data []byte) (References, error) {
	type descriptor struct {
		Digest string `json:"digest"`
	}
	var document struct {
		MediaType     string               `json:"mediaType"`
		SchemaVersion int                  `json:"schemaVersion"`
		Config        descriptor           `json:"config"`
		Layers        []descriptor         `json:"layers"`
		Blobs         []descriptor         `json:"blobs"`
		Manifests     []ManifestDescriptor `json:"manifests"`
		Subject       *descriptor          `json:"subject"`
	}
	if err := json.Unmarshal(data, &document); err != nil {
		return References{}, err
	}

	refs := References{MediaType: document.MediaType, Declared: document.MediaType != ""}
	for _, blob := range append(append([]descriptor{document.Config}, document.Layers...), document.Blobs...) {
		if blob.Digest != "" {
			refs.Blobs = append(refs.Blobs, blob.Digest)
		}
	}
	for _, child := range document.Manifests {
		if child.Digest != "" {
			refs.Children = append(refs.Children, Child{Digest: child.Digest, IndexEntry: true, Platform: child.describe()})
		}
	}
	if document.Subject != nil && document.Subject.Digest != "" {
		refs.Children = append(refs.Children, Child{Digest: document.Subject.Digest})
	}

	if refs.MediaType == "" {
		// Older clients omit mediaType. Infer from the shape: a document
		// with manifests is an index, one with a config or layers is a
		// manifest. Anything else is unsupported.
		switch {
		case document.Manifests != nil:
			refs.MediaType = MediaTypeOCIImageIndex
		case document.Config.Digest != "" || len(document.Layers) > 0:
			refs.MediaType = MediaTypeOCIManifest
		}
	}
	return refs, nil
}

// describe renders the platform of an index entry for operator output.
func (d ManifestDescriptor) describe() string {
	if kind := d.Annotations["vnd.docker.reference.type"]; kind != "" {
		return kind
	}
	if d.Platform == nil || d.Platform.OS == "" {
		return ""
	}
	platform := d.Platform.OS + "/" + d.Platform.Architecture
	if d.Platform.Variant != "" {
		platform += "/" + d.Platform.Variant
	}
	return platform
}
