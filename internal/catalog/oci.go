package catalog

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	// MediaTypeOCIManifest is the standard OCI Image Manifest v1 media type.
	MediaTypeOCIManifest = "application/vnd.oci.image.manifest.v1+json"
	// MediaTypeOCIEmptyConfig is the standard OCI empty config media type.
	MediaTypeOCIEmptyConfig = "application/vnd.oci.empty.v1+json"
	// MediaTypeCatalogArtifact is the OCI artifactType for FaberOps catalog bundles.
	MediaTypeCatalogArtifact = "application/vnd.faberops.catalog.v1"
	// MediaTypeCatalogIndex is the OCI layer media type for catalog index.json blobs.
	MediaTypeCatalogIndex = "application/vnd.faberops.catalog.index.v1+json"
	// MediaTypeCatalogBundleTarGz is the OCI layer media type for gzipped catalog tarballs.
	MediaTypeCatalogBundleTarGz = "application/vnd.faberops.catalog.bundle.v1.tar+gzip"

	defaultOCITimeout       = 30 * time.Second
	defaultMaxBlobBytes     = 32 << 20 // 32 MiB
	defaultMaxUnpackedBytes = 64 << 20 // 64 MiB
	defaultMaxTarFiles      = 2000
	ociUserAgent            = "faber-catalog/2.0"
)

var (
	// ErrSSRFBlocked is returned when an OCI registry or token host resolves to a blocked network address.
	ErrSSRFBlocked = errors.New("catalog: oci connection to blocked network address")
	// ErrDigestMismatch is returned when downloaded OCI bytes do not match their expected sha256 digest.
	ErrDigestMismatch = errors.New("catalog: oci digest verification failed")
	// ErrBundleTooLarge is returned when an OCI blob or extracted archive exceeds configured safety limits.
	ErrBundleTooLarge = errors.New("catalog: oci bundle exceeds safety size limit")
)

// RegistryAuth configures optional OCI registry authentication credentials.
type RegistryAuth struct {
	Username    string `json:"username,omitempty"`
	Password    string `json:"password,omitempty"`
	BearerToken string `json:"bearerToken,omitempty"`
}

// OCIOptions configures the SSRF-guarded OCI v2 registry client.
type OCIOptions struct {
	Timeout                time.Duration
	MaxBlobBytes           int64
	MaxUnpackedBytes       int64
	Auth                   RegistryAuth
	TLSConfig              *tls.Config
	AllowPrivateRegistries bool
	AllowLoopback          bool
	AllowPlainHTTP         bool
}

// OCIRef represents a parsed OCI artifact reference.
type OCIRef struct {
	Raw        string
	Registry   string
	Repository string
	Tag        string
	Digest     string
	Fragment   string // Optional "#<category>/<name>" selector within a full bundle
}

// Reference returns the tag or digest reference used in /v2/<repo>/manifests/<ref>.
func (r OCIRef) Reference() string {
	if r.Digest != "" {
		return r.Digest
	}
	if r.Tag != "" {
		return r.Tag
	}
	return "latest"
}

// String formats the OCI reference cleanly with an oci:// scheme.
func (r OCIRef) String() string {
	base := fmt.Sprintf("oci://%s/%s", r.Registry, r.Repository)
	if r.Tag != "" {
		base += ":" + r.Tag
	}
	if r.Digest != "" {
		base += "@" + r.Digest
	}
	return base
}

// ParseOCIRef parses an OCI reference such as
// "oci://ghcr.io/faberops/catalog:v1.7.0",
// "ghcr.io/faberops/catalog/recipes/flux-failure-fixer:1.0.0@sha256:...", or
// "127.0.0.1:5000/org/catalog:latest".
func ParseOCIRef(raw string) (OCIRef, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return OCIRef{}, errors.New("catalog: empty OCI reference")
	}
	if strings.ContainsAny(s, " \t\n\r") {
		return OCIRef{}, fmt.Errorf("catalog: OCI reference %q contains whitespace", raw)
	}

	var fragment string
	if before, after, ok := strings.Cut(s, "#"); ok {
		s = before
		fragment = NormalizePackID(after)
	}

	if strings.Contains(s, "://") {
		if !strings.HasPrefix(strings.ToLower(s), "oci://") {
			return OCIRef{}, fmt.Errorf("catalog: unsupported OCI scheme in %q", raw)
		}
		s = s[len("oci://"):]
	}

	slashIdx := strings.IndexByte(s, '/')
	if slashIdx <= 0 || slashIdx == len(s)-1 {
		return OCIRef{}, fmt.Errorf("catalog: OCI reference %q must include registry and repository", raw)
	}
	registry := s[:slashIdx]
	rest := s[slashIdx+1:]
	if strings.Contains(registry, "@") {
		return OCIRef{}, fmt.Errorf("catalog: OCI registry host %q must not embed credentials", registry)
	}

	var digest string
	if before, after, ok := strings.Cut(rest, "@"); ok {
		rest = before
		digest = strings.TrimSpace(after)
		if !strings.HasPrefix(digest, "sha256:") || len(digest) != len("sha256:")+64 {
			return OCIRef{}, fmt.Errorf("catalog: invalid OCI digest %q in %q", digest, raw)
		}
	}

	var tag string
	if colonIdx := strings.LastIndexByte(rest, ':'); colonIdx >= 0 {
		tag = rest[colonIdx+1:]
		rest = rest[:colonIdx]
		if tag == "" || strings.Contains(tag, "/") {
			return OCIRef{}, fmt.Errorf("catalog: invalid OCI tag in %q", raw)
		}
	}

	repo := strings.Trim(rest, "/")
	if repo == "" || strings.Contains(repo, "..") {
		return OCIRef{}, fmt.Errorf("catalog: invalid OCI repository %q in %q", repo, raw)
	}
	if tag == "" && digest == "" {
		tag = "latest"
	}

	return OCIRef{
		Raw:        raw,
		Registry:   registry,
		Repository: repo,
		Tag:        tag,
		Digest:     digest,
		Fragment:   fragment,
	}, nil
}

// PushResult summarizes an OCI artifact push.
type PushResult struct {
	Ref       string `json:"ref"`
	Digest    string `json:"digest"`
	SizeBytes int64  `json:"sizeBytes"`
	PackCount int    `json:"packCount"`
}

// OCIClient is a pure-Go SSRF-guarded OCI Distribution Spec v2 client.
type OCIClient struct {
	httpClient       *http.Client
	defaultAuth      RegistryAuth
	allowPlainHTTP   bool
	maxBlobBytes     int64
	maxUnpackedBytes int64
}

// NewOCIClient constructs an SSRF-guarded OCI v2 registry client.
func NewOCIClient(opts OCIOptions) *OCIClient {
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = defaultOCITimeout
	}
	maxBlob := opts.MaxBlobBytes
	if maxBlob <= 0 {
		maxBlob = defaultMaxBlobBytes
	}
	maxUnpacked := opts.MaxUnpackedBytes
	if maxUnpacked <= 0 {
		maxUnpacked = defaultMaxUnpackedBytes
	}

	return &OCIClient{
		httpClient:       newCatalogGuardedHTTPClient(timeout, opts.AllowPrivateRegistries, opts.AllowLoopback, opts.AllowPlainHTTP, opts.TLSConfig),
		defaultAuth:      opts.Auth,
		allowPlainHTTP:   opts.AllowPlainHTTP,
		maxBlobBytes:     maxBlob,
		maxUnpackedBytes: maxUnpacked,
	}
}

type ociDescriptor struct {
	MediaType   string            `json:"mediaType"`
	Digest      string            `json:"digest"`
	Size        int64             `json:"size"`
	Annotations map[string]string `json:"annotations,omitempty"`
}

type ociManifest struct {
	SchemaVersion int               `json:"schemaVersion"`
	MediaType     string            `json:"mediaType,omitempty"`
	ArtifactType  string            `json:"artifactType,omitempty"`
	Config        ociDescriptor     `json:"config"`
	Layers        []ociDescriptor   `json:"layers"`
	Annotations   map[string]string `json:"annotations,omitempty"`
}

// PullCatalogIndex fetches the catalog index.json from an OCI artifact reference
// and returns the parsed Index along with the verified manifest sha256 digest.
func (c *OCIClient) PullCatalogIndex(ctx context.Context, ociRef string) (*Index, string, error) {
	ref, err := ParseOCIRef(ociRef)
	if err != nil {
		return nil, "", err
	}
	manifest, manifestDigest, err := c.fetchManifest(ctx, ref, c.defaultAuth)
	if err != nil {
		return nil, "", err
	}

	// Fast path: dedicated index.json OCI layer.
	for _, layer := range manifest.Layers {
		if layer.MediaType == MediaTypeCatalogIndex {
			blob, blobErr := c.fetchBlob(ctx, ref, layer.Digest, c.defaultAuth)
			if blobErr != nil {
				return nil, "", blobErr
			}
			idx, parseErr := ParseIndex(blob)
			if parseErr != nil {
				return nil, "", parseErr
			}
			return idx, manifestDigest, nil
		}
	}

	// Fallback: extract index.json (or synthesize from packs) from the tar.gz layer.
	tarLayer, ok := findTarGzLayer(manifest.Layers)
	if !ok {
		return nil, "", fmt.Errorf("catalog: OCI manifest %s has no catalog index or tar.gz layer", ociRef)
	}
	blob, err := c.fetchBlob(ctx, ref, tarLayer.Digest, c.defaultAuth)
	if err != nil {
		return nil, "", err
	}
	files, err := extractTarGz(blob, c.maxUnpackedBytes)
	if err != nil {
		return nil, "", err
	}
	if rawIdx, hasIdx := files["index.json"]; hasIdx {
		idx, parseErr := ParseIndex(rawIdx)
		if parseErr != nil {
			return nil, "", parseErr
		}
		return idx, manifestDigest, nil
	}
	snap, err := snapshotFromArchiveFiles(files, ref.String(), manifestDigest)
	if err != nil {
		return nil, "", err
	}
	return snap.Index, manifestDigest, nil
}

// PullCatalogBundle pulls an entire OCI catalog tar.gz bundle into a Snapshot.
func (c *OCIClient) PullCatalogBundle(ctx context.Context, ociRef string) (*Snapshot, string, error) {
	ref, err := ParseOCIRef(ociRef)
	if err != nil {
		return nil, "", err
	}
	manifest, manifestDigest, err := c.fetchManifest(ctx, ref, c.defaultAuth)
	if err != nil {
		return nil, "", err
	}
	tarLayer, ok := findTarGzLayer(manifest.Layers)
	if !ok {
		return nil, "", fmt.Errorf("catalog: OCI manifest %s has no tar.gz bundle layer", ociRef)
	}
	blob, err := c.fetchBlob(ctx, ref, tarLayer.Digest, c.defaultAuth)
	if err != nil {
		return nil, "", err
	}
	files, err := extractTarGz(blob, c.maxUnpackedBytes)
	if err != nil {
		return nil, "", err
	}
	snap, err := snapshotFromArchiveFiles(files, ref.String(), manifestDigest)
	if err != nil {
		return nil, "", err
	}
	return snap, manifestDigest, nil
}

// PullPack pulls a single catalog pack from an OCI artifact reference. It
// supports both single-pack OCI artifacts (containing pack.yaml + template.yaml
// at the archive root) and full-catalog bundles when ociRef includes a
// "#<category>/<name>" fragment.
func (c *OCIClient) PullPack(ctx context.Context, ociRef string) (*PackBundle, error) {
	ref, err := ParseOCIRef(ociRef)
	if err != nil {
		return nil, err
	}
	manifest, manifestDigest, err := c.fetchManifest(ctx, ref, c.defaultAuth)
	if err != nil {
		return nil, err
	}
	tarLayer, ok := findTarGzLayer(manifest.Layers)
	if !ok {
		return nil, fmt.Errorf("catalog: OCI manifest %s has no tar.gz layer", ociRef)
	}
	blob, err := c.fetchBlob(ctx, ref, tarLayer.Digest, c.defaultAuth)
	if err != nil {
		return nil, err
	}
	files, err := extractTarGz(blob, c.maxUnpackedBytes)
	if err != nil {
		return nil, err
	}

	// Single-pack archive layout: pack.yaml at root.
	if _, hasRootPack := files["pack.yaml"]; hasRootPack {
		bundle, parseErr := bundleFromArchivePrefix(files, "")
		if parseErr != nil {
			return nil, parseErr
		}
		bundle.Source = ref.Registry
		bundle.SourceRef = ref.String()
		bundle.Digest = manifestDigest
		return bundle, nil
	}

	snap, err := snapshotFromArchiveFiles(files, ref.String(), manifestDigest)
	if err != nil {
		return nil, err
	}
	if ref.Fragment != "" {
		b, ok := snap.Get(ref.Fragment)
		if !ok {
			return nil, fmt.Errorf("catalog: pack %q not found in OCI bundle %s", ref.Fragment, ociRef)
		}
		return b, nil
	}
	if len(snap.Bundles) == 1 {
		return snap.Bundles[0].Clone(), nil
	}
	return nil, fmt.Errorf("catalog: OCI bundle %s contains %d packs; specify #<category>/<name> or use PullPackFromBundle", ociRef, len(snap.Bundles))
}

// PullPackFromBundle pulls a full catalog OCI bundle and returns the specified pack ID.
func (c *OCIClient) PullPackFromBundle(ctx context.Context, ociRef, packID string) (*PackBundle, error) {
	snap, _, err := c.PullCatalogBundle(ctx, ociRef)
	if err != nil {
		return nil, err
	}
	b, ok := snap.Get(packID)
	if !ok {
		return nil, fmt.Errorf("catalog: pack %q not found in OCI bundle %s", packID, ociRef)
	}
	return b, nil
}

// PushCatalogBundle packages a local catalog directory (or single pack
// directory) into a deterministic tar.gz OCI artifact layer and pushes it to
// ociRef using standard OCI Distribution Spec v2 blob and manifest endpoints.
func (c *OCIClient) PushCatalogBundle(ctx context.Context, dir, ociRef string, auth RegistryAuth) (*PushResult, error) {
	ref, err := ParseOCIRef(ociRef)
	if err != nil {
		return nil, err
	}
	if auth == (RegistryAuth{}) {
		auth = c.defaultAuth
	}

	cleanDir := filepath.Clean(dir)
	var (
		tarBytes   []byte
		indexBytes []byte
		packCount  int
		kindLabel  = "catalog"
	)

	// Detect single-pack directory vs full catalog repository.
	if _, statErr := os.Stat(filepath.Join(cleanDir, "pack.yaml")); statErr == nil {
		bundle, loadErr := LoadPackDir(cleanDir)
		if loadErr != nil {
			return nil, loadErr
		}
		packCount = 1
		kindLabel = "pack"
		tarBytes, err = archiveDirectoryTarGz(cleanDir, nil)
		if err != nil {
			return nil, err
		}
		idx := BuildIndex(bundle.Pack.Metadata.Name, bundle.Pack.Metadata.Version, []*PackBundle{bundle})
		indexBytes, err = MarshalIndex(idx)
		if err != nil {
			return nil, err
		}
	} else {
		bundles, idx, loadErr := LoadCatalogDir(cleanDir)
		if loadErr != nil {
			return nil, loadErr
		}
		packCount = len(bundles)
		if ref.Tag != "" {
			idx.Version = ref.Tag
		}
		indexBytes, err = MarshalIndex(idx)
		if err != nil {
			return nil, err
		}
		tarBytes, err = archiveDirectoryTarGz(cleanDir, map[string][]byte{
			"index.json": indexBytes,
		})
		if err != nil {
			return nil, err
		}
	}

	emptyConfig := []byte("{}")
	configDigest := sha256Digest(emptyConfig)
	indexDigest := sha256Digest(indexBytes)
	tarDigest := sha256Digest(tarBytes)

	if err := c.uploadBlob(ctx, ref, configDigest, emptyConfig, auth); err != nil {
		return nil, fmt.Errorf("catalog: push config blob: %w", err)
	}
	if err := c.uploadBlob(ctx, ref, indexDigest, indexBytes, auth); err != nil {
		return nil, fmt.Errorf("catalog: push index blob: %w", err)
	}
	if err := c.uploadBlob(ctx, ref, tarDigest, tarBytes, auth); err != nil {
		return nil, fmt.Errorf("catalog: push bundle layer: %w", err)
	}

	manifest := ociManifest{
		SchemaVersion: 2,
		MediaType:     MediaTypeOCIManifest,
		ArtifactType:  MediaTypeCatalogArtifact,
		Config: ociDescriptor{
			MediaType: MediaTypeOCIEmptyConfig,
			Digest:    configDigest,
			Size:      int64(len(emptyConfig)),
		},
		Layers: []ociDescriptor{
			{
				MediaType: MediaTypeCatalogIndex,
				Digest:    indexDigest,
				Size:      int64(len(indexBytes)),
				Annotations: map[string]string{
					"org.opencontainers.image.title": "index.json",
				},
			},
			{
				MediaType: MediaTypeCatalogBundleTarGz,
				Digest:    tarDigest,
				Size:      int64(len(tarBytes)),
				Annotations: map[string]string{
					"org.opencontainers.image.title": "catalog-bundle.tar.gz",
				},
			},
		},
		Annotations: map[string]string{
			"dev.faberops.catalog.kind": kindLabel,
		},
	}
	manifestBytes, err := json.Marshal(manifest)
	if err != nil {
		return nil, fmt.Errorf("catalog: marshal OCI manifest: %w", err)
	}

	manifestDigest, err := c.putManifest(ctx, ref, manifestBytes, auth)
	if err != nil {
		return nil, err
	}

	return &PushResult{
		Ref:       ref.String(),
		Digest:    manifestDigest,
		SizeBytes: int64(len(tarBytes)),
		PackCount: packCount,
	}, nil
}

func (c *OCIClient) scheme() string {
	if c.allowPlainHTTP {
		return "http"
	}
	return "https"
}

func (c *OCIClient) baseURL(registry string) string {
	return c.scheme() + "://" + registry
}

func (c *OCIClient) fetchManifest(ctx context.Context, ref OCIRef, auth RegistryAuth) (*ociManifest, string, error) {
	endpoint := fmt.Sprintf("%s/v2/%s/manifests/%s", c.baseURL(ref.Registry), ref.Repository, ref.Reference())
	headers := http.Header{
		"Accept": []string{
			MediaTypeOCIManifest + ", application/vnd.docker.distribution.manifest.v2+json",
		},
	}
	body, respHeaders, status, err := c.doRegistryRequest(ctx, http.MethodGet, endpoint, headers, nil, auth)
	if err != nil {
		return nil, "", err
	}
	if status != http.StatusOK {
		return nil, "", fmt.Errorf("catalog: OCI GET manifest %s returned HTTP %d", ref.String(), status)
	}

	computed := sha256Digest(body)
	if ref.Digest != "" && computed != ref.Digest {
		return nil, "", fmt.Errorf("%w: manifest expected %s, got %s", ErrDigestMismatch, ref.Digest, computed)
	}
	headerDigest := strings.TrimSpace(respHeaders.Get("Docker-Content-Digest"))
	if headerDigest != "" && headerDigest != computed {
		return nil, "", fmt.Errorf("%w: Docker-Content-Digest %s does not match payload %s", ErrDigestMismatch, headerDigest, computed)
	}

	var manifest ociManifest
	if err := json.Unmarshal(body, &manifest); err != nil {
		return nil, "", fmt.Errorf("catalog: parse OCI manifest %s: %w", ref.String(), err)
	}
	return &manifest, computed, nil
}

func (c *OCIClient) fetchBlob(ctx context.Context, ref OCIRef, digest string, auth RegistryAuth) ([]byte, error) {
	endpoint := fmt.Sprintf("%s/v2/%s/blobs/%s", c.baseURL(ref.Registry), ref.Repository, digest)
	body, _, status, err := c.doRegistryRequest(ctx, http.MethodGet, endpoint, nil, nil, auth)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("catalog: OCI GET blob %s returned HTTP %d", digest, status)
	}
	if got := sha256Digest(body); got != digest {
		return nil, fmt.Errorf("%w: blob expected %s, got %s", ErrDigestMismatch, digest, got)
	}
	return body, nil
}

func (c *OCIClient) uploadBlob(ctx context.Context, ref OCIRef, digest string, payload []byte, auth RegistryAuth) error {
	// 1. Skip upload if blob already exists in registry.
	blobURL := fmt.Sprintf("%s/v2/%s/blobs/%s", c.baseURL(ref.Registry), ref.Repository, digest)
	_, _, headStatus, err := c.doRegistryRequest(ctx, http.MethodHead, blobURL, nil, nil, auth)
	if err == nil && headStatus == http.StatusOK {
		return nil
	}

	// 2. Initiate upload session.
	initURL := fmt.Sprintf("%s/v2/%s/blobs/uploads/", c.baseURL(ref.Registry), ref.Repository)
	_, initHeaders, initStatus, err := c.doRegistryRequest(ctx, http.MethodPost, initURL, nil, nil, auth)
	if err != nil {
		return err
	}
	if initStatus != http.StatusAccepted && initStatus != http.StatusCreated {
		return fmt.Errorf("catalog: OCI POST blob upload returned HTTP %d", initStatus)
	}

	loc := strings.TrimSpace(initHeaders.Get("Location"))
	if loc == "" {
		return errors.New("catalog: OCI blob upload response missing Location header")
	}
	uploadURL, err := resolveUploadURL(c.baseURL(ref.Registry), loc, digest)
	if err != nil {
		return err
	}

	// 3. Monolithic PUT with digest.
	putHeaders := http.Header{
		"Content-Type":   []string{"application/octet-stream"},
		"Content-Length": []string{strconv.Itoa(len(payload))},
	}
	_, _, putStatus, err := c.doRegistryRequest(ctx, http.MethodPut, uploadURL, putHeaders, payload, auth)
	if err != nil {
		return err
	}
	if putStatus != http.StatusCreated && putStatus != http.StatusOK && putStatus != http.StatusAccepted {
		return fmt.Errorf("catalog: OCI PUT blob %s returned HTTP %d", digest, putStatus)
	}
	return nil
}

func (c *OCIClient) putManifest(ctx context.Context, ref OCIRef, manifestBytes []byte, auth RegistryAuth) (string, error) {
	endpoint := fmt.Sprintf("%s/v2/%s/manifests/%s", c.baseURL(ref.Registry), ref.Repository, ref.Reference())
	headers := http.Header{
		"Content-Type": []string{MediaTypeOCIManifest},
	}
	_, respHeaders, status, err := c.doRegistryRequest(ctx, http.MethodPut, endpoint, headers, manifestBytes, auth)
	if err != nil {
		return "", err
	}
	if status != http.StatusCreated && status != http.StatusOK {
		return "", fmt.Errorf("catalog: OCI PUT manifest %s returned HTTP %d", ref.String(), status)
	}
	digest := strings.TrimSpace(respHeaders.Get("Docker-Content-Digest"))
	if digest == "" {
		digest = sha256Digest(manifestBytes)
	}
	return digest, nil
}

func resolveUploadURL(baseRaw, location, digest string) (string, error) {
	base, err := url.Parse(baseRaw)
	if err != nil {
		return "", fmt.Errorf("catalog: parse registry base URL: %w", err)
	}
	locURL, err := url.Parse(location)
	if err != nil {
		return "", fmt.Errorf("catalog: parse upload Location URL: %w", err)
	}
	resolved := base.ResolveReference(locURL)
	q := resolved.Query()
	q.Set("digest", digest)
	resolved.RawQuery = q.Encode()
	return resolved.String(), nil
}

func (c *OCIClient) doRegistryRequest(
	ctx context.Context,
	method, targetURL string,
	headers http.Header,
	body []byte,
	auth RegistryAuth,
) ([]byte, http.Header, int, error) {
	authHeader := initialAuthHeader(auth)
	respBody, respHeaders, status, err := c.executeHTTP(ctx, method, targetURL, headers, body, authHeader, auth)
	if err != nil {
		return nil, nil, 0, err
	}
	if status != http.StatusUnauthorized {
		return respBody, respHeaders, status, nil
	}

	challenges := parseOCIWWWAuthenticate(respHeaders.Values("Www-Authenticate"))
	for _, ch := range challenges {
		switch ch.scheme {
		case "bearer":
			tok, tokErr := c.exchangeBearerToken(ctx, ch, auth)
			if tokErr != nil {
				return nil, nil, status, tokErr
			}
			return c.executeHTTP(ctx, method, targetURL, headers, body, "Bearer "+tok, auth)
		case "basic":
			if auth.Username != "" && auth.Password != "" {
				return c.executeHTTP(ctx, method, targetURL, headers, body, "", auth)
			}
		}
	}
	return respBody, respHeaders, status, nil
}

func initialAuthHeader(auth RegistryAuth) string {
	if tok := strings.TrimSpace(auth.BearerToken); tok != "" {
		return "Bearer " + tok
	}
	return ""
}

func (c *OCIClient) executeHTTP(
	ctx context.Context,
	method, targetURL string,
	headers http.Header,
	payload []byte,
	authHeader string,
	auth RegistryAuth,
) (respBody []byte, respHeaders http.Header, statusCode int, retErr error) {
	var bodyReader io.Reader
	if payload != nil {
		bodyReader = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, method, targetURL, bodyReader)
	if err != nil {
		return nil, nil, 0, sanitizeOCIErr(fmt.Errorf("catalog: build OCI request: %w", err), auth.Password, auth.BearerToken)
	}
	req.Header.Set("User-Agent", ociUserAgent)
	for k, vals := range headers {
		for _, v := range vals {
			req.Header.Add(k, v)
		}
	}
	if authHeader != "" {
		req.Header.Set("Authorization", authHeader)
	} else if auth.Username != "" && auth.Password != "" {
		req.SetBasicAuth(auth.Username, auth.Password)
	}

	// #nosec G704 -- httpClient enforces guardedDialContext SSRF checks and Proxy: nil
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, nil, 0, sanitizeOCIErr(fmt.Errorf("catalog: OCI request failed: %w", err), auth.Password, auth.BearerToken)
	}
	defer func() {
		_, copyErr := io.Copy(io.Discard, io.LimitReader(resp.Body, c.maxBlobBytes))
		closeErr := resp.Body.Close()
		if retErr == nil {
			if copyErr != nil {
				retErr = fmt.Errorf("catalog: drain OCI response: %w", copyErr)
			} else if closeErr != nil {
				retErr = fmt.Errorf("catalog: close OCI response: %w", closeErr)
			}
		}
	}()

	data, err := readBoundedBytes(resp.Body, c.maxBlobBytes)
	if err != nil {
		return nil, resp.Header.Clone(), resp.StatusCode, sanitizeOCIErr(err, auth.Password, auth.BearerToken)
	}
	return data, resp.Header.Clone(), resp.StatusCode, nil
}

type ociAuthChallenge struct {
	scheme string
	params map[string]string
}

func parseOCIWWWAuthenticate(headers []string) []ociAuthChallenge {
	var out []ociAuthChallenge
	for _, raw := range headers {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		scheme, rest, found := strings.Cut(trimmed, " ")
		if !found {
			out = append(out, ociAuthChallenge{scheme: strings.ToLower(scheme), params: map[string]string{}})
			continue
		}
		out = append(out, ociAuthChallenge{
			scheme: strings.ToLower(strings.TrimSpace(scheme)),
			params: parseOCIAuthParams(rest),
		})
	}
	return out
}

func parseOCIAuthParams(s string) map[string]string {
	params := make(map[string]string)
	i, n := 0, len(s)
	for i < n {
		for i < n && (s[i] == ' ' || s[i] == '\t' || s[i] == ',') {
			i++
		}
		if i >= n {
			break
		}
		keyStart := i
		for i < n && s[i] != '=' && s[i] != ',' {
			i++
		}
		key := strings.ToLower(strings.TrimSpace(s[keyStart:i]))
		if i >= n || s[i] != '=' {
			continue
		}
		i++
		for i < n && (s[i] == ' ' || s[i] == '\t') {
			i++
		}
		var val string
		if i < n && s[i] == '"' {
			i++
			var b strings.Builder
			for i < n {
				if s[i] == '\\' && i+1 < n {
					b.WriteByte(s[i+1])
					i += 2
					continue
				}
				if s[i] == '"' {
					i++
					break
				}
				b.WriteByte(s[i])
				i++
			}
			val = b.String()
		} else {
			valStart := i
			for i < n && s[i] != ',' {
				i++
			}
			val = strings.TrimSpace(s[valStart:i])
		}
		if key != "" {
			params[key] = val
		}
	}
	return params
}

type ociTokenResponse struct {
	Token       string `json:"token"`
	AccessToken string `json:"access_token"`
}

func (c *OCIClient) exchangeBearerToken(ctx context.Context, ch ociAuthChallenge, auth RegistryAuth) (string, error) {
	rawRealm := strings.TrimSpace(ch.params["realm"])
	if rawRealm == "" {
		return "", errors.New("catalog: OCI Bearer challenge missing realm")
	}
	realmURL, err := url.Parse(rawRealm)
	if err != nil {
		return "", fmt.Errorf("catalog: invalid OCI Bearer realm URL: %w", err)
	}
	scheme := strings.ToLower(realmURL.Scheme)
	if realmURL.Host == "" || (scheme != "https" && (!c.allowPlainHTTP || scheme != "http")) {
		return "", fmt.Errorf("catalog: disallowed OCI Bearer realm scheme %q", realmURL.Scheme)
	}
	q := realmURL.Query()
	if svc := strings.TrimSpace(ch.params["service"]); svc != "" && q.Get("service") == "" {
		q.Set("service", svc)
	}
	if scope := strings.TrimSpace(ch.params["scope"]); scope != "" && q.Get("scope") == "" {
		q.Set("scope", scope)
	}
	realmURL.RawQuery = q.Encode()

	data, _, status, err := c.executeHTTP(ctx, http.MethodGet, realmURL.String(), http.Header{
		"Accept": []string{"application/json"},
	}, nil, "", auth)
	if err != nil {
		return "", err
	}
	if status != http.StatusOK {
		return "", fmt.Errorf("catalog: OCI token endpoint returned HTTP %d", status)
	}
	var parsed ociTokenResponse
	if err := json.Unmarshal(data, &parsed); err != nil {
		return "", errors.New("catalog: OCI token endpoint returned invalid JSON")
	}
	tok := strings.TrimSpace(parsed.Token)
	if tok == "" {
		tok = strings.TrimSpace(parsed.AccessToken)
	}
	if tok == "" {
		return "", errors.New("catalog: OCI token endpoint returned empty token")
	}
	return tok, nil
}

func sanitizeOCIErr(err error, secrets ...string) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	replaced := false
	for _, s := range secrets {
		if s != "" && strings.Contains(msg, s) {
			msg = strings.ReplaceAll(msg, s, "[REDACTED]")
			replaced = true
		}
	}
	if !replaced {
		return err
	}
	switch {
	case errors.Is(err, ErrSSRFBlocked):
		return fmt.Errorf("%w: %s", ErrSSRFBlocked, msg)
	case errors.Is(err, ErrBundleTooLarge):
		return fmt.Errorf("%w: %s", ErrBundleTooLarge, msg)
	default:
		return errors.New(msg)
	}
}

// SSRF IP guards: link-local and cloud metadata addresses are unconditionally blocked.
var alwaysBlockedPrefixes = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),      // RFC 1122 unspecified / "this network"
	netip.MustParsePrefix("169.254.0.0/16"), // RFC 3927 link-local & cloud metadata (169.254.169.254)
	netip.MustParsePrefix("240.0.0.0/4"),    // Reserved / broadcast
	netip.MustParsePrefix("fe80::/10"),      // RFC 4291 IPv6 link-local
	netip.MustParsePrefix("100::/64"),       // RFC 6666 discard
}

var privateNetworkPrefixes = []netip.Prefix{
	netip.MustParsePrefix("10.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("172.16.0.0/12"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.168.0.0/16"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("fc00::/7"),
}

func isCatalogBlockedIP(addr netip.Addr, allowPrivate, allowLoopback bool) bool {
	if !addr.IsValid() {
		return true
	}
	addr = addr.Unmap()
	// Always block unspecified, link-local (including cloud metadata 169.254.169.254), and multicast.
	if addr.IsUnspecified() ||
		addr.IsLinkLocalUnicast() ||
		addr.IsLinkLocalMulticast() ||
		addr.IsInterfaceLocalMulticast() ||
		addr.IsMulticast() {
		return true
	}
	for _, pfx := range alwaysBlockedPrefixes {
		if pfx.Contains(addr) {
			return true
		}
	}
	if addr.IsLoopback() {
		return !allowLoopback
	}
	if addr.IsPrivate() {
		return !allowPrivate
	}
	for _, pfx := range privateNetworkPrefixes {
		if pfx.Contains(addr) {
			return !allowPrivate
		}
	}
	return false
}

func newCatalogGuardedHTTPClient(
	timeout time.Duration,
	allowPrivate, allowLoopback, allowPlainHTTP bool,
	tlsCfg *tls.Config,
) *http.Client {
	dialer := &net.Dialer{
		Timeout:   min(timeout, 10*time.Second),
		KeepAlive: 30 * time.Second,
	}

	var clonedTLS *tls.Config
	if tlsCfg != nil {
		clonedTLS = tlsCfg.Clone()
	} else {
		clonedTLS = &tls.Config{MinVersion: tls.VersionTLS12}
	}

	transport := &http.Transport{
		Proxy:                 nil, // Never allow ambient HTTP_PROXY to bypass SSRF dial checks.
		DialContext:           catalogGuardedDialContext(dialer, allowPrivate, allowLoopback),
		TLSClientConfig:       clonedTLS,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          16,
		IdleConnTimeout:       30 * time.Second,
		TLSHandshakeTimeout:   min(timeout, 10*time.Second),
		ResponseHeaderTimeout: timeout,
		ExpectContinueTimeout: time.Second,
	}

	return &http.Client{
		Transport: transport,
		Timeout:   timeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return errors.New("catalog: oci stopped after 5 redirects")
			}
			scheme := strings.ToLower(req.URL.Scheme)
			if scheme != "https" && (!allowPlainHTTP || scheme != "http") {
				return fmt.Errorf("catalog: oci redirect to disallowed scheme %q", req.URL.Scheme)
			}
			if len(via) > 0 && !strings.EqualFold(req.URL.Host, via[len(via)-1].URL.Host) {
				req.Header.Del("Authorization")
			}
			return nil
		},
	}
}

func catalogGuardedDialContext(
	dialer *net.Dialer,
	allowPrivate, allowLoopback bool,
) func(ctx context.Context, network, address string) (net.Conn, error) {
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(address)
		if err != nil {
			return nil, fmt.Errorf("catalog: invalid dial address %q: %w", address, err)
		}

		if ip, parseErr := netip.ParseAddr(host); parseErr == nil {
			if isCatalogBlockedIP(ip, allowPrivate, allowLoopback) {
				return nil, fmt.Errorf("%w: %s", ErrSSRFBlocked, ip.Unmap().String())
			}
			return dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
		}

		ips, lookupErr := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
		if lookupErr != nil {
			return nil, fmt.Errorf("catalog: resolve host %q: %w", host, lookupErr)
		}
		if len(ips) == 0 {
			return nil, fmt.Errorf("catalog: host %q resolved to zero IP addresses", host)
		}

		for _, ip := range ips {
			if isCatalogBlockedIP(ip, allowPrivate, allowLoopback) {
				return nil, fmt.Errorf("%w: host %q resolved to blocked IP %s", ErrSSRFBlocked, host, ip.Unmap().String())
			}
		}

		var lastErr error
		for _, ip := range ips {
			conn, dialErr := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
			if dialErr == nil {
				return conn, nil
			}
			lastErr = dialErr
		}
		return nil, lastErr
	}
}

func readBoundedBytes(r io.Reader, maxBytes int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("%w: response exceeded %d bytes", ErrBundleTooLarge, maxBytes)
	}
	return data, nil
}

func sha256Digest(data []byte) string {
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func findTarGzLayer(layers []ociDescriptor) (ociDescriptor, bool) {
	for _, l := range layers {
		if l.MediaType == MediaTypeCatalogBundleTarGz {
			return l, true
		}
	}
	for _, l := range layers {
		switch l.MediaType {
		case "application/vnd.oci.image.layer.v1.tar+gzip", "application/gzip", "application/tar+gzip":
			return l, true
		}
	}
	return ociDescriptor{}, false
}

// archiveDirectoryTarGz packs regular files from dir (skipping hidden .git dirs)
// into a deterministic gzipped tar archive with zeroed timestamps.
func archiveDirectoryTarGz(dir string, overrides map[string][]byte) (out []byte, retErr error) {
	cleanDir := filepath.Clean(dir)
	rootFS, err := os.OpenRoot(cleanDir)
	if err != nil {
		return nil, fmt.Errorf("catalog: open catalog root %s: %w", cleanDir, err)
	}
	defer func() {
		if closeErr := rootFS.Close(); closeErr != nil && retErr == nil {
			retErr = closeErr
		}
	}()

	files := make(map[string][]byte)
	err = fs.WalkDir(rootFS.FS(), ".", func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if p == "." {
			return nil
		}
		name := d.Name()
		if d.IsDir() {
			if strings.HasPrefix(name, ".") {
				return fs.SkipDir
			}
			return nil
		}
		if strings.HasPrefix(name, ".") {
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("catalog: refusing to package symlink %s", p)
		}
		if !d.Type().IsRegular() {
			return nil
		}
		raw, readErr := rootFS.ReadFile(p)
		if readErr != nil {
			return readErr
		}
		files[filepath.ToSlash(p)] = raw
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("catalog: walk %s for OCI archive: %w", cleanDir, err)
	}
	for k, v := range overrides {
		files[path.Clean(k)] = v
	}

	keys := make([]string, 0, len(files))
	for k := range files {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gw)
	for _, k := range keys {
		data := files[k]
		hdr := &tar.Header{
			Name:     k,
			Mode:     0o644,
			Size:     int64(len(data)),
			Typeflag: tar.TypeReg,
			ModTime:  time.Unix(0, 0).UTC(),
		}
		if err := tw.WriteHeader(hdr); err != nil {
			return nil, errors.Join(err, tw.Close(), gw.Close())
		}
		if _, err := tw.Write(data); err != nil {
			return nil, errors.Join(err, tw.Close(), gw.Close())
		}
	}
	if err := tw.Close(); err != nil {
		return nil, errors.Join(err, gw.Close())
	}
	if err := gw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// extractTarGz safely decompresses a tar.gz blob in memory, enforcing total
// unpacked size limits, file count caps, and rejecting symlinks or path traversal.
func extractTarGz(blob []byte, maxTotalBytes int64) (files map[string][]byte, retErr error) {
	gr, err := gzip.NewReader(bytes.NewReader(blob))
	if err != nil {
		return nil, fmt.Errorf("catalog: open gzip stream: %w", err)
	}
	defer func() {
		if closeErr := gr.Close(); closeErr != nil && retErr == nil {
			retErr = closeErr
		}
	}()

	tr := tar.NewReader(gr)
	files = make(map[string][]byte)
	var totalBytes int64
	fileCount := 0

	for {
		hdr, nextErr := tr.Next()
		if errors.Is(nextErr, io.EOF) {
			break
		}
		if nextErr != nil {
			return nil, fmt.Errorf("catalog: read tar entry: %w", nextErr)
		}

		cleanName, pathErr := sanitizeArchivePath(hdr.Name)
		if pathErr != nil {
			return nil, pathErr
		}
		if cleanName == "" || hdr.Typeflag == tar.TypeDir {
			continue
		}
		if hdr.Typeflag == tar.TypeSymlink || hdr.Typeflag == tar.TypeLink {
			return nil, fmt.Errorf("catalog: refusing symlink or hardlink entry %q in OCI archive", hdr.Name)
		}
		if hdr.Typeflag != tar.TypeReg {
			continue
		}

		fileCount++
		if fileCount > defaultMaxTarFiles {
			return nil, fmt.Errorf("%w: archive exceeds %d files", ErrBundleTooLarge, defaultMaxTarFiles)
		}
		remaining := maxTotalBytes - totalBytes
		if remaining < 0 {
			return nil, fmt.Errorf("%w: archive exceeded %d unpacked bytes", ErrBundleTooLarge, maxTotalBytes)
		}
		data, readErr := readBoundedBytes(tr, remaining)
		if readErr != nil {
			return nil, readErr
		}
		totalBytes += int64(len(data))
		files[cleanName] = data
	}
	return files, nil
}

func sanitizeArchivePath(raw string) (string, error) {
	normalized := strings.ReplaceAll(raw, "\\", "/")
	normalized = strings.TrimPrefix(normalized, "./")
	if normalized == "" || normalized == "." {
		return "", nil
	}
	if strings.HasPrefix(normalized, "/") {
		return "", fmt.Errorf("catalog: unsafe absolute archive path %q", raw)
	}
	cleaned := path.Clean(normalized)
	if cleaned == "." {
		return "", nil
	}
	if cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.Contains(cleaned, "/../") {
		return "", fmt.Errorf("catalog: unsafe traversal archive path %q", raw)
	}
	return cleaned, nil
}

func snapshotFromArchiveFiles(files map[string][]byte, sourceRef, manifestDigest string) (*Snapshot, error) {
	// Discover pack prefixes by locating all pack.yaml files under <category>/<name>/pack.yaml.
	packPrefixes := make(map[string]bool)
	for p := range files {
		if p == "pack.yaml" {
			packPrefixes[""] = true
			continue
		}
		if strings.HasSuffix(p, "/pack.yaml") {
			prefix := strings.TrimSuffix(p, "/pack.yaml")
			packPrefixes[prefix] = true
		}
	}

	prefixes := make([]string, 0, len(packPrefixes))
	for p := range packPrefixes {
		prefixes = append(prefixes, p)
	}
	sort.Strings(prefixes)

	var bundles []*PackBundle
	for _, prefix := range prefixes {
		bundle, err := bundleFromArchivePrefix(files, prefix)
		if err != nil {
			return nil, err
		}
		bundle.Source = sourceRef
		if prefix != "" {
			bundle.Path = prefix
		}
		bundle.SourceRef = formatPackSourceRef(sourceRef, bundle.Pack)
		if bundle.Digest == "" {
			bundle.Digest = ComputePackDigest(bundle)
		}
		bundles = append(bundles, bundle)
	}

	sortBundles(bundles)
	var idx *Index
	if rawIdx, ok := files["index.json"]; ok {
		parsed, err := ParseIndex(rawIdx)
		if err == nil {
			idx = parsed
		}
	}
	if idx == nil {
		idx = BuildIndex(sourceRef, "", bundles)
	}
	for i := range idx.Packs {
		idx.Packs[i].Source = sourceRef
		if idx.Packs[i].Digest == "" {
			idx.Packs[i].Digest = manifestDigest
		}
	}

	return &Snapshot{
		Index:   idx,
		Bundles: bundles,
	}, nil
}

func bundleFromArchivePrefix(files map[string][]byte, prefix string) (*PackBundle, error) {
	join := func(name string) string {
		if prefix == "" {
			return name
		}
		return prefix + "/" + name
	}

	packRaw, ok := files[join("pack.yaml")]
	if !ok {
		return nil, fmt.Errorf("catalog: archive missing %s", join("pack.yaml"))
	}
	pack, err := ParsePack(packRaw)
	if err != nil {
		return nil, err
	}

	manifestFiles := make(map[string]string)
	var combinedDocs []string
	var sigDoc *FailureSignature

	switch {
	case len(pack.Spec.Manifests) > 0:
		for _, mf := range pack.Spec.Manifests {
			cleanMF := path.Clean(strings.ReplaceAll(mf, "\\", "/"))
			raw, has := files[join(cleanMF)]
			if !has {
				return nil, fmt.Errorf("catalog: archive missing manifest %s", join(cleanMF))
			}
			manifestFiles[cleanMF] = string(raw)
			combinedDocs = append(combinedDocs, strings.TrimSpace(string(raw)))
		}
	case pack.Metadata.Category == CategorySignatures && pack.Spec.Signature != nil && strings.TrimSpace(pack.Spec.Signature.File) != "":
		sigFile := path.Clean(strings.ReplaceAll(pack.Spec.Signature.File, "\\", "/"))
		raw, has := files[join(sigFile)]
		if !has {
			return nil, fmt.Errorf("catalog: archive missing signature %s", join(sigFile))
		}
		parsedSig, sigErr := ParseSignature(raw)
		if sigErr != nil {
			return nil, sigErr
		}
		sigDoc = parsedSig
		manifestFiles[sigFile] = string(raw)
		combinedDocs = append(combinedDocs, strings.TrimSpace(string(raw)))
	default:
		if tmplRaw, has := files[join("template.yaml")]; has {
			manifestFiles["template.yaml"] = string(tmplRaw)
			combinedDocs = append(combinedDocs, strings.TrimSpace(string(tmplRaw)))
		}
	}

	var readme string
	if raw, has := files[join("README.md")]; has {
		readme = string(raw)
	}

	evalPrefix := join("evals/")
	var evals map[string]string
	for p, raw := range files {
		if !strings.HasPrefix(p, evalPrefix) {
			continue
		}
		rel := strings.TrimPrefix(p, evalPrefix)
		if strings.Contains(rel, "/") {
			continue
		}
		lower := strings.ToLower(rel)
		if !strings.HasSuffix(lower, ".yaml") && !strings.HasSuffix(lower, ".yml") {
			continue
		}
		if evals == nil {
			evals = make(map[string]string)
		}
		evals[rel] = string(raw)
	}

	var packFiles []string
	prefixSlash := prefix
	if prefixSlash != "" {
		prefixSlash += "/"
	}
	for p := range files {
		if prefixSlash == "" || strings.HasPrefix(p, prefixSlash) {
			packFiles = append(packFiles, strings.TrimPrefix(p, prefixSlash))
		}
	}
	sort.Strings(packFiles)

	templateYAML := strings.Join(combinedDocs, "\n---\n")
	if templateYAML != "" && !strings.HasSuffix(templateYAML, "\n") {
		templateYAML += "\n"
	}

	bundle := &PackBundle{
		Pack:          *pack,
		ManifestFiles: manifestFiles,
		TemplateYAML:  templateYAML,
		Signature:     sigDoc,
		ReadmeMD:      readme,
		Evals:         evals,
		Files:         packFiles,
		Path:          pack.ID(),
	}
	if pack.Metadata.Category == CategoryPlaybooks {
		bundle.FixturesDigest = ComputeFixturesDigestFromBundle(bundle)
	}
	bundle.Digest = ComputePackDigest(bundle)
	return bundle, nil
}

func formatPackSourceRef(sourceRef string, pack CatalogPack) string {
	ref := strings.TrimSpace(sourceRef)
	if ref == "" {
		return fmt.Sprintf("oci://ghcr.io/faberops/catalog/%s:%s", pack.ID(), pack.Metadata.Version)
	}
	if strings.HasPrefix(ref, "oci://") {
		if parsed, err := ParseOCIRef(ref); err == nil {
			return fmt.Sprintf("oci://%s/%s/%s:%s", parsed.Registry, parsed.Repository, pack.ID(), pack.Metadata.Version)
		}
	}
	return fmt.Sprintf("%s/%s:%s", strings.TrimRight(ref, "/"), pack.ID(), pack.Metadata.Version)
}
