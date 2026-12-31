package registrypush

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/tarball"
	"github.com/moby/moby/client"
)

// DefaultChunkSize is 50MB - safely under Cloudflare's 100MB per-request limit
// and Gordon's default max_blob_chunk_size of 95MB.
const DefaultChunkSize = 50 * 1024 * 1024

const defaultHTTPTimeout = 5 * time.Minute

// ImageSource provides a v1.Image for a given ref.
// The default reads from the local Docker/Podman daemon.
// Override with WithImageSource for testing.
type ImageSource func(ctx context.Context, ref string) (v1.Image, error)

// Pusher uploads container images to a registry using chunked blob uploads.
type Pusher struct {
	chunkSize   int64
	timeout     time.Duration
	transport   http.RoundTripper
	insecureTLS bool
	plainHTTP   bool
	tlsOnly     bool
	imageSource func(ctx context.Context, ref string) (v1.Image, func(), error)
	cleanupFn   func()
	progress    io.Writer
	authHeader  string
}

// Option configures a Pusher.
type Option func(*Pusher)

// WithChunkSize sets the maximum size of each blob upload chunk.
func WithChunkSize(size int64) Option {
	return func(p *Pusher) { p.chunkSize = size }
}

// WithTransport sets a custom HTTP transport (for testing).
func WithTransport(t http.RoundTripper) Option {
	return func(p *Pusher) { p.transport = t }
}

// WithTimeout sets the HTTP client timeout for registry operations.
func WithTimeout(d time.Duration) Option {
	return func(p *Pusher) { p.timeout = d }
}

// WithInsecureTLS disables TLS certificate verification for registry requests.
// This is ignored when a custom transport is provided via WithTransport.
func WithInsecureTLS(insecure bool) Option {
	return func(p *Pusher) { p.insecureTLS = insecure }
}

// WithPlainHTTP forces the registry base URL to use http:// instead of
// https://. This is independent from WithInsecureTLS, which only disables
// TLS certificate verification while still using https://.
func WithPlainHTTP(plain bool) Option {
	return func(p *Pusher) { p.plainHTTP = plain }
}

// ErrInsecureTransport reports a push that TLS-only mode refuses: a
// plaintext registry URL or a redirect answer.
var ErrInsecureTransport = errors.New("refusing to send registry credentials")

// WithTLSOnly restricts every registry request to https:// and refuses
// redirects, so credentials that must never travel in plaintext reach only
// the registry host itself. It conflicts with WithPlainHTTP.
func WithTLSOnly(tlsOnly bool) Option {
	return func(p *Pusher) { p.tlsOnly = tlsOnly }
}

// WithImageSource overrides the default daemon-based image reader.
func WithImageSource(src ImageSource) Option {
	return func(p *Pusher) {
		p.imageSource = func(ctx context.Context, ref string) (v1.Image, func(), error) {
			img, err := src(ctx, ref)
			return img, nil, err
		}
	}
}

// WithImageCleanup sets a function called after Push completes to clean up
// resources created by the image source (e.g., temp tar files).
func WithImageCleanup(fn func()) Option {
	return func(p *Pusher) { p.cleanupFn = fn }
}

// WithProgress sets a writer for progress messages.
func WithProgress(w io.Writer) Option {
	return func(p *Pusher) { p.progress = w }
}

// WithAuth sets an explicit Authorization header value (e.g. "Bearer <token>")
// to use for all registry requests. When set, the Docker credential keychain
// is not consulted. This is useful when a pre-computed token is available
// without requiring a local docker login.
func WithAuth(header string) Option {
	return func(p *Pusher) { p.authHeader = header }
}

// New creates a Pusher with the given options.
func New(opts ...Option) *Pusher {
	p := &Pusher{chunkSize: DefaultChunkSize, timeout: defaultHTTPTimeout}
	for _, o := range opts {
		o(p)
	}
	if p.transport == nil {
		if p.insecureTLS {
			p.transport = insecureTransport()
		} else {
			p.transport = http.DefaultTransport
		}
	}
	if p.imageSource == nil {
		p.imageSource = func(ctx context.Context, ref string) (v1.Image, func(), error) {
			return defaultImageSourceWithCleanup(ctx, ref)
		}
	}
	return p
}

// Push reads a local image (by ref) from the Docker/Podman daemon and uploads
// it to the registry encoded in the ref, using chunked blob uploads.
//
// The ref must be fully qualified: registry.example.com/name:tag.
// Push returns the server's Docker-Content-Digest for that tag's manifest PUT.
// A missing or malformed digest is an error; no local digest is substituted.
func (p *Pusher) Push(ctx context.Context, ref string) (string, error) {
	parsedRef, err := name.ParseReference(ref)
	if err != nil {
		return "", fmt.Errorf("failed to parse image ref %s: %w", ref, err)
	}

	tag, ok := parsedRef.(name.Tag)
	if !ok {
		return "", fmt.Errorf("image ref %s must include a tag", ref)
	}
	if p.tlsOnly && p.plainHTTP {
		return "", fmt.Errorf("%w to %s over http: TLS-only mode requires an https registry", ErrInsecureTransport, parsedRef.Context().RegistryStr())
	}

	var authHeader string
	if p.authHeader != "" {
		authHeader = p.authHeader
	} else {
		var resolveErr error
		authHeader, resolveErr = resolveAuthHeader(parsedRef)
		if resolveErr != nil {
			return "", resolveErr
		}
	}

	img, sourceCleanup, err := p.imageSource(ctx, ref)
	if err != nil {
		return "", err
	}
	userCleanup := p.cleanupFn
	switch {
	case sourceCleanup != nil && userCleanup != nil:
		defer func() {
			sourceCleanup()
			userCleanup()
		}()
	case sourceCleanup != nil:
		defer sourceCleanup()
	case userCleanup != nil:
		defer userCleanup()
	}

	baseURL := p.registryBaseURL(parsedRef.Context().RegistryStr())
	repo := parsedRef.Context().RepositoryStr()

	if err := p.uploadImageLayers(ctx, img, baseURL, repo, authHeader); err != nil {
		return "", err
	}

	if err := p.uploadImageConfig(ctx, img, baseURL, repo, authHeader); err != nil {
		return "", err
	}

	return p.uploadManifest(ctx, baseURL, repo, tag.Identifier(), img, authHeader)
}

// UploadBlob uploads a single blob to the registry using chunked uploads.
// If the blob already exists, it is skipped.
func (p *Pusher) UploadBlob(ctx context.Context, baseURL, repo, digest string, size int64, content io.Reader, auth string) error {
	if err := p.checkBlobExists(ctx, baseURL, repo, digest, auth); err == nil {
		return nil
	} else if err != errBlobMissing {
		return err
	}

	uploadURL, err := p.startBlobUpload(ctx, baseURL, repo, auth)
	if err != nil {
		return err
	}

	chunks := chunkCount(size, p.chunkSize)
	if p.progress != nil {
		if _, err := fmt.Fprintf(p.progress, "Uploading blob %s (%d bytes, %d chunks)\n", digest, size, chunks); err != nil {
			return fmt.Errorf("failed to write upload progress: %w", err)
		}
	}

	uploadURL, err = p.uploadBlobChunks(ctx, baseURL, uploadURL, content, auth)
	if err != nil {
		return err
	}

	return p.finalizeBlobUpload(ctx, baseURL, uploadURL, digest, auth)
}

// defaultImageSourceWithCleanup reads an image from the local Docker/Podman daemon.
func defaultImageSourceWithCleanup(ctx context.Context, ref string) (v1.Image, func(), error) {
	cli, err := client.New(client.FromEnv)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to create Docker client: %w", err)
	}
	defer cli.Close()

	tag, err := name.NewTag(ref)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to parse image ref %s: %w", ref, err)
	}

	rc, err := cli.ImageSave(ctx, []string{ref})
	if err != nil {
		return nil, nil, fmt.Errorf("failed to export image %s: %w", ref, err)
	}

	tmpFile, err := os.CreateTemp("", "gordon-push-*.tar")
	if err != nil {
		if closeErr := rc.Close(); closeErr != nil {
			return nil, nil, fmt.Errorf("failed to create temp file for image export: %w (also failed to close image export stream: %v)", err, closeErr)
		}
		return nil, nil, fmt.Errorf("failed to create temp file for image export: %w", err)
	}
	tmpPath := tmpFile.Name()

	if _, err := io.Copy(tmpFile, rc); err != nil {
		if closeErr := rc.Close(); closeErr != nil {
			_ = tmpFile.Close()
			_ = os.Remove(tmpPath)
			return nil, nil, fmt.Errorf("failed to write image tar to temp file: %w (also failed to close image export stream: %v)", err, closeErr)
		}
		if closeErr := tmpFile.Close(); closeErr != nil {
			_ = os.Remove(tmpPath)
			return nil, nil, fmt.Errorf("failed to write image tar to temp file: %w (also failed to close temp file: %v)", err, closeErr)
		}
		if removeErr := os.Remove(tmpPath); removeErr != nil {
			return nil, nil, fmt.Errorf("failed to write image tar to temp file: %w (also failed to remove temp file %s: %v)", err, tmpPath, removeErr)
		}
		return nil, nil, fmt.Errorf("failed to write image tar to temp file: %w", err)
	}
	if err := rc.Close(); err != nil {
		_ = tmpFile.Close()
		_ = os.Remove(tmpPath)
		return nil, nil, fmt.Errorf("failed to close image export stream: %w", err)
	}
	if err := tmpFile.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return nil, nil, fmt.Errorf("failed to close temp file %s: %w", tmpPath, err)
	}

	img, err := tarball.ImageFromPath(tmpPath, &tag)
	if err != nil {
		_ = os.Remove(tmpPath)
		return nil, nil, fmt.Errorf("failed to parse image tar for %s: %w", ref, err)
	}
	cleanup := func() { _ = os.Remove(tmpPath) }
	return img, cleanup, nil
}

func (p *Pusher) uploadImageLayers(ctx context.Context, img v1.Image, baseURL, repo, auth string) error {
	layers, err := img.Layers()
	if err != nil {
		return fmt.Errorf("failed to read image layers: %w", err)
	}

	for _, layer := range layers {
		if err := p.uploadLayer(ctx, baseURL, repo, layer, auth); err != nil {
			return err
		}
	}

	return nil
}

func (p *Pusher) uploadLayer(ctx context.Context, baseURL, repo string, layer v1.Layer, auth string) error {
	digest, err := layer.Digest()
	if err != nil {
		return fmt.Errorf("failed to get layer digest: %w", err)
	}

	size, err := layer.Size()
	if err != nil {
		return fmt.Errorf("failed to get layer size for %s: %w", digest, err)
	}

	content, err := layer.Compressed()
	if err != nil {
		return fmt.Errorf("failed to read layer %s: %w", digest, err)
	}
	defer content.Close()

	if err := p.UploadBlob(ctx, baseURL, repo, digest.String(), size, content, auth); err != nil {
		return fmt.Errorf("failed to upload layer %s: %w", digest, err)
	}

	return nil
}

func (p *Pusher) uploadImageConfig(ctx context.Context, img v1.Image, baseURL, repo, auth string) error {
	config, err := img.RawConfigFile()
	if err != nil {
		return fmt.Errorf("failed to read image config: %w", err)
	}

	digest := fmt.Sprintf("sha256:%x", sha256.Sum256(config))
	if err := p.UploadBlob(ctx, baseURL, repo, digest, int64(len(config)), bytesReader(config), auth); err != nil {
		return fmt.Errorf("failed to upload image config %s: %w", digest, err)
	}

	return nil
}

func (p *Pusher) uploadManifest(ctx context.Context, baseURL, repo, tag string, img v1.Image, auth string) (string, error) {
	manifest, err := img.RawManifest()
	if err != nil {
		return "", fmt.Errorf("failed to read image manifest: %w", err)
	}

	mediaType, err := img.MediaType()
	if err != nil {
		return "", fmt.Errorf("failed to read image media type: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPut, fmt.Sprintf("%s/v2/%s/manifests/%s", baseURL, repo, tag), bytesReader(manifest))
	if err != nil {
		return "", fmt.Errorf("failed to create manifest upload request: %w", err)
	}
	setScopedAuth(req, auth, baseURL)
	req.Header.Set("Content-Type", string(mediaType))
	req.ContentLength = int64(len(manifest))

	resp, err := p.httpClient().Do(req)
	if err != nil {
		return "", fmt.Errorf("failed to upload manifest: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusCreated {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return "", fmt.Errorf("manifest upload returned status %d: %s", resp.StatusCode, string(body))
	}

	digest := resp.Header.Get("Docker-Content-Digest")
	if _, err := v1.NewHash(digest); err != nil {
		return "", fmt.Errorf("invalid manifest Docker-Content-Digest %q: %w", digest, err)
	}
	return digest, nil
}

func resolveAuthHeader(ref name.Reference) (string, error) {
	authenticator, err := authn.DefaultKeychain.Resolve(ref.Context().Registry)
	if err != nil {
		return "", fmt.Errorf("failed to resolve registry credentials for %s: %w", ref.Context().RegistryStr(), err)
	}

	authConfig, err := authenticator.Authorization()
	if err != nil {
		return "", fmt.Errorf("failed to authorize for registry %s: %w", ref.Context().RegistryStr(), err)
	}

	if authConfig == nil {
		return "", nil
	}

	if authConfig.RegistryToken != "" {
		return "Bearer " + authConfig.RegistryToken, nil
	}

	if authConfig.Auth != "" {
		return "Basic " + authConfig.Auth, nil
	}

	if authConfig.Username != "" || authConfig.Password != "" {
		encoded := base64.StdEncoding.EncodeToString([]byte(authConfig.Username + ":" + authConfig.Password))
		return "Basic " + encoded, nil
	}

	return "", nil
}

func (p *Pusher) registryBaseURL(host string) string {
	if p.tlsOnly {
		return "https://" + host
	}
	if p.plainHTTP {
		return "http://" + host
	}
	if strings.HasPrefix(host, "localhost:") || strings.HasPrefix(host, "127.0.0.1:") || host == "localhost" || host == "127.0.0.1" {
		return "http://" + host
	}
	return "https://" + host
}

var errBlobMissing = errors.New("blob missing")

func (p *Pusher) checkBlobExists(ctx context.Context, baseURL, repo, digest, auth string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, fmt.Sprintf("%s/v2/%s/blobs/%s", baseURL, repo, digest), nil)
	if err != nil {
		return fmt.Errorf("failed to create blob HEAD request: %w", err)
	}
	setScopedAuth(req, auth, baseURL)

	resp, err := p.httpClient().Do(req)
	if err != nil {
		return fmt.Errorf("failed to check blob existence: %w", err)
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusOK:
		return nil
	case http.StatusNotFound:
		return errBlobMissing
	default:
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return fmt.Errorf("blob existence check returned status %d: %s", resp.StatusCode, string(body))
	}
}

func (p *Pusher) startBlobUpload(ctx context.Context, baseURL, repo, auth string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, fmt.Sprintf("%s/v2/%s/blobs/uploads/", baseURL, repo), nil)
	if err != nil {
		return "", fmt.Errorf("failed to create blob upload start request: %w", err)
	}
	setScopedAuth(req, auth, baseURL)

	resp, err := p.httpClient().Do(req)
	if err != nil {
		return "", fmt.Errorf("failed to start blob upload: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusAccepted {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return "", fmt.Errorf("blob upload start returned status %d: %s", resp.StatusCode, string(body))
	}

	location, err := resolveLocation(baseURL, resp.Header.Get("Location"))
	if err != nil {
		return "", fmt.Errorf("failed to resolve blob upload location: %w", err)
	}

	return location, nil
}

func (p *Pusher) uploadBlobChunks(ctx context.Context, baseURL, uploadURL string, content io.Reader, auth string) (string, error) {
	buffer := make([]byte, p.chunkSize)
	offset := int64(0)

	for {
		readBytes, err := io.ReadFull(io.LimitReader(content, p.chunkSize), buffer)
		if err == io.EOF {
			return uploadURL, nil
		}
		if err != nil && err != io.ErrUnexpectedEOF {
			return "", fmt.Errorf("failed to read blob chunk: %w", err)
		}

		nextURL, patchErr := p.uploadBlobChunk(ctx, baseURL, uploadURL, buffer[:readBytes], offset, auth)
		if patchErr != nil {
			return "", patchErr
		}

		uploadURL = nextURL
		offset += int64(readBytes)

		if err == io.ErrUnexpectedEOF {
			return uploadURL, nil
		}
	}
}

func (p *Pusher) uploadBlobChunk(ctx context.Context, baseURL, uploadURL string, chunk []byte, offset int64, auth string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPatch, uploadURL, bytesReader(chunk))
	if err != nil {
		return "", fmt.Errorf("failed to create blob chunk request: %w", err)
	}
	setScopedAuth(req, auth, baseURL)
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("Content-Range", fmt.Sprintf("%d-%d", offset, offset+int64(len(chunk))-1))
	req.ContentLength = int64(len(chunk))

	resp, err := p.httpClient().Do(req)
	if err != nil {
		return "", fmt.Errorf("failed to upload blob chunk: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusAccepted {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return "", fmt.Errorf("blob chunk upload returned status %d: %s", resp.StatusCode, string(body))
	}

	nextURL, err := resolveLocation(uploadURL, resp.Header.Get("Location"))
	if err != nil {
		return "", fmt.Errorf("failed to resolve next blob upload location: %w", err)
	}

	return nextURL, nil
}

func (p *Pusher) finalizeBlobUpload(ctx context.Context, baseURL, uploadURL, digest, auth string) error {
	parsedURL, err := url.Parse(uploadURL)
	if err != nil {
		return fmt.Errorf("failed to parse blob upload location: %w", err)
	}

	query := parsedURL.Query()
	query.Set("digest", digest)
	parsedURL.RawQuery = query.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodPut, parsedURL.String(), nil)
	if err != nil {
		return fmt.Errorf("failed to create blob finalize request: %w", err)
	}
	setScopedAuth(req, auth, baseURL)

	resp, err := p.httpClient().Do(req)
	if err != nil {
		return fmt.Errorf("failed to finalize blob upload: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusCreated {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return fmt.Errorf("blob upload finalize returned status %d: %s", resp.StatusCode, string(body))
	}

	return nil
}

func (p *Pusher) httpClient() *http.Client {
	client := &http.Client{Transport: p.transport, Timeout: p.timeout, CheckRedirect: sameOriginRedirect}
	if p.tlsOnly {
		client.Transport = tlsOnlyTransport{next: p.transport}
		client.CheckRedirect = func(req *http.Request, _ []*http.Request) error {
			return fmt.Errorf("%w: the registry answered with a redirect to %s://%s; redirects are not followed", ErrInsecureTransport, req.URL.Scheme, req.URL.Host)
		}
	}
	return client
}

// ErrCrossOriginRedirect is returned when the registry redirects a request to
// another origin.
var ErrCrossOriginRedirect = errors.New("refusing to follow a registry redirect to another origin")

// sameOriginRedirect follows redirects only within the original scheme, host
// and port, or from http to https on the same host: net/http would forward the Authorization header to subdomains and
// to plain HTTP on the same host.
func sameOriginRedirect(req *http.Request, via []*http.Request) error {
	from, to := via[0].URL, req.URL
	upgrade := from.Scheme == "http" && to.Scheme == "https" && from.Hostname() == to.Hostname()
	if !upgrade && (to.Scheme != from.Scheme || to.Host != from.Host) {
		return fmt.Errorf("%w: %s://%s", ErrCrossOriginRedirect, req.URL.Scheme, req.URL.Host)
	}
	if len(via) >= 10 {
		return errors.New("stopped after 10 redirects")
	}
	return nil
}

// tlsOnlyTransport refuses any request that is not https before it is sent.
type tlsOnlyTransport struct {
	next http.RoundTripper
}

func (t tlsOnlyTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Scheme != "https" {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, fmt.Errorf("%w to %s over %s", ErrInsecureTransport, req.URL.Host, req.URL.Scheme)
	}
	return t.next.RoundTrip(req)
}

// setScopedAuth attaches the auth header only if the request URL matches the
// registry origin (scheme + host). This prevents credential leakage if a
// redirect somehow escapes origin pinning.
func setScopedAuth(req *http.Request, auth, registryOrigin string) {
	if auth == "" {
		return
	}
	origin, err := url.Parse(registryOrigin)
	if err != nil {
		return
	}
	if req.URL.Scheme != origin.Scheme || req.URL.Host != origin.Host {
		return
	}
	req.Header.Set("Authorization", auth)
}

func resolveLocation(baseURL, location string) (string, error) {
	if location == "" {
		return "", fmt.Errorf("missing Location header")
	}

	base, err := url.Parse(baseURL)
	if err != nil {
		return "", err
	}

	ref, err := url.Parse(location)
	if err != nil {
		return "", err
	}

	resolved := base.ResolveReference(ref)

	if resolved.Scheme != base.Scheme || resolved.Host != base.Host {
		return "", fmt.Errorf("registry returned cross-origin Location %q (expected %s://%s)", location, base.Scheme, base.Host)
	}

	return resolved.String(), nil
}

func chunkCount(size, chunkSize int64) int64 {
	if size == 0 || chunkSize <= 0 {
		return 0
	}
	return (size + chunkSize - 1) / chunkSize
}

func insecureTransport() http.RoundTripper {
	var transport *http.Transport
	if t, ok := http.DefaultTransport.(*http.Transport); ok {
		transport = t.Clone()
	} else {
		transport = &http.Transport{}
	}
	if transport.TLSClientConfig == nil {
		transport.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12}
	}
	//nolint:gosec // Explicit CLI opt-in via --insecure for self-signed/private cert deployments.
	transport.TLSClientConfig.InsecureSkipVerify = true
	return transport
}

func bytesReader(chunk []byte) io.Reader {
	return bytes.NewReader(chunk)
}
