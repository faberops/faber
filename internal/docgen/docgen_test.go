package docgen

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestGenerateAPIDeterministic(t *testing.T) {
	t.Parallel()

	crdDir := filepath.Join("..", "..", "config", "crd", "bases")
	first, err := GenerateAPI(crdDir)
	if err != nil {
		t.Fatalf("GenerateAPI first pass failed: %v", err)
	}
	second, err := GenerateAPI(crdDir)
	if err != nil {
		t.Fatalf("GenerateAPI second pass failed: %v", err)
	}
	if first != second {
		t.Fatal("GenerateAPI output is not deterministic across runs")
	}

	for _, kind := range []string{
		"Automation",
		"AutomationRun",
		"Connector",
		"Playbook",
		"Repository",
		"TargetCluster",
		"TrustPolicy",
	} {
		if !strings.Contains(first, "## "+kind+"\n") {
			t.Errorf("expected generated API reference to contain section for %s", kind)
		}
	}
	if !strings.Contains(first, "### AutomationRun CEL Validation Rules") {
		t.Error("expected AutomationRun CEL Validation Rules section")
	}
	if !strings.Contains(first, "### Connector CEL Validation Rules") {
		t.Error("expected Connector CEL Validation Rules section")
	}
	if !strings.Contains(first, "`spec.default`") {
		t.Error("expected spec.default field documented in API reference")
	}
}

func TestGenerateCLIDeterministic(t *testing.T) {
	t.Parallel()

	first, err := GenerateCLI()
	if err != nil {
		t.Fatalf("GenerateCLI first pass failed: %v", err)
	}
	second, err := GenerateCLI()
	if err != nil {
		t.Fatalf("GenerateCLI second pass failed: %v", err)
	}
	if first != second {
		t.Fatal("GenerateCLI output is not deterministic across runs")
	}

	for _, expected := range []string{
		"## `faberctl version`",
		"## `faberctl overview`",
		"## `faberctl pilot`",
		"### `faberctl pilot clean`",
		"temporary kubectl port-forward to `svc/faber`",
		"### `faberctl runs trigger`",
		"### `faberctl pack render`",
		"## `faberctl catalog`",
		"### `faberctl catalog search`",
		"### `faberctl catalog inspect`",
		"### `faberctl catalog install`",
		"### `faberctl catalog diff`",
		"### `faberctl catalog upgrade`",
		"### `faberctl catalog init`",
		"### `faberctl catalog validate`",
		"### `faberctl catalog test`",
		"### `faberctl catalog build`",
		"### `faberctl catalog publish`",
		"### `faberctl audit export`",
		"## `faberctl init`",
		"`--tier0-only`",
		"`--expanded`",
		"`--out-dir`",
		"`--out-index`",
		"`FABER_CATALOG_TOKEN`",
	} {
		if !strings.Contains(first, expected) {
			t.Errorf("expected generated CLI reference to contain %q", expected)
		}
	}

	tmpDir := t.TempDir()
	cliDocPath := filepath.Join(tmpDir, "cli.md")
	if err := os.WriteFile(cliDocPath, []byte(first), 0o600); err != nil {
		t.Fatalf("write generated cli.md: %v", err)
	}
	if issues := CheckNamingAndProseHygiene(tmpDir, []string{cliDocPath}); len(issues) != 0 {
		t.Errorf("generated CLI reference failed prose hygiene: %v", issues)
	}
}

func TestCheckHelmValuesParity(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	valuesPath := filepath.Join(dir, "values.yaml")
	docPath := filepath.Join(dir, "helm-values.md")

	valuesYAML := `replicaCount: 1
controller:
  logLevel: info
  watchNamespaces: []
agentSandbox:
  enabled: false
  resources:
    requests:
      memory: 64Mi
`
	if err := os.WriteFile(valuesPath, []byte(valuesYAML), 0o600); err != nil {
		t.Fatalf("write values.yaml: %v", err)
	}

	okDoc := "# Helm\n`replicaCount` `controller.logLevel` `controller.watchNamespaces` `agentSandbox.enabled` `agentSandbox.resources`\n"
	if err := os.WriteFile(docPath, []byte(okDoc), 0o600); err != nil {
		t.Fatalf("write helm-values.md: %v", err)
	}
	if issues := CheckHelmValuesParity(valuesPath, docPath); len(issues) != 0 {
		t.Fatalf("expected zero parity issues, got %v", issues)
	}

	missingDoc := "# Helm\n`replicaCount` `agentSandbox.enabled` `agentSandbox.resources`\n"
	if err := os.WriteFile(docPath, []byte(missingDoc), 0o600); err != nil {
		t.Fatalf("write missing helm-values.md: %v", err)
	}
	issues := CheckHelmValuesParity(valuesPath, docPath)
	if len(issues) != 2 {
		t.Fatalf("expected 2 missing key issues, got %d: %v", len(issues), issues)
	}
}

func TestCheckVersionParity(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	chartPath := filepath.Join(dir, "Chart.yaml")
	docPath := filepath.Join(dir, "guide.md")

	if err := os.WriteFile(chartPath, []byte("name: faber\nversion: 1.3.0\n"), 0o600); err != nil {
		t.Fatalf("write Chart.yaml: %v", err)
	}
	if err := os.WriteFile(docPath, []byte("helm install faber --version 1.3.0\nhelm install faber --version 1.0.0\n"), 0o600); err != nil {
		t.Fatalf("write guide.md: %v", err)
	}

	issues := CheckVersionParity(chartPath, dir, []string{docPath})
	if len(issues) != 1 || !strings.Contains(issues[0], "1.0.0") {
		t.Fatalf("expected 1 version mismatch for 1.0.0, got %v", issues)
	}
}

func TestCheckRelativeLinks(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	docsDir := filepath.Join(dir, "docs")
	if err := os.MkdirAll(docsDir, 0o750); err != nil {
		t.Fatalf("mkdir docs: %v", err)
	}
	target := filepath.Join(docsDir, "target.md")
	source := filepath.Join(dir, "README.md")

	if err := os.WriteFile(target, []byte("# Target Page\n\n## Second Section\n"), 0o600); err != nil {
		t.Fatalf("write target.md: %v", err)
	}
	sourceContent := strings.Join([]string{
		"# Home",
		"[valid](docs/target.md#second-section)",
		"[external](https://faberops.dev/docs)",
		"[missing file](docs/nope.md)",
		"[missing anchor](docs/target.md#does-not-exist)",
		"```md",
		"[ignored in fence](docs/ignored.md)",
		"```",
	}, "\n") + "\n"
	if err := os.WriteFile(source, []byte(sourceContent), 0o600); err != nil {
		t.Fatalf("write README.md: %v", err)
	}

	issues := CheckRelativeLinks(dir, []string{source, target})
	if len(issues) != 2 {
		t.Fatalf("expected 2 link issues, got %d: %v", len(issues), issues)
	}
}

func TestCheckNamingAndProseHygiene(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	cleanFile := filepath.Join(dir, "clean.md")
	cleanContent := strings.Join([]string{
		"# Clean Doc",
		"Faber by FaberOps uses `foo; bar` and `a...b` and https://example.com/?a=1;b=2 and &amp; cleanly.",
		"```bash",
		"# Fenced code may contain ; and ... and — freely",
		"echo hello; echo ...",
		"```",
	}, "\n") + "\n"
	if err := os.WriteFile(cleanFile, []byte(cleanContent), 0o600); err != nil {
		t.Fatalf("write clean.md: %v", err)
	}
	if issues := CheckNamingAndProseHygiene(dir, []string{cleanFile}); len(issues) != 0 {
		t.Fatalf("expected clean file to pass, got %v", issues)
	}

	badFile := filepath.Join(dir, "bad.md")
	badContent := strings.Join([]string{
		"Bad naming: Faberops and faberopsctl.",
		"Em dash here \u2014 bad.",
		"En dash here \u2013 bad.",
		"Ellipsis here... bad.",
		"Semicolon here; bad.",
		"```bash",
		"FABEROPS is forbidden even in code blocks",
		"```",
	}, "\n") + "\n"
	if err := os.WriteFile(badFile, []byte(badContent), 0o600); err != nil {
		t.Fatalf("write bad.md: %v", err)
	}
	issues := CheckNamingAndProseHygiene(dir, []string{badFile})
	if len(issues) != 7 {
		t.Fatalf("expected 7 hygiene issues, got %d: %v", len(issues), issues)
	}
}
