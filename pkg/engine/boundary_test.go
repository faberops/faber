package engine_test

import (
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

const modulePrefix = "github.com/faberops/faber"

var apacheSDKSubtrees = []string{
	"pkg/engine",
	"internal/engine",
	"internal/observability",
	"internal/store",
}

var forbiddenSDKImportPrefixes = []string{
	"github.com/faberops/faber/internal/operator",
	"github.com/faberops/faber/api/v1alpha1",
	"github.com/faberops/faber/internal/ui",
	"github.com/faberops/faber/internal/store",
}

// TestSDKPackageBoundary enforces that the public pkg/engine SDK never imports
// GitOps controllers, CRD API types, the Web UI server, or persistence drivers.
func TestSDKPackageBoundary(t *testing.T) {
	t.Parallel()

	fset := token.NewFileSet()
	checkedFiles := 0

	err := filepath.WalkDir(".", func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}

		file, err := parser.ParseFile(fset, path, nil, parser.ImportsOnly)
		if err != nil {
			t.Fatalf("parse imports of %s: %v", path, err)
		}
		checkedFiles++

		for _, imp := range file.Imports {
			importPath, err := strconv.Unquote(imp.Path.Value)
			if err != nil {
				t.Fatalf("unquote import %s in %s: %v", imp.Path.Value, path, err)
			}
			for _, forbidden := range forbiddenSDKImportPrefixes {
				if importPath == forbidden || strings.HasPrefix(importPath, forbidden+"/") {
					t.Errorf("pkg/engine boundary violation: %s imports forbidden package %q", path, importPath)
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk pkg/engine: %v", err)
	}
	if checkedFiles == 0 {
		t.Fatal("expected to inspect at least one Go source file under pkg/engine/")
	}
}

// TestApacheSDKLicenseBoundary verifies that every package transitively imported
// by pkg/engine within module github.com/faberops/faber resides inside the four
// Apache-2.0 licensed subtrees and that each subtree carries an Apache-2.0 LICENSE file.
func TestApacheSDKLicenseBoundary(t *testing.T) {
	t.Parallel()

	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("resolve repo root: %v", err)
	}
	if _, err := os.Stat(filepath.Join(repoRoot, "go.mod")); err != nil {
		t.Fatalf("expected go.mod at repo root %s: %v", repoRoot, err)
	}

	for _, rel := range apacheSDKSubtrees {
		licensePath := filepath.Join(repoRoot, filepath.FromSlash(rel), "LICENSE")
		data, readErr := os.ReadFile(licensePath)
		if readErr != nil {
			t.Errorf("missing Apache-2.0 LICENSE in %s: %v", rel, readErr)
			continue
		}
		text := string(data)
		if !strings.Contains(text, "Apache License") || !strings.Contains(text, "Version 2.0, January 2004") {
			t.Errorf("%s does not contain the Apache License 2.0 header", licensePath)
		}
	}

	// Discover all non-test Go package directories under pkg/engine as BFS seeds.
	queue := []string{}
	seen := map[string]bool{}
	pkgRoot := filepath.Join(repoRoot, "pkg", "engine")
	err = filepath.WalkDir(pkgRoot, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		relDir, relErr := filepath.Rel(repoRoot, filepath.Dir(path))
		if relErr != nil {
			return relErr
		}
		importPath := modulePrefix + "/" + filepath.ToSlash(relDir)
		if !seen[importPath] {
			seen[importPath] = true
			queue = append(queue, importPath)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk pkg/engine: %v", err)
	}
	if len(queue) == 0 {
		t.Fatal("expected at least one Go package under pkg/engine")
	}

	fset := token.NewFileSet()
	visitedCount := 0
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		visitedCount++

		relPkg := strings.TrimPrefix(cur, modulePrefix+"/")
		if !isWithinApacheSDKSubtree(relPkg) {
			t.Errorf("pkg/engine transitive dependency %q is outside Apache-2.0 subtrees %v", cur, apacheSDKSubtrees)
			continue
		}

		pkgDir := filepath.Join(repoRoot, filepath.FromSlash(relPkg))
		entries, readErr := os.ReadDir(pkgDir)
		if readErr != nil {
			t.Fatalf("read package directory %s for %s: %v", pkgDir, cur, readErr)
		}
		for _, entry := range entries {
			if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".go") || strings.HasSuffix(entry.Name(), "_test.go") {
				continue
			}
			filePath := filepath.Join(pkgDir, entry.Name())
			file, parseErr := parser.ParseFile(fset, filePath, nil, parser.ImportsOnly)
			if parseErr != nil {
				t.Fatalf("parse imports of %s: %v", filePath, parseErr)
			}
			for _, imp := range file.Imports {
				importPath, unqErr := strconv.Unquote(imp.Path.Value)
				if unqErr != nil {
					t.Fatalf("unquote import %s in %s: %v", imp.Path.Value, filePath, unqErr)
				}
				if importPath != modulePrefix && !strings.HasPrefix(importPath, modulePrefix+"/") {
					continue
				}
				if !seen[importPath] {
					seen[importPath] = true
					queue = append(queue, importPath)
				}
			}
		}
	}

	if visitedCount < 2 {
		t.Fatalf("expected transitive closure of pkg/engine to include internal SDK packages, visited only %d package(s)", visitedCount)
	}
}

func isWithinApacheSDKSubtree(relPkg string) bool {
	for _, subtree := range apacheSDKSubtrees {
		if relPkg == subtree || strings.HasPrefix(relPkg, subtree+"/") {
			return true
		}
	}
	return false
}
