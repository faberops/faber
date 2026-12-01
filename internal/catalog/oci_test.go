package catalog

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

type mockOCIRegistry struct {
	mu           sync.RWMutex
	blobs        map[string][]byte
	manifests    map[string][]byte
	uploads      map[string]string
	requireAuth  bool
	expectedUser string
	expectedPass string
	issuedToken  string
	corruptBlob  bool
	pullCount    atomic.Int64
	server       *httptest.Server
}

func newMockOCIRegistry(t *testing.T, requireAuth bool) *mockOCIRegistry {
	t.Helper()
	m := &mockOCIRegistry{
		blobs:        make(map[string][]byte),
		manifests:    make(map[string][]byte),
		uploads:      make(map[string]string),
		requireAuth:  requireAuth,
		expectedUser: "publisher",
		expectedPass: "test-pass-123",
		issuedToken:  "mock-jwt-token-xyz",
	}
	m.server = httptest.NewServer(http.HandlerFunc(m.serveHTTP))
	t.Cleanup(m.server.Close)
	return m
}

func (m *mockOCIRegistry) host(t *testing.T) string {
	t.Helper()
	u, err := url.Parse(m.server.URL)
	if err != nil {
		t.Fatalf("parse mock server URL: %v", err)
	}
	return u.Host
}

func (m *mockOCIRegistry) serveHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/token" {
		user, pass, ok := r.BasicAuth()
		if m.requireAuth && (!ok || user != m.expectedUser || pass != m.expectedPass) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(map[string]string{"token": m.issuedToken}); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
		}
		return
	}

	if m.requireAuth {
		if r.Header.Get("Authorization") != "Bearer "+m.issuedToken {
			w.Header().Set("Www-Authenticate", fmt.Sprintf(`Bearer realm="%s/token",service="mock-oci",scope="repository:*:pull,push"`, m.server.URL))
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
	}

	if !strings.HasPrefix(r.URL.Path, "/v2/") {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, "/v2/")

	// Blob upload initiation: POST /v2/<repo>/blobs/uploads/
	if r.Method == http.MethodPost && strings.HasSuffix(rest, "/blobs/uploads/") {
		repo := strings.TrimSuffix(rest, "/blobs/uploads/")
		uploadID := fmt.Sprintf("upload-%d", m.pullCount.Add(1))
		m.mu.Lock()
		m.uploads[uploadID] = repo
		m.mu.Unlock()
		w.Header().Set("Location", fmt.Sprintf("/v2/%s/blobs/uploads/%s", repo, uploadID))
		w.WriteHeader(http.StatusAccepted)
		return
	}

	// Blob upload completion: PUT /v2/<repo>/blobs/uploads/<id>?digest=...
	if r.Method == http.MethodPut && strings.Contains(rest, "/blobs/uploads/") {
		digest := r.URL.Query().Get("digest")
		body, err := io.ReadAll(r.Body)
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		if sha256Digest(body) != digest {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		m.mu.Lock()
		m.blobs[digest] = body
		m.mu.Unlock()
		w.Header().Set("Docker-Content-Digest", digest)
		w.WriteHeader(http.StatusCreated)
		return
	}

	// Blob HEAD / GET: /v2/<repo>/blobs/<digest>
	if idx := strings.Index(rest, "/blobs/"); idx >= 0 {
		digest := rest[idx+len("/blobs/"):]
		m.mu.RLock()
		data, ok := m.blobs[digest]
		corrupt := m.corruptBlob
		m.mu.RUnlock()
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Docker-Content-Digest", digest)
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusOK)
			return
		}
		if corrupt {
			if _, err := w.Write([]byte("corrupted-bytes")); err != nil {
				return
			}
			return
		}
		w.WriteHeader(http.StatusOK)
		if _, err := w.Write(data); err != nil {
			return
		}
		return
	}

	// Manifest PUT / GET: /v2/<repo>/manifests/<ref>
	if idx := strings.Index(rest, "/manifests/"); idx >= 0 {
		repo := rest[:idx]
		ref := rest[idx+len("/manifests/"):]
		key := repo + ":" + ref
		switch r.Method {
		case http.MethodPut:
			body, err := io.ReadAll(r.Body)
			if err != nil {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			digest := sha256Digest(body)
			m.mu.Lock()
			m.manifests[key] = body
			m.manifests[repo+":"+digest] = body
			m.mu.Unlock()
			w.Header().Set("Docker-Content-Digest", digest)
			w.WriteHeader(http.StatusCreated)
			return
		case http.MethodGet:
			m.pullCount.Add(1)
			m.mu.RLock()
			body, ok := m.manifests[key]
			m.mu.RUnlock()
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", MediaTypeOCIManifest)
			w.Header().Set("Docker-Content-Digest", sha256Digest(body))
			w.WriteHeader(http.StatusOK)
			if _, err := w.Write(body); err != nil {
				return
			}
			return
		}
	}

	w.WriteHeader(http.StatusNotFound)
}

func TestOCIPushAndPullCatalogRoundTrip(t *testing.T) {
	t.Parallel()

	reg := newMockOCIRegistry(t, true)
	catDir := t.TempDir()
	if err := InitCatalogRepo(catDir, "acme-catalog"); err != nil {
		t.Fatalf("InitCatalogRepo: %v", err)
	}

	auth := RegistryAuth{Username: reg.expectedUser, Password: reg.expectedPass}
	client := NewOCIClient(OCIOptions{
		Auth:           auth,
		AllowLoopback:  true,
		AllowPlainHTTP: true,
	})

	ref := fmt.Sprintf("oci://%s/faberops/acme-catalog:0.1.0", reg.host(t))
	pushRes, err := client.PushCatalogBundle(context.Background(), catDir, ref, auth)
	if err != nil {
		t.Fatalf("PushCatalogBundle: %v", err)
	}
	if !strings.HasPrefix(pushRes.Digest, "sha256:") || pushRes.PackCount != 1 {
		t.Fatalf("unexpected PushResult: %+v", pushRes)
	}

	// Pull index via fast dedicated index layer.
	idx, manifestDigest, err := client.PullCatalogIndex(context.Background(), ref)
	if err != nil {
		t.Fatalf("PullCatalogIndex: %v", err)
	}
	if manifestDigest != pushRes.Digest {
		t.Fatalf("manifestDigest = %q, want %q", manifestDigest, pushRes.Digest)
	}
	if len(idx.Packs) != 1 || idx.Packs[0].ID != "recipes/sample-health-watch" {
		t.Fatalf("unexpected pulled index: %+v", idx.Packs)
	}

	// Pull specific pack from full bundle using fragment selector.
	pack, err := client.PullPack(context.Background(), ref+"#recipes/sample-health-watch")
	if err != nil {
		t.Fatalf("PullPack with fragment: %v", err)
	}
	if pack.Pack.ID() != "recipes/sample-health-watch" {
		t.Fatalf("pulled pack ID = %q, want recipes/sample-health-watch", pack.Pack.ID())
	}

	// Pull full catalog bundle pinned by exact digest.
	snap, digest2, err := client.PullCatalogBundle(context.Background(), fmt.Sprintf("oci://%s/faberops/acme-catalog@%s", reg.host(t), pushRes.Digest))
	if err != nil {
		t.Fatalf("PullCatalogBundle by digest: %v", err)
	}
	if digest2 != pushRes.Digest || len(snap.Bundles) != 1 {
		t.Fatalf("unexpected bundle snapshot: digest=%q bundles=%d", digest2, len(snap.Bundles))
	}
}

func TestOCIPushAndPullSinglePackRoundTrip(t *testing.T) {
	t.Parallel()

	reg := newMockOCIRegistry(t, false)
	catDir := t.TempDir()
	if err := InitCatalogRepo(catDir, "single-pack-cat"); err != nil {
		t.Fatalf("InitCatalogRepo: %v", err)
	}
	packDir := filepath.Join(catDir, "recipes", "sample-health-watch")

	client := NewOCIClient(OCIOptions{
		AllowLoopback:  true,
		AllowPlainHTTP: true,
	})
	ref := fmt.Sprintf("oci://%s/faberops/catalog/recipes/sample-health-watch:0.1.0", reg.host(t))
	pushRes, err := client.PushCatalogBundle(context.Background(), packDir, ref, RegistryAuth{})
	if err != nil {
		t.Fatalf("PushCatalogBundle single pack: %v", err)
	}
	if pushRes.PackCount != 1 {
		t.Fatalf("PackCount = %d, want 1", pushRes.PackCount)
	}

	pulled, err := client.PullPack(context.Background(), ref)
	if err != nil {
		t.Fatalf("PullPack single pack: %v", err)
	}
	if pulled.Pack.ID() != "recipes/sample-health-watch" || pulled.Digest != pushRes.Digest {
		t.Fatalf("unexpected single pulled pack: id=%q digest=%q want=%q", pulled.Pack.ID(), pulled.Digest, pushRes.Digest)
	}
}

func TestOCIDigestMismatchRejected(t *testing.T) {
	t.Parallel()

	reg := newMockOCIRegistry(t, false)
	catDir := t.TempDir()
	if err := InitCatalogRepo(catDir, "digest-cat"); err != nil {
		t.Fatalf("InitCatalogRepo: %v", err)
	}

	client := NewOCIClient(OCIOptions{
		AllowLoopback:  true,
		AllowPlainHTTP: true,
	})
	ref := fmt.Sprintf("oci://%s/faberops/digest-cat:0.1.0", reg.host(t))
	if _, err := client.PushCatalogBundle(context.Background(), catDir, ref, RegistryAuth{}); err != nil {
		t.Fatalf("PushCatalogBundle: %v", err)
	}

	// Corrupt blob response on server and verify PullCatalogIndex rejects with ErrDigestMismatch.
	reg.mu.Lock()
	reg.corruptBlob = true
	reg.mu.Unlock()

	_, _, err := client.PullCatalogIndex(context.Background(), ref)
	if !errors.Is(err, ErrDigestMismatch) {
		t.Fatalf("expected ErrDigestMismatch on corrupted blob, got: %v", err)
	}
}

func TestOCISSRFBlocksMetadataAndLoopback(t *testing.T) {
	t.Parallel()

	// Cloud metadata IPv4 (169.254.169.254) and IPv6 link-local (fe80::1) MUST ALWAYS be blocked,
	// even when AllowPrivateRegistries and AllowLoopback are both true.
	for _, raw := range []string{"169.254.169.254", "::ffff:169.254.169.254", "fe80::1", "0.0.0.0"} {
		addr := netip.MustParseAddr(raw)
		if !isCatalogBlockedIP(addr, true, true) {
			t.Errorf("expected %s to be unconditionally blocked", raw)
		}
	}

	// Loopback blocked by default, allowed when AllowLoopback=true.
	loopback := netip.MustParseAddr("127.0.0.1")
	if !isCatalogBlockedIP(loopback, false, false) {
		t.Error("expected 127.0.0.1 blocked when AllowLoopback=false")
	}
	if isCatalogBlockedIP(loopback, false, true) {
		t.Error("expected 127.0.0.1 allowed when AllowLoopback=true")
	}

	// Private RFC1918 blocked by default, allowed when AllowPrivateRegistries=true.
	priv := netip.MustParseAddr("10.20.30.40")
	if !isCatalogBlockedIP(priv, false, false) {
		t.Error("expected 10.20.30.40 blocked when AllowPrivateRegistries=false")
	}
	if isCatalogBlockedIP(priv, true, false) {
		t.Error("expected 10.20.30.40 allowed when AllowPrivateRegistries=true")
	}

	// Live HTTP client check: default OCIClient blocks dialing loopback test server with ErrSSRFBlocked.
	reg := newMockOCIRegistry(t, false)
	strictClient := NewOCIClient(OCIOptions{AllowPlainHTTP: true})
	_, _, err := strictClient.PullCatalogIndex(context.Background(), fmt.Sprintf("oci://%s/org/cat:v1", reg.host(t)))
	if !errors.Is(err, ErrSSRFBlocked) {
		t.Fatalf("expected ErrSSRFBlocked when dialing loopback with default client, got: %v", err)
	}

	// Live HTTP client check: cloud metadata IP blocked even with AllowLoopback+AllowPrivateRegistries.
	permissiveClient := NewOCIClient(OCIOptions{
		AllowPrivateRegistries: true,
		AllowLoopback:          true,
		AllowPlainHTTP:         true,
	})
	_, _, err = permissiveClient.PullCatalogIndex(context.Background(), "oci://169.254.169.254/latest/meta-data:v1")
	if !errors.Is(err, ErrSSRFBlocked) {
		t.Fatalf("expected ErrSSRFBlocked for 169.254.169.254, got: %v", err)
	}
}

func TestOCIExtractTarGzRejectsTraversalAndSymlinks(t *testing.T) {
	t.Parallel()

	makeTarGz := func(hdr *tar.Header, body []byte) []byte {
		var buf bytes.Buffer
		gw := gzip.NewWriter(&buf)
		tw := tar.NewWriter(gw)
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatalf("WriteHeader: %v", err)
		}
		if len(body) > 0 {
			if _, err := tw.Write(body); err != nil {
				t.Fatalf("Write: %v", err)
			}
		}
		if err := tw.Close(); err != nil {
			t.Fatalf("tar close: %v", err)
		}
		if err := gw.Close(); err != nil {
			t.Fatalf("gzip close: %v", err)
		}
		return buf.Bytes()
	}

	traversalBlob := makeTarGz(&tar.Header{
		Name:     "../escape.yaml",
		Mode:     0o644,
		Size:     4,
		Typeflag: tar.TypeReg,
	}, []byte("evil"))
	if _, err := extractTarGz(traversalBlob, 1024); err == nil {
		t.Error("expected path traversal tar entry to be rejected")
	}

	symlinkBlob := makeTarGz(&tar.Header{
		Name:     "link.yaml",
		Linkname: "/etc/passwd",
		Typeflag: tar.TypeSymlink,
	}, nil)
	if _, err := extractTarGz(symlinkBlob, 1024); err == nil {
		t.Error("expected symlink tar entry to be rejected")
	}
}
