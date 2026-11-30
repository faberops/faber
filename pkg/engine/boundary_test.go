package engine_test

import (
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

var forbiddenSDKImportPrefixes = []string{
	"github.com/faberops/faber/internal/gitops",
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
