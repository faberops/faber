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
		"inputs",
		"tools",
		"outputs",
		"recipes",
		filepath.Join("recipes", "sample-health-watch", "pack.yaml"),
		filepath.Join("recipes", "sample-health-watch", "template.yaml"),
		filepath.Join("recipes", "sample-health-watch", "README.md"),
		filepath.Join("recipes", "sample-health-watch", "evals", "healthy-noop.yaml"),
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

	// Scaffolded repo must pass strict ValidateCatalogDir immediately with 0 issues.
	res, err := ValidateCatalogDir(target)
	if err != nil || !res.Valid() {
		t.Fatalf("scaffolded catalog failed ValidateCatalogDir: %v", err)
	}

	// Re-running InitCatalogRepo on an already-initialized directory must fail safely.
	if err := InitCatalogRepo(target, "acme-catalog"); err == nil {
		t.Fatal("expected InitCatalogRepo to refuse overwriting an existing catalog directory")
	}

	// Invalid catalog names must be rejected.
	for _, badName := range []string{"", "UPPER_CASE", "../escape", "has space"} {
		if err := InitCatalogRepo(t.TempDir(), badName); err == nil {
			t.Errorf("expected invalid catalog name %q to be rejected", badName)
		}
	}
}
