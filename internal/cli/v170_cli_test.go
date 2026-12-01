package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/faberops/faber/internal/catalog"
)

func TestCLICatalogInitValidateTestBuildLifecycle(t *testing.T) {
	ctx := context.Background()
	repoDir := filepath.Join(t.TempDir(), "acme-catalog")

	// 1. faberctl catalog init <dir> --name acme-catalog
	var initOut, initErr bytes.Buffer
	if err := Run(ctx, []string{"catalog", "init", repoDir, "--name", "acme-catalog"}, Options{
		Stdout: &initOut,
		Stderr: &initErr,
	}); err != nil {
		t.Fatalf("catalog init failed: %v (stderr=%s)", err, initErr.String())
	}
	if !strings.Contains(initOut.String(), "acme-catalog") {
		t.Fatalf("unexpected init stdout: %s", initOut.String())
	}

	// 2. faberctl catalog validate <repoDir> and single pack dir
	var valOut, valErr bytes.Buffer
	if err := Run(ctx, []string{"catalog", "validate", repoDir}, Options{
		Stdout: &valOut,
		Stderr: &valErr,
	}); err != nil {
		t.Fatalf("catalog validate repo failed: %v (stderr=%s)", err, valErr.String())
	}
	if !strings.Contains(valOut.String(), "valid") {
		t.Fatalf("unexpected validate output: %s", valOut.String())
	}

	packDir := filepath.Join(repoDir, "recipes", "sample-health-watch")
	var valPackOut bytes.Buffer
	if err := Run(ctx, []string{"catalog", "validate", packDir, "--json"}, Options{
		Stdout: &valPackOut,
		Stderr: &bytes.Buffer{},
	}); err != nil {
		t.Fatalf("catalog validate single pack failed: %v", err)
	}
	var valRes catalog.ValidationResult
	if err := json.Unmarshal(valPackOut.Bytes(), &valRes); err != nil {
		t.Fatalf("decode validate JSON: %v", err)
	}
	if !valRes.Valid() || valRes.PackID != "recipes/sample-health-watch" {
		t.Fatalf("unexpected single-pack validation result: %+v", valRes)
	}

	// 3. faberctl catalog test <repoDir> validates and executes offline evals under evals/
	var testOut, testErr bytes.Buffer
	if err := Run(ctx, []string{"catalog", "test", repoDir}, Options{
		Stdout: &testOut,
		Stderr: &testErr,
	}); err != nil {
		t.Fatalf("catalog test failed: %v (stdout=%s stderr=%s)", err, testOut.String(), testErr.String())
	}
	if !strings.Contains(testOut.String(), "sample-health-watch-healthy-noop") || !strings.Contains(testOut.String(), "PASS") {
		t.Fatalf("expected passing eval report in catalog test output, got:\n%s", testOut.String())
	}

	// 4. faberctl catalog build <repoDir> and --out-index <custom>
	var buildOut bytes.Buffer
	if err := Run(ctx, []string{"catalog", "build", repoDir}, Options{
		Stdout: &buildOut,
		Stderr: &bytes.Buffer{},
	}); err != nil {
		t.Fatalf("catalog build default failed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(repoDir, "index.json")); err != nil {
		t.Fatalf("expected index.json to exist: %v", err)
	}

	customIdx := filepath.Join(t.TempDir(), "nested", "custom-index.json")
	var buildCustomOut bytes.Buffer
	if err := Run(ctx, []string{"catalog", "build", repoDir, "--out-index", customIdx, "--json"}, Options{
		Stdout: &buildCustomOut,
		Stderr: &bytes.Buffer{},
	}); err != nil {
		t.Fatalf("catalog build --out-index failed: %v", err)
	}
	rawIdx, err := os.ReadFile(customIdx)
	if err != nil {
		t.Fatalf("read custom index: %v", err)
	}
	idx, err := catalog.ParseIndex(rawIdx)
	if err != nil {
		t.Fatalf("ParseIndex: %v", err)
	}
	if len(idx.Packs) != 1 || idx.Packs[0].ID != "recipes/sample-health-watch" {
		t.Fatalf("unexpected built index packs: %+v", idx.Packs)
	}

	// 5. Invalid pack fails catalog validate cleanly.
	badPack := filepath.Join(t.TempDir(), "broken-pack")
	if err := os.MkdirAll(badPack, 0o750); err != nil {
		t.Fatalf("mkdir bad pack: %v", err)
	}
	if err := os.WriteFile(filepath.Join(badPack, "pack.yaml"), []byte("apiVersion: wrong/v1\nkind: Wrong\n"), 0o600); err != nil {
		t.Fatalf("write bad pack.yaml: %v", err)
	}
	if err := Run(ctx, []string{"catalog", "validate", badPack}, Options{
		Stdout: &bytes.Buffer{},
		Stderr: &bytes.Buffer{},
	}); err == nil {
		t.Fatal("expected catalog validate to fail on broken pack")
	}
}

func TestCLICatalogSearchInspectInstallDiffUpgrade(t *testing.T) {
	ctx := context.Background()
	localCat := filepath.Join(t.TempDir(), "local-cat")
	if err := catalog.InitCatalogRepo(localCat, "local-cat"); err != nil {
		t.Fatalf("InitCatalogRepo: %v", err)
	}
	sourceArg := "dir://" + localCat

	// 1. search (table + JSON + filters)
	var searchTable bytes.Buffer
	if err := Run(ctx, []string{"catalog", "search", "sample-health", "--category", "recipes", "--tier", "readonly", "--source", sourceArg}, Options{
		Stdout: &searchTable,
		Stderr: &bytes.Buffer{},
	}); err != nil {
		t.Fatalf("catalog search table failed: %v", err)
	}
	if !strings.Contains(searchTable.String(), "recipes/sample-health-watch") {
		t.Fatalf("expected recipes/sample-health-watch in search table:\n%s", searchTable.String())
	}

	var searchJSON bytes.Buffer
	if err := Run(ctx, []string{"catalog", "search", "--category", "recipes", "--source", sourceArg, "-o", "json"}, Options{
		Stdout: &searchJSON,
		Stderr: &bytes.Buffer{},
	}); err != nil {
		t.Fatalf("catalog search json failed: %v", err)
	}
	var searchPayload struct {
		Items []catalog.IndexEntry `json:"items"`
		Count int                  `json:"count"`
	}
	if err := json.Unmarshal(searchJSON.Bytes(), &searchPayload); err != nil {
		t.Fatalf("decode search json: %v", err)
	}
	if searchPayload.Count < 2 {
		t.Fatalf("expected embedded + local recipes, got count=%d", searchPayload.Count)
	}

	// 2. inspect (table + JSON)
	var inspectOut bytes.Buffer
	if err := Run(ctx, []string{"catalog", "inspect", "recipes/sample-health-watch", "--source", sourceArg}, Options{
		Stdout: &inspectOut,
		Stderr: &bytes.Buffer{},
	}); err != nil {
		t.Fatalf("catalog inspect table failed: %v", err)
	}
	if !strings.Contains(inspectOut.String(), "RBAC Delta:") || !strings.Contains(inspectOut.String(), "Template Preview:") {
		t.Fatalf("unexpected inspect output:\n%s", inspectOut.String())
	}

	var inspectJSON bytes.Buffer
	if err := Run(ctx, []string{"catalog", "inspect", "recipes/sample-health-watch", "--source", sourceArg, "-o", "json"}, Options{
		Stdout: &inspectJSON,
		Stderr: &bytes.Buffer{},
	}); err != nil {
		t.Fatalf("catalog inspect json failed: %v", err)
	}
	if !strings.Contains(inspectJSON.String(), `"templateYaml"`) {
		t.Fatalf("expected templateYaml in inspect JSON:\n%s", inspectJSON.String())
	}

	// 3. install to stdout (pure YAML on stdout, RBACDelta on stderr, zero apply)
	applyCalled := false
	var stdoutYAML, stderrSummary bytes.Buffer
	if err := Run(ctx, []string{
		"catalog", "install", "recipes/sample-health-watch",
		"--source", sourceArg,
		"--namespace", "platform-ops",
		"--set", "targetNamespace=payments",
		"--set", "appLabel=ledger",
	}, Options{
		Stdout: &stdoutYAML,
		Stderr: &stderrSummary,
		KubectlApplyFunc: func(_ context.Context, _ string, _ string) (string, error) {
			applyCalled = true
			return "", nil
		},
	}); err != nil {
		t.Fatalf("catalog install stdout failed: %v (stderr=%s)", err, stderrSummary.String())
	}
	if applyCalled {
		t.Fatal("expected KubectlApplyFunc NOT to be called without --apply")
	}
	if !strings.HasPrefix(stdoutYAML.String(), catalog.CatalogHeaderPrefix) {
		t.Fatalf("stdout YAML missing provenance header:\n%s", stdoutYAML.String())
	}
	if !strings.Contains(stdoutYAML.String(), "namespace: platform-ops") || !strings.Contains(stdoutYAML.String(), "app: ledger") {
		t.Fatalf("stdout YAML missing substituted params:\n%s", stdoutYAML.String())
	}
	if !strings.Contains(stderrSummary.String(), "RBAC Delta:") {
		t.Fatalf("expected RBACDelta summary on stderr, got:\n%s", stderrSummary.String())
	}

	// 4. install to --out-dir (writes declarative YAML, prints RBACDelta to stdout)
	installDir := t.TempDir()
	var outDirStdout bytes.Buffer
	if err := Run(ctx, []string{
		"catalog", "install", "recipes/sample-health-watch",
		"--source", sourceArg,
		"--out-dir", installDir,
		"--namespace", "platform-ops",
		"--set", "targetNamespace=payments",
		"--set", "appLabel=ledger",
	}, Options{
		Stdout: &outDirStdout,
		Stderr: &bytes.Buffer{},
		KubectlApplyFunc: func(_ context.Context, _ string, _ string) (string, error) {
			applyCalled = true
			return "", nil
		},
	}); err != nil {
		t.Fatalf("catalog install --out-dir failed: %v", err)
	}
	if applyCalled {
		t.Fatal("expected KubectlApplyFunc NOT to be called without --apply")
	}
	if !strings.Contains(outDirStdout.String(), "RBAC Delta:") || !strings.Contains(outDirStdout.String(), "recipes-sample-health-watch.yaml") {
		t.Fatalf("unexpected --out-dir stdout:\n%s", outDirStdout.String())
	}
	writtenFile := filepath.Join(installDir, "recipes-sample-health-watch.yaml")
	if _, err := os.Stat(writtenFile); err != nil {
		t.Fatalf("expected written file %s: %v", writtenFile, err)
	}

	// 5. install with explicit --apply invokes KubectlApplyFunc.
	var appliedDoc string
	var applyStdout bytes.Buffer
	if err := Run(ctx, []string{
		"catalog", "install", "recipes/sample-health-watch",
		"--source", sourceArg,
		"--namespace", "platform-ops",
		"--apply",
	}, Options{
		Stdout: &applyStdout,
		Stderr: &bytes.Buffer{},
		KubectlApplyFunc: func(_ context.Context, yamlDoc string, _ string) (string, error) {
			applyCalled = true
			appliedDoc = yamlDoc
			return "policytemplate.faberops.dev/sample-health-watch configured", nil
		},
	}); err != nil {
		t.Fatalf("catalog install --apply failed: %v", err)
	}
	if !applyCalled || !strings.Contains(appliedDoc, "kind: PolicyTemplate") {
		t.Fatalf("expected KubectlApplyFunc to receive rendered YAML, called=%v", applyCalled)
	}

	// 6. diff reports up-to-date before upstream change.
	var diffClean bytes.Buffer
	if err := Run(ctx, []string{"catalog", "diff", installDir, "--source", sourceArg}, Options{
		Stdout: &diffClean,
		Stderr: &bytes.Buffer{},
	}); err != nil {
		t.Fatalf("catalog diff (up-to-date) failed: %v", err)
	}
	if !strings.Contains(diffClean.String(), "up to date") {
		t.Fatalf("expected up to date in diff output:\n%s", diffClean.String())
	}

	// Bump local catalog pack version 0.1.0 -> 0.2.0.
	packYAMLPath := filepath.Join(localCat, "recipes", "sample-health-watch", "pack.yaml")
	rawPack, err := os.ReadFile(packYAMLPath)
	if err != nil {
		t.Fatalf("read pack.yaml: %v", err)
	}
	updatedPack := strings.Replace(string(rawPack), "version: 0.1.0", "version: 0.2.0", 1)
	if err := os.WriteFile(packYAMLPath, []byte(updatedPack), 0o600); err != nil {
		t.Fatalf("write bumped pack.yaml: %v", err)
	}

	// 7. diff detects upgrade available with unified diff.
	var diffUp bytes.Buffer
	if err := Run(ctx, []string{"catalog", "diff", installDir, "--source", sourceArg}, Options{
		Stdout: &diffUp,
		Stderr: &bytes.Buffer{},
	}); err != nil {
		t.Fatalf("catalog diff (upgrade available) failed: %v", err)
	}
	if !strings.Contains(diffUp.String(), "upgrade available 0.1.0 -> 0.2.0") {
		t.Fatalf("expected upgrade available in diff output:\n%s", diffUp.String())
	}

	// 8. upgrade --dry-run does not modify disk.
	beforeUpgrade, err := os.ReadFile(writtenFile)
	if err != nil {
		t.Fatalf("read writtenFile before dry-run: %v", err)
	}
	var dryOut bytes.Buffer
	if err := Run(ctx, []string{"catalog", "upgrade", installDir, "--source", sourceArg, "--dry-run"}, Options{
		Stdout: &dryOut,
		Stderr: &bytes.Buffer{},
	}); err != nil {
		t.Fatalf("catalog upgrade --dry-run failed: %v", err)
	}
	if !strings.Contains(dryOut.String(), "would upgrade 0.1.0 -> 0.2.0") {
		t.Fatalf("expected dry-run upgrade preview:\n%s", dryOut.String())
	}
	afterDry, err := os.ReadFile(writtenFile)
	if err != nil {
		t.Fatalf("read writtenFile after dry-run: %v", err)
	}
	if string(afterDry) != string(beforeUpgrade) {
		t.Fatal("catalog upgrade --dry-run modified file on disk")
	}

	// 9. real upgrade rewrites file preserving params.
	var upgradeOut bytes.Buffer
	if err := Run(ctx, []string{"catalog", "upgrade", installDir, "--source", sourceArg}, Options{
		Stdout: &upgradeOut,
		Stderr: &bytes.Buffer{},
	}); err != nil {
		t.Fatalf("catalog upgrade failed: %v", err)
	}
	if !strings.Contains(upgradeOut.String(), "upgraded 0.1.0 -> 0.2.0") {
		t.Fatalf("unexpected upgrade stdout:\n%s", upgradeOut.String())
	}
	afterUpgrade, err := os.ReadFile(writtenFile)
	if err != nil {
		t.Fatalf("read upgraded file: %v", err)
	}
	if !strings.Contains(string(afterUpgrade), "0.2.0") || !strings.Contains(string(afterUpgrade), "app: ledger") {
		t.Fatalf("upgraded YAML missing new version or preserved params:\n%s", string(afterUpgrade))
	}
}

type mockCLIOCIRegistry struct {
	mu           sync.Mutex
	expectedAuth string
	blobs        map[string][]byte
	manifests    map[string][]byte
	lastAuthSeen string
}

func newMockCLIOCIRegistry(t *testing.T, expectedAuth string) (*httptest.Server, *mockCLIOCIRegistry) {
	t.Helper()
	reg := &mockCLIOCIRegistry{
		expectedAuth: expectedAuth,
		blobs:        make(map[string][]byte),
		manifests:    make(map[string][]byte),
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reg.mu.Lock()
		reg.lastAuthSeen = r.Header.Get("Authorization")
		expected := reg.expectedAuth
		reg.mu.Unlock()

		if expected != "" && r.Header.Get("Authorization") != expected {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}

		// POST /v2/<repo>/blobs/uploads/
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/blobs/uploads/") {
			w.Header().Set("Location", r.URL.Path+"upload-1")
			w.WriteHeader(http.StatusAccepted)
			return
		}
		// PUT /v2/<repo>/blobs/uploads/upload-1?digest=sha256:...
		if r.Method == http.MethodPut && strings.Contains(r.URL.Path, "/blobs/uploads/") {
			digest := r.URL.Query().Get("digest")
			body, err := io.ReadAll(r.Body)
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			sum := sha256.Sum256(body)
			gotDigest := "sha256:" + hex.EncodeToString(sum[:])
			if digest != gotDigest {
				http.Error(w, "digest mismatch", http.StatusBadRequest)
				return
			}
			reg.mu.Lock()
			reg.blobs[digest] = body
			reg.mu.Unlock()
			w.Header().Set("Docker-Content-Digest", digest)
			w.WriteHeader(http.StatusCreated)
			return
		}
		// GET /v2/<repo>/blobs/<digest>
		if r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/blobs/") {
			idx := strings.Index(r.URL.Path, "/blobs/")
			digest := r.URL.Path[idx+len("/blobs/"):]
			reg.mu.Lock()
			blob, ok := reg.blobs[digest]
			reg.mu.Unlock()
			if !ok {
				http.NotFound(w, r)
				return
			}
			w.WriteHeader(http.StatusOK)
			if _, err := w.Write(blob); err != nil {
				t.Errorf("write blob: %v", err)
			}
			return
		}
		// PUT /v2/<repo>/manifests/<ref>
		if r.Method == http.MethodPut && strings.Contains(r.URL.Path, "/manifests/") {
			body, err := io.ReadAll(r.Body)
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			sum := sha256.Sum256(body)
			digest := "sha256:" + hex.EncodeToString(sum[:])
			reg.mu.Lock()
			reg.manifests[r.URL.Path] = body
			reg.mu.Unlock()
			w.Header().Set("Docker-Content-Digest", digest)
			w.WriteHeader(http.StatusCreated)
			return
		}
		// GET /v2/<repo>/manifests/<ref>
		if r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/manifests/") {
			reg.mu.Lock()
			manifest, ok := reg.manifests[r.URL.Path]
			reg.mu.Unlock()
			if !ok {
				http.NotFound(w, r)
				return
			}
			sum := sha256.Sum256(manifest)
			w.Header().Set("Content-Type", "application/vnd.oci.image.manifest.v1+json")
			w.Header().Set("Docker-Content-Digest", "sha256:"+hex.EncodeToString(sum[:]))
			w.WriteHeader(http.StatusOK)
			if _, err := w.Write(manifest); err != nil {
				t.Errorf("write manifest: %v", err)
			}
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv, reg
}

func TestCLICatalogPublishAndOCISearch(t *testing.T) {
	ctx := context.Background()
	catDir := filepath.Join(t.TempDir(), "oci-cat")
	if err := catalog.InitCatalogRepo(catDir, "oci-cat"); err != nil {
		t.Fatalf("InitCatalogRepo: %v", err)
	}

	srv, reg := newMockCLIOCIRegistry(t, "Bearer push-secret-token")
	parsedURL, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatalf("parse mock registry URL: %v", err)
	}
	ociRef := fmt.Sprintf("oci://%s/faberops/test-catalog:v1.7.0", parsedURL.Host)
	testOCIOpts := &catalog.OCIOptions{
		AllowLoopback:  true,
		AllowPlainHTTP: true,
	}

	// 1. Publish with explicit --token flag succeeds.
	var pubOut bytes.Buffer
	if err := Run(ctx, []string{"catalog", "publish", catDir, ociRef, "--token", "push-secret-token", "--json"}, Options{
		Stdout:         &pubOut,
		Stderr:         &bytes.Buffer{},
		CatalogOCIOpts: testOCIOpts,
		EnvLookup: func(string) (string, bool) {
			return "", false
		},
	}); err != nil {
		t.Fatalf("catalog publish --token failed: %v", err)
	}
	var pushRes catalog.PushResult
	if err := json.Unmarshal(pubOut.Bytes(), &pushRes); err != nil {
		t.Fatalf("decode publish JSON: %v", err)
	}
	if pushRes.PackCount != 1 || !strings.HasPrefix(pushRes.Digest, "sha256:") {
		t.Fatalf("unexpected publish result: %+v", pushRes)
	}

	// 2. Publish with FABER_CATALOG_TOKEN env var (and verify FABER_TOKEN is NOT leaked).
	var pubEnvOut bytes.Buffer
	if err := Run(ctx, []string{"catalog", "publish", catDir, ociRef}, Options{
		Stdout:         &pubEnvOut,
		Stderr:         &bytes.Buffer{},
		CatalogOCIOpts: testOCIOpts,
		EnvLookup: func(key string) (string, bool) {
			switch key {
			case "FABER_CATALOG_TOKEN":
				return "push-secret-token", true
			case "FABER_TOKEN":
				return "must-not-leak-api-token", true
			default:
				return "", false
			}
		},
	}); err != nil {
		t.Fatalf("catalog publish via FABER_CATALOG_TOKEN failed: %v", err)
	}
	if !strings.Contains(pubEnvOut.String(), "Published catalog artifact") {
		t.Fatalf("unexpected publish output:\n%s", pubEnvOut.String())
	}

	// Verify FABER_TOKEN alone is NOT sent to OCI registry when FABER_CATALOG_TOKEN is unset.
	if err := Run(ctx, []string{"catalog", "publish", catDir, ociRef}, Options{
		Stdout:         &bytes.Buffer{},
		Stderr:         &bytes.Buffer{},
		CatalogOCIOpts: testOCIOpts,
		EnvLookup: func(key string) (string, bool) {
			if key == "FABER_TOKEN" {
				return "must-not-leak-api-token", true
			}
			return "", false
		},
	}); err == nil {
		t.Fatal("expected unauthorized publish when only FABER_TOKEN is set")
	}
	reg.mu.Lock()
	lastAuth := reg.lastAuthSeen
	reg.mu.Unlock()
	if strings.Contains(lastAuth, "must-not-leak") {
		t.Fatalf("FABER_TOKEN leaked to OCI registry: %q", lastAuth)
	}

	// 3. Search directly against the published OCI artifact using FABER_CATALOG_TOKEN.
	var searchOut bytes.Buffer
	if err := Run(ctx, []string{"catalog", "search", "sample-health", "--source", ociRef, "-o", "json"}, Options{
		Stdout:         &searchOut,
		Stderr:         &bytes.Buffer{},
		CatalogOCIOpts: testOCIOpts,
		EnvLookup: func(key string) (string, bool) {
			if key == "FABER_CATALOG_TOKEN" {
				return "push-secret-token", true
			}
			return "", false
		},
	}); err != nil {
		t.Fatalf("catalog search against published OCI ref failed: %v", err)
	}
	if !strings.Contains(searchOut.String(), "recipes/sample-health-watch") {
		t.Fatalf("expected published pack in OCI search output:\n%s", searchOut.String())
	}
}
