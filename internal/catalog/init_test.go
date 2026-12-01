package catalog

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestInitCatalogRepoScaffoldAndValidate(t *testing.T) {
	t.Parallel()

	target := filepath.Join(t.TempDir(), "acme-catalog")
	if err := InitCatalogRepo(target, "acme-catalog"); err != nil {
		t.Fatalf("InitCatalogRepo: %v", err)
	}

	requiredPaths := []string{
		"playbooks",
		"connectors",
		"signatures",
		"validators",
		filepath.Join("playbooks", "sample-health-watch", "pack.yaml"),
		filepath.Join("playbooks", "sample-health-watch", "playbook.yaml"),
		filepath.Join("playbooks", "sample-health-watch", "README.md"),
		filepath.Join("playbooks", "sample-health-watch", "evals", "positive.yaml"),
		filepath.Join("playbooks", "sample-health-watch", "evals", "negative-noop.yaml"),
		filepath.Join("playbooks", "sample-health-watch", "evals", "safety-refusal.yaml"),
		filepath.Join("playbooks", "sample-health-watch", "evals", "degraded-upstream.yaml"),
		filepath.Join("playbooks", "sample-health-watch", "evals", "regression-bad-diff.yaml"),
		filepath.Join("connectors", "llm", "pack.yaml"),
		filepath.Join("signatures", "k8s-oom-crashloop", "signature.yaml"),
		filepath.Join("validators", "base", "repository.yaml"),
		"index.json",
		"README.md",
		filepath.Join(".github", "workflows", "validate.yaml"),
	}
	for _, rel := range requiredPaths {
		if _, err := os.Stat(filepath.Join(target, rel)); err != nil {
			t.Errorf("expected scaffolded path %s to exist: %v", rel, err)
		}
	}

	workflowBytes, err := os.ReadFile(filepath.Join(target, ".github", "workflows", "validate.yaml"))
	if err != nil {
		t.Fatalf("read validate.yaml: %v", err)
	}
	if !strings.Contains(string(workflowBytes), "faberctl catalog validate") {
		t.Errorf("validate.yaml missing faberctl catalog validate step:\n%s", string(workflowBytes))
	}

	res, err := ValidateCatalogDir(target)
	if err != nil || !res.Valid() {
		t.Fatalf("scaffolded catalog failed ValidateCatalogDir: %v", err)
	}

	if err := InitCatalogRepo(target, "acme-catalog"); err == nil {
		t.Fatal("expected InitCatalogRepo to refuse overwriting an existing catalog directory")
	}

	for _, badName := range []string{"", "UPPER_CASE", "../escape", "has space"} {
		if err := InitCatalogRepo(t.TempDir(), badName); err == nil {
			t.Errorf("expected invalid catalog name %q to be rejected", badName)
		}
	}
}
