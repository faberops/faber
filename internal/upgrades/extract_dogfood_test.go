package upgrades

import (
	"strings"
	"testing"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
)

func applyOneChange(t *testing.T, orig []byte, ch VersionChange) string {
	t.Helper()
	edits, err := EditsForChange(ch)
	if err != nil {
		t.Fatalf("EditsForChange: %v", err)
	}
	out, err := ApplyPatch(orig, edits)
	if err != nil {
		t.Fatalf("ApplyPatch: %v", err)
	}
	return string(out)
}

func TestExtractDockerfile_ARGAndSurgicalPatch(t *testing.T) {
	content := "ARG GO_IMAGE=golang:1.24.1-alpine@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa\n" +
		"ARG NODE_VER=22.11.0\n" +
		"FROM ${GO_IMAGE} AS builder\n" +
		"FROM node:${NODE_VER}-alpine AS ui\n" +
		"FROM scratch\n"
	deps, err := ScanFiles(map[string][]byte{"Dockerfile": []byte(content)}, ScanOptions{
		Managers: []faberv1beta1.DependencyManager{faberv1beta1.DependencyManagerDockerfile},
	})
	if err != nil || len(deps) != 2 {
		t.Fatalf("expected 2 ARG base images, got %d err=%v: %+v", len(deps), err, deps)
	}
	patched := applyOneChange(t, []byte(content), VersionChange{Dependency: deps[1], NewVersion: "22.12.0"})
	if !strings.Contains(patched, "ARG NODE_VER=22.12.0") || !strings.Contains(patched, "FROM node:${NODE_VER}-alpine") {
		t.Fatalf("ARG patch failed: %s", patched)
	}
}

func TestExtractGoModAndPackageJSON_WithSurgicalPatch(t *testing.T) {
	goMod := "module example.com/app\n\ngo 1.27\n\nrequire (\n\tgithub.com/foo/bar v1.2.3\n\tgithub.com/baz/indirect v0.4.0 // indirect\n)\n"
	pkgJSON := "{\n  \"dependencies\": {\n    \"react\": \"^19.3.1\",\n    \"local\": \"workspace:*\"\n  },\n  \"devDependencies\": {\n    \"@vitejs/plugin-react\": \"5.1.0\"\n  }\n}\n"
	deps, err := ScanFiles(map[string][]byte{"go.mod": []byte(goMod), "ui/package.json": []byte(pkgJSON)}, ScanOptions{
		Managers: []faberv1beta1.DependencyManager{faberv1beta1.DependencyManagerGoMod, faberv1beta1.DependencyManagerNPM},
	})
	if err != nil || len(deps) != 3 {
		t.Fatalf("expected 3 direct deps, got %d err=%v: %+v", len(deps), err, deps)
	}
	patchedMod := applyOneChange(t, []byte(goMod), VersionChange{Dependency: deps[0], NewVersion: "v1.3.0"})
	if !strings.Contains(patchedMod, "github.com/foo/bar v1.3.0") {
		t.Fatalf("go.mod patch failed: %s", patchedMod)
	}
	patchedPkg := applyOneChange(t, []byte(pkgJSON), VersionChange{Dependency: deps[1], NewVersion: "19.3.2"})
	if !strings.Contains(patchedPkg, "\"react\": \"^19.3.2\"") {
		t.Fatalf("package.json patch failed: %s", patchedPkg)
	}
}
