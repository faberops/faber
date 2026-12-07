package docgen

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestBumpChartVersionAndSyncVersions(t *testing.T) {
	dir := t.TempDir()
	chartDir := filepath.Join(dir, "charts", "faber")
	docsDir := filepath.Join(dir, "docs", "getting-started")
	if err := os.MkdirAll(chartDir, 0o750); err != nil {
		t.Fatalf("mkdir chart dir: %v", err)
	}
	if err := os.MkdirAll(docsDir, 0o750); err != nil {
		t.Fatalf("mkdir docs dir: %v", err)
	}

	chartYAML := strings.Join([]string{
		"apiVersion: v2",
		"name: faber",
		"version: 1.6.0",
		`appVersion: "v1.6.0"`,
		"dependencies:",
		"  - name: agent-sandbox",
		`    version: "0.1.5"`,
	}, "\n") + "\n"
	chartPath := filepath.Join(chartDir, "Chart.yaml")
	if err := os.WriteFile(chartPath, []byte(chartYAML), 0o600); err != nil {
		t.Fatalf("write Chart.yaml: %v", err)
	}

	readmeContent := strings.Join([]string{
		"# Faber",
		"```bash",
		"helm upgrade --install faber oci://ghcr.io/faberops/charts/faber \\",
		"  --version 1.6.0 \\",
		"  --namespace faber",
		"faberctl catalog build . --version 1.0.0 --out-index index.json",
		"```",
	}, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte(readmeContent), 0o600); err != nil {
		t.Fatalf("write README.md: %v", err)
	}

	upgradingContent := strings.Join([]string{
		"# Upgrading",
		"```bash",
		"helm pull oci://ghcr.io/faberops/charts/faber --version 1.5.0 --untar",
		"```",
		"```yaml",
		"image:",
		"  repository: ghcr.io/faberops/faber-controller",
		"  tag: v1.5.0",
		"sandbox:",
		"  image:",
		"    repository: ghcr.io/faberops/faber-sandbox",
		"    tag: v1.5.0",
		"thirdParty:",
		"  repository: ghcr.io/other/tool",
		"  tag: v2.3.4",
		"```",
		"Inline ref: `ghcr.io/faberops/faber-controller:v1.5.0`.",
	}, "\n") + "\n"
	upgradingPath := filepath.Join(docsDir, "upgrading.md")
	if err := os.WriteFile(upgradingPath, []byte(upgradingContent), 0o600); err != nil {
		t.Fatalf("write upgrading.md: %v", err)
	}

	// Bump Chart.yaml to 1.8.0 (also accepts v-prefixed input).
	info, err := BumpChartVersion(chartPath, "v1.8.0")
	if err != nil {
		t.Fatalf("BumpChartVersion: %v", err)
	}
	if info.Version != "1.8.0" || info.AppVersion != "v1.8.0" {
		t.Fatalf("unexpected ChartVersionInfo: %+v", info)
	}

	updatedChart, err := os.ReadFile(chartPath)
	if err != nil {
		t.Fatalf("read Chart.yaml: %v", err)
	}
	if !strings.Contains(string(updatedChart), "version: 1.8.0\n") ||
		!strings.Contains(string(updatedChart), `appVersion: "v1.8.0"`) ||
		!strings.Contains(string(updatedChart), `version: "0.1.5"`) {
		t.Fatalf("Chart.yaml bump corrupted fields or dependency version:\n%s", string(updatedChart))
	}

	// CheckVersionParity must flag stale --version, tag:, and image refs before sync.
	mdFiles, err := DiscoverMarkdownFiles(dir)
	if err != nil {
		t.Fatalf("DiscoverMarkdownFiles: %v", err)
	}
	if issues := CheckVersionParity(chartPath, dir, mdFiles); len(issues) < 5 {
		t.Fatalf("expected at least 5 version parity issues before sync, got %d: %v", len(issues), issues)
	}

	// SyncVersions must update all Faber pins while preserving catalog and third-party versions.
	changed, err := SyncVersions(dir)
	if err != nil {
		t.Fatalf("SyncVersions: %v", err)
	}
	if len(changed) != 2 {
		t.Fatalf("expected 2 changed files, got %v", changed)
	}

	readmeAfter, err := os.ReadFile(filepath.Join(dir, "README.md"))
	if err != nil {
		t.Fatalf("read README.md: %v", err)
	}
	if !strings.Contains(string(readmeAfter), "--version 1.8.0") {
		t.Fatalf("README.md not updated:\n%s", string(readmeAfter))
	}
	if !strings.Contains(string(readmeAfter), "faberctl catalog build . --version 1.0.0") {
		t.Fatalf("faberctl catalog --version should not be rewritten:\n%s", string(readmeAfter))
	}

	upgradingAfter, err := os.ReadFile(upgradingPath)
	if err != nil {
		t.Fatalf("read upgrading.md: %v", err)
	}
	for _, want := range []string{
		"--version 1.8.0",
		"tag: v1.8.0",
		"ghcr.io/faberops/faber-controller:v1.8.0",
		"tag: v2.3.4",
	} {
		if !strings.Contains(string(upgradingAfter), want) {
			t.Fatalf("upgrading.md missing %q:\n%s", want, string(upgradingAfter))
		}
	}

	// Second SyncVersions run must be a no-op (idempotent).
	changedAgain, err := SyncVersions(dir)
	if err != nil {
		t.Fatalf("second SyncVersions: %v", err)
	}
	if len(changedAgain) != 0 {
		t.Fatalf("expected idempotent SyncVersions, got changes: %v", changedAgain)
	}

	// CheckVersionParity must now pass with zero issues.
	if issues := CheckVersionParity(chartPath, dir, mdFiles); len(issues) != 0 {
		t.Fatalf("expected 0 parity issues after sync, got %v", issues)
	}
}

func TestSyncVersionsUpdatesDockerCompose(t *testing.T) {
	dir := t.TempDir()
	chartDir := filepath.Join(dir, "charts", "faber")
	composeDir := filepath.Join(dir, "deploy", "docker")
	for _, d := range []string{chartDir, composeDir, filepath.Join(dir, "docs")} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}

	chartYAML := strings.Join([]string{
		"apiVersion: v2",
		"name: faber",
		"version: 1.6.0",
		`appVersion: "v1.6.0"`,
	}, "\n") + "\n"
	chartPath := filepath.Join(chartDir, "Chart.yaml")
	if err := os.WriteFile(chartPath, []byte(chartYAML), 0o600); err != nil {
		t.Fatalf("write Chart.yaml: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("# Faber\n"), 0o600); err != nil {
		t.Fatalf("write README.md: %v", err)
	}

	composeContent := strings.Join([]string{
		"services:",
		"  faber:",
		"    image: ghcr.io/faberops/faber-standalone:v1.5.0",
		"  proba:",
		"    image: ghcr.io/faberops/proba:v1.5.0",
		"  cache:",
		"    image: docker.io/library/redis:7.2.0",
	}, "\n") + "\n"
	composePath := filepath.Join(composeDir, "docker-compose.yml")
	if err := os.WriteFile(composePath, []byte(composeContent), 0o600); err != nil {
		t.Fatalf("write docker-compose.yml: %v", err)
	}

	// A stale Compose file must fail the version parity check.
	mdFiles, err := DiscoverMarkdownFiles(dir)
	if err != nil {
		t.Fatalf("DiscoverMarkdownFiles: %v", err)
	}
	issues := CheckVersionParity(chartPath, dir, mdFiles)
	if len(issues) != 2 {
		t.Fatalf("expected 2 stale Compose image issues before sync, got %d: %v", len(issues), issues)
	}
	for _, issue := range issues {
		if !strings.Contains(issue, "deploy/docker/docker-compose.yml") {
			t.Fatalf("expected a Compose issue, got %q", issue)
		}
	}

	changed, err := SyncVersions(dir)
	if err != nil {
		t.Fatalf("SyncVersions: %v", err)
	}
	if len(changed) != 1 || changed[0] != "deploy/docker/docker-compose.yml" {
		t.Fatalf("expected only the Compose file to change, got %v", changed)
	}

	composeAfter, err := os.ReadFile(composePath)
	if err != nil {
		t.Fatalf("read docker-compose.yml: %v", err)
	}
	for _, want := range []string{
		"ghcr.io/faberops/faber-standalone:v1.6.0",
		"ghcr.io/faberops/proba:v1.6.0",
		"docker.io/library/redis:7.2.0",
	} {
		if !strings.Contains(string(composeAfter), want) {
			t.Fatalf("docker-compose.yml missing %q:\n%s", want, string(composeAfter))
		}
	}

	if issues := CheckVersionParity(chartPath, dir, mdFiles); len(issues) != 0 {
		t.Fatalf("expected 0 parity issues after sync, got %v", issues)
	}
	changedAgain, err := SyncVersions(dir)
	if err != nil {
		t.Fatalf("second SyncVersions: %v", err)
	}
	if len(changedAgain) != 0 {
		t.Fatalf("expected idempotent SyncVersions, got changes: %v", changedAgain)
	}
}

// writeVersionRepo writes a minimal repository with chart appVersion v1.6.0,
// the given README.md and, when compose is not empty, the Compose file.
func writeVersionRepo(t *testing.T, readme, compose string) (dir, chartPath string) {
	t.Helper()
	dir = t.TempDir()
	chartDir := filepath.Join(dir, "charts", "faber")
	composeDir := filepath.Join(dir, "deploy", "docker")
	for _, d := range []string{chartDir, composeDir, filepath.Join(dir, "docs")} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	chartPath = filepath.Join(chartDir, "Chart.yaml")
	chartYAML := "apiVersion: v2\nname: faber\nversion: 1.6.0\nappVersion: \"v1.6.0\"\n"
	if err := os.WriteFile(chartPath, []byte(chartYAML), 0o600); err != nil {
		t.Fatalf("write Chart.yaml: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte(readme), 0o600); err != nil {
		t.Fatalf("write README.md: %v", err)
	}
	if compose != "" {
		if err := os.WriteFile(filepath.Join(composeDir, "docker-compose.yml"), []byte(compose), 0o600); err != nil {
			t.Fatalf("write docker-compose.yml: %v", err)
		}
	}
	return dir, chartPath
}

func TestComposeImageTagsMustMatchExactly(t *testing.T) {
	cases := []struct {
		name  string
		image string
		want  string
	}{
		{"no v prefix", "ghcr.io/faberops/faber-standalone:1.6.0", "image: ghcr.io/faberops/faber-standalone:v1.6.0\n"},
		{"latest", "ghcr.io/faberops/proba:latest", "image: ghcr.io/faberops/proba:v1.6.0\n"},
		{"no tag", "ghcr.io/faberops/proba", "image: ghcr.io/faberops/proba:v1.6.0\n"},
		{"suffix after version", "ghcr.io/faberops/faber-standalone:v1.6.0_debug", "image: ghcr.io/faberops/faber-standalone:v1.6.0\n"},
		{"quoted prerelease", `"ghcr.io/faberops/proba:v1.6.0-rc.1"`, `image: "ghcr.io/faberops/proba:v1.6.0"` + "\n"},
		{"digest", "ghcr.io/faberops/proba:v1.6.0@sha256:0123456789abcdef", "image: ghcr.io/faberops/proba:v1.6.0\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			compose := "services:\n  app:\n    image: " + tc.image + "\n"
			dir, chartPath := writeVersionRepo(t, "# Faber\n", compose)
			mdFiles, err := DiscoverMarkdownFiles(dir)
			if err != nil {
				t.Fatalf("DiscoverMarkdownFiles: %v", err)
			}
			issues := CheckVersionParity(chartPath, dir, mdFiles)
			if len(issues) != 1 || !strings.Contains(issues[0], "deploy/docker/docker-compose.yml:3") {
				t.Fatalf("expected 1 Compose issue for %s, got %v", tc.image, issues)
			}

			if _, err := SyncVersions(dir); err != nil {
				t.Fatalf("SyncVersions: %v", err)
			}
			after, err := os.ReadFile(filepath.Join(dir, "deploy", "docker", "docker-compose.yml"))
			if err != nil {
				t.Fatalf("read docker-compose.yml: %v", err)
			}
			if !strings.HasSuffix(string(after), "    "+tc.want) {
				t.Fatalf("expected Compose line %q, got:\n%s", tc.want, after)
			}
			if issues := CheckVersionParity(chartPath, dir, mdFiles); len(issues) != 0 {
				t.Fatalf("expected 0 parity issues after sync, got %v", issues)
			}
		})
	}
}

func TestSyncVersionsLeavesProbaPinsInMarkdown(t *testing.T) {
	readme := "# Faber\n\n    docker pull ghcr.io/faberops/proba:v1.2.0\n"
	dir, chartPath := writeVersionRepo(t, readme, "")
	mdFiles, err := DiscoverMarkdownFiles(dir)
	if err != nil {
		t.Fatalf("DiscoverMarkdownFiles: %v", err)
	}
	if issues := CheckVersionParity(chartPath, dir, mdFiles); len(issues) != 0 {
		t.Fatalf("expected Proba pin in Markdown to pass the check, got %v", issues)
	}
	changed, err := SyncVersions(dir)
	if err != nil {
		t.Fatalf("SyncVersions: %v", err)
	}
	if len(changed) != 0 {
		t.Fatalf("expected no changes, got %v", changed)
	}
}

func TestComposeImageKeySpellings(t *testing.T) {
	cases := []struct {
		name    string
		compose string
		want    string
	}{
		{"space before colon", "services:\n  app:\n    image : ghcr.io/faberops/proba:v1.5.0\n", "    image : ghcr.io/faberops/proba:v1.6.0\n"},
		{"double-quoted key", "services:\n  app:\n    \"image\": ghcr.io/faberops/proba:v1.5.0\n", "    \"image\": ghcr.io/faberops/proba:v1.6.0\n"},
		{"single-quoted value", "services:\n  app:\n    'image': 'ghcr.io/faberops/proba:v1.5.0' # pinned\n", "    'image': 'ghcr.io/faberops/proba:v1.6.0' # pinned\n"},
		{"flow mapping", "services:\n  app: {image: ghcr.io/faberops/faber-standalone:v1.5.0, read_only: true}\n", "  app: {image: ghcr.io/faberops/faber-standalone:v1.6.0, read_only: true}\n"},
		{"anchor and merge key", "x-base: &base\n  image: ghcr.io/faberops/proba:v1.5.0\nservices:\n  app:\n    <<: *base\n", "  image: ghcr.io/faberops/proba:v1.6.0\nservices:\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir, chartPath := writeVersionRepo(t, "# Faber\n", tc.compose)
			mdFiles, err := DiscoverMarkdownFiles(dir)
			if err != nil {
				t.Fatalf("DiscoverMarkdownFiles: %v", err)
			}
			if issues := CheckVersionParity(chartPath, dir, mdFiles); len(issues) != 1 {
				t.Fatalf("expected 1 stale Compose issue, got %v", issues)
			}
			if _, err := SyncVersions(dir); err != nil {
				t.Fatalf("SyncVersions: %v", err)
			}
			after, err := os.ReadFile(filepath.Join(dir, "deploy", "docker", "docker-compose.yml"))
			if err != nil {
				t.Fatalf("read docker-compose.yml: %v", err)
			}
			if !strings.Contains(string(after), tc.want) {
				t.Fatalf("expected %q in:\n%s", tc.want, after)
			}
			if issues := CheckVersionParity(chartPath, dir, mdFiles); len(issues) != 0 {
				t.Fatalf("expected 0 parity issues after sync, got %v", issues)
			}
		})
	}
}

func TestSyncVersionsLeavesComposeScriptsAlone(t *testing.T) {
	compose := strings.Join([]string{
		"services:",
		"  faber:",
		"    image: ghcr.io/faberops/faber-standalone:v1.6.0",
		"  migrate:",
		"    image: docker.io/library/alpine:3.20",
		"    command: |",
		"      echo image: ghcr.io/faberops/faber-standalone:v1.0.0",
		"      image: ghcr.io/faberops/proba:v1.0.0",
		"    environment:",
		"      image: ghcr.io/faberops/proba:v1.0.0",
	}, "\n") + "\n"
	dir, chartPath := writeVersionRepo(t, "# Faber\n", compose)
	mdFiles, err := DiscoverMarkdownFiles(dir)
	if err != nil {
		t.Fatalf("DiscoverMarkdownFiles: %v", err)
	}
	if issues := CheckVersionParity(chartPath, dir, mdFiles); len(issues) != 0 {
		t.Fatalf("expected text outside service image fields to pass the check, got %v", issues)
	}
	changed, err := SyncVersions(dir)
	if err != nil {
		t.Fatalf("SyncVersions: %v", err)
	}
	if len(changed) != 0 {
		t.Fatalf("expected no changes, got %v", changed)
	}
	after, err := os.ReadFile(filepath.Join(dir, "deploy", "docker", "docker-compose.yml"))
	if err != nil {
		t.Fatalf("read docker-compose.yml: %v", err)
	}
	if string(after) != compose {
		t.Fatalf("Compose file changed:\n%s", after)
	}
}
