package trigger_test

import (
	"bytes"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// TestTriggerStdlibOnlyBoundary enforces that pkg/trigger imports only packages
// from the Go standard library with zero internal, Kubernetes, third-party, or
// AGPL dependencies.
func TestTriggerStdlibOnlyBoundary(t *testing.T) {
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

		file, parseErr := parser.ParseFile(fset, path, nil, parser.ImportsOnly)
		if parseErr != nil {
			t.Fatalf("parse imports of %s: %v", path, parseErr)
		}
		checkedFiles++

		for _, imp := range file.Imports {
			importPath, unquoteErr := strconv.Unquote(imp.Path.Value)
			if unquoteErr != nil {
				t.Fatalf("unquote import %s in %s: %v", imp.Path.Value, path, unquoteErr)
			}
			if !isGoStdlibImport(importPath) {
				t.Errorf("pkg/trigger stdlib boundary violation: %s imports non-stdlib package %q", path, importPath)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk pkg/trigger: %v", err)
	}
	if checkedFiles == 0 {
		t.Fatal("expected to inspect at least one Go source file under pkg/trigger/")
	}
}

// TestTriggerApacheLicense verifies that pkg/trigger carries an Apache-2.0
// LICENSE file matching pkg/engine/LICENSE verbatim.
func TestTriggerApacheLicense(t *testing.T) {
	t.Parallel()

	triggerLicense, err := os.ReadFile("LICENSE")
	if err != nil {
		t.Fatalf("read pkg/trigger/LICENSE: %v", err)
	}
	text := string(triggerLicense)
	if !strings.Contains(text, "Apache License") || !strings.Contains(text, "Version 2.0, January 2004") {
		t.Fatal("pkg/trigger/LICENSE does not contain the Apache License 2.0 header")
	}

	engineLicensePath := filepath.Join("..", "engine", "LICENSE")
	engineLicense, err := os.ReadFile(engineLicensePath)
	if err != nil {
		t.Fatalf("read %s: %v", engineLicensePath, err)
	}
	if !bytes.Equal(triggerLicense, engineLicense) {
		t.Fatal("pkg/trigger/LICENSE does not match pkg/engine/LICENSE verbatim")
	}
}

func isGoStdlibImport(importPath string) bool {
	if importPath == "" || importPath == "C" || strings.HasPrefix(importPath, ".") {
		return false
	}
	firstSeg, _, _ := strings.Cut(importPath, "/")
	if strings.Contains(firstSeg, ".") {
		return false
	}
	if firstSeg == "internal" || firstSeg == "vendor" {
		return false
	}
	return true
}
