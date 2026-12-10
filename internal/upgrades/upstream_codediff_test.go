package upgrades

import (
	"strings"
	"testing"

	"github.com/faberops/faber/internal/upgrades/datasource"
)

func TestAnalyzeCompareFilesCapturesSourceCodeDiffsAndContextAroundDeployedKeys(t *testing.T) {
	t.Parallel()
	cmp := &datasource.GitHubCompareResult{
		AheadBy: 7,
		HeadSHA: "abcdef1234567890",
		Files: []datasource.GitHubCompareFile{
			{
				Filename: "cmd/server/main.go",
				Status:   "modified",
				Patch: strings.Join([]string{
					"@@ -40,9 +40,10 @@ func loadRuntime() {",
					` 	logger.Info("booting")`,
					`-	oldVal := os.Getenv("LEGACY_CACHE_URL")`,
					`+	// Deprecated: LEGACY_CACHE_URL was renamed to CACHE_REDIS_URL.`,
					`+	newVal := os.Getenv("CACHE_REDIS_URL")`,
					` 	startListener(newVal)`,
				}, "\n"),
			},
			{
				Filename: "charts/app/templates/deployment.yaml",
				Status:   "modified",
				Patch: strings.Join([]string{
					"@@ -12,4 +12,5 @@ spec:",
					"-          - --legacy-mode",
					"+          - --strict-mode",
				}, "\n"),
			},
			{
				Filename: "internal/runtime/startup.go",
				Status:   "modified",
				Patch: strings.Join([]string{
					"@@ -10,4 +10,5 @@ func initFlags() {",
					`+  flag.Bool("require-tls", true, "breaking: TLS is now required by default")`,
				}, "\n"),
			},
		},
	}

	relevant, codeDiffs, keyHits := analyzeCompareFiles(cmp, []string{"LEGACY_CACHE_URL"})
	if len(keyHits) != 1 || keyHits[0].Filename != "cmd/server/main.go" {
		t.Fatalf("expected deployed key hit in cmd/server/main.go, got %+v", keyHits)
	}
	if !strings.Contains(keyHits[0].RelevantSnippet, "CACHE_REDIS_URL") {
		t.Fatalf("expected surrounding context with CACHE_REDIS_URL, got:\n%s", keyHits[0].RelevantSnippet)
	}
	if len(relevant) != 1 || relevant[0].Filename != "charts/app/templates/deployment.yaml" {
		t.Fatalf("expected Helm template in relevant files, got %+v", relevant)
	}
	if len(codeDiffs) < 2 {
		t.Fatalf("expected source code diffs for cmd/server/main.go and internal/runtime/startup.go, got %+v", codeDiffs)
	}

	brief := &UpstreamBrief{
		PackageName:     "ghcr.io/example/server",
		UpstreamOwner:   "example",
		UpstreamRepo:    "server",
		OldTag:          "v1.4.0",
		NewTag:          "v2.0.0",
		CompareAheadBy:  cmp.AheadBy,
		RelevantFiles:   relevant,
		CodeDiffFiles:   codeDiffs,
		DeployedKeyHits: keyHits,
		Releases: []datasource.Release{
			{Version: "v2.0.0", Title: "v2.0.0", Body: "Renamed LEGACY_CACHE_URL to CACHE_REDIS_URL."},
		},
	}
	md := brief.Markdown()
	for _, want := range []string{
		"## Multi-version release notes",
		"## Relevant upstream config, Helm and migration diffs",
		"--strict-mode",
		"## Upstream source code diffs affecting flags, env or behavior",
		"require-tls",
		"CACHE_REDIS_URL",
	} {
		if !strings.Contains(md, want) {
			t.Fatalf("expected %q in rendered upstream brief:\n%s", want, md)
		}
	}
}
