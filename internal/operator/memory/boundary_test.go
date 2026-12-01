package memory_test

import (
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// TestTrustPromotionNeverDependsOnMemory enforces the hard architectural
// boundary invariant: internal/operator/trust must never import operational
// memory or persistence stores. Trust promotion reads only AutomationRun.status.verification.
func TestTrustPromotionNeverDependsOnMemory(t *testing.T) {
	t.Parallel()

	trustDir := filepath.Join("..", "trust")
	fset := token.NewFileSet()
	checked := 0

	forbidden := []string{
		"github.com/faberops/faber/internal/operator/memory",
		"github.com/faberops/faber/internal/store",
	}

	err := filepath.WalkDir(trustDir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		file, err := parser.ParseFile(fset, path, nil, parser.ImportsOnly)
		if err != nil {
			t.Fatalf("parse imports of %s: %v", path, err)
		}
		checked++
		for _, imp := range file.Imports {
			importPath, err := strconv.Unquote(imp.Path.Value)
			if err != nil {
				t.Fatalf("unquote import in %s: %v", path, err)
			}
			for _, bad := range forbidden {
				if importPath == bad || strings.HasPrefix(importPath, bad+"/") {
					t.Errorf("trust boundary violation: %s imports %q (memory must never feed trust promotion)", path, importPath)
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk internal/operator/trust: %v", err)
	}
	if checked == 0 {
		t.Fatal("expected at least one Go source file in internal/operator/trust")
	}
}
