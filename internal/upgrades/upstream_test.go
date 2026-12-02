package upgrades

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/faberops/faber/internal/engine/ocitool"
	"github.com/faberops/faber/internal/upgrades/datasource"
)

func TestResolveUpstreamRepoAndBuildUpstreamBrief(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	ghSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/repos/example/demo-app/releases":
			if err := json.NewEncoder(w).Encode([]map[string]any{
				{"tag_name": "v2.0.0", "name": "v2.0.0", "body": "Breaking: DEMO_DB_URL replaced by DATABASE_URL"},
				{"tag_name": "v1.5.0", "name": "v1.5.0", "body": "Deprecate DEMO_DB_URL"},
				{"tag_name": "v1.4.0", "name": "v1.4.0", "body": "Old release"},
			}); err != nil {
				t.Errorf("encode releases: %v", err)
			}
		case "/repos/example/demo-app/compare/v1.4.0...v2.0.0":
			if err := json.NewEncoder(w).Encode(map[string]any{
				"ahead_by": 14,
				"commits": []map[string]any{
					{"sha": "abcdef1234567890", "commit": map[string]any{"message": "breaking: rename DEMO_DB_URL"}},
				},
				"files": []map[string]any{
					{
						"filename": "internal/config/env.go",
						"status":   "modified",
						"patch":    "@@ -10,2 +10,2 @@\n-os.Getenv(\"DEMO_DB_URL\")\n+os.Getenv(\"DATABASE_URL\")",
					},
					{
						"filename": "docs/logo.svg",
						"status":   "modified",
						"patch":    "+<svg/>",
					},
				},
			}); err != nil {
				t.Errorf("encode compare: %v", err)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer ghSrv.Close()
	parsedGH, err := url.Parse(ghSrv.URL)
	if err != nil {
		t.Fatalf("parse ghSrv url: %v", err)
	}

	ghClient, err := datasource.NewGitHubReleasesClient(ghSrv.URL, datasource.HTTPConfig{
		AllowedHosts:                   []string{parsedGH.Host},
		AllowPrivateNetworksForTesting: true,
		UsePlainHTTPForTesting:         true,
	})
	if err != nil {
		t.Fatalf("NewGitHubReleasesClient: %v", err)
	}

	oldOCI := &ocitool.ImageConfigResult{
		ManifestDigest: "sha256:old",
		Env:            []string{"DEMO_DB_URL=postgres://localhost/db", "API_SECRET=topsecret", "TZ=UTC"},
		Cmd:            []string{"--legacy"},
		Entrypoint:     []string{"/bin/demo"},
		ExposedPorts:   []string{"8080/tcp"},
		User:           "1000",
		Volumes:        []string{"/data"},
		SourceURL:      "https://github.com/example/demo-app",
	}
	newOCI := &ocitool.ImageConfigResult{
		ManifestDigest: "sha256:new",
		Env:            []string{"DATABASE_URL=postgres://localhost/db", "API_SECRET=newsecret", "TZ=UTC"},
		Cmd:            []string{"--serve"},
		Entrypoint:     []string{"/bin/demo-v2"},
		ExposedPorts:   []string{"9090/tcp"},
		User:           "65532",
		Volumes:        []string{"/data", "/cache"},
		SourceURL:      "https://github.com/example/demo-app",
	}

	dep := Dependency{
		PackageName:     "ghcr.io/example/demo-app",
		CurrentValue:    "v1.4.0",
		DeployedEnvKeys: []string{"DEMO_DB_URL", "TZ"},
	}

	brief, err := BuildUpstreamBrief(ctx, UpstreamBriefRequest{
		Dependency:   dep,
		OldTag:       "v1.4.0",
		NewTag:       "v2.0.0",
		OldOCIConfig: oldOCI,
		NewOCIConfig: newOCI,
		GitHubClient: ghClient,
		MaxBytes:     4096,
	})
	if err != nil {
		t.Fatalf("BuildUpstreamBrief: %v", err)
	}
	if brief.UpstreamOwner != "example" || brief.UpstreamRepo != "demo-app" {
		t.Fatalf("resolved upstream repo = %s/%s, want example/demo-app", brief.UpstreamOwner, brief.UpstreamRepo)
	}
	if len(brief.Releases) != 2 {
		t.Fatalf("expected 2 multi-version releases (v2.0.0 and v1.5.0), got %d", len(brief.Releases))
	}
	if len(brief.DeployedKeyHits) != 1 || brief.DeployedKeyHits[0].Filename != "internal/config/env.go" || brief.DeployedKeyHits[0].CommitSHA != "abcdef123456" {
		t.Fatalf("unexpected DeployedKeyHits: %+v", brief.DeployedKeyHits)
	}
	if len(brief.RelevantFiles) != 1 {
		t.Fatalf("expected non-config file docs/logo.svg to be filtered out, got %+v", brief.RelevantFiles)
	}

	md := brief.Markdown()
	if !strings.Contains(md, "Untrusted upstream text") {
		t.Fatal("markdown missing untrusted data banner")
	}
	if !strings.Contains(md, "`DEMO_DB_URL`") || !strings.Contains(md, "[DEPLOYED IN APP]") {
		t.Fatalf("markdown missing deployed env var alert:\n%s", md)
	}
	if strings.Contains(md, "topsecret") || strings.Contains(md, "newsecret") {
		t.Fatalf("sensitive OCI env values were not redacted:\n%s", md)
	}
	if !strings.Contains(md, "internal/config/env.go") || !strings.Contains(md, "abcdef123456") {
		t.Fatalf("markdown missing upstream file and commit citation:\n%s", md)
	}
	if !strings.Contains(md, "### v1.5.0") || !strings.Contains(md, "### v2.0.0") {
		t.Fatalf("markdown missing multi-version release notes:\n%s", md)
	}

	// Verify UTF-8-safe bounding under tight MaxBytes cap.
	brief.MaxBytes = 128
	bounded := brief.Markdown()
	if int64(len(bounded)) > 128 || !utf8.ValidString(bounded) || !brief.Truncated {
		t.Fatalf("bounded markdown failed cap or UTF-8 validity: len=%d valid=%v truncated=%v", len(bounded), utf8.ValidString(bounded), brief.Truncated)
	}
}

func TestResolveUpstreamRepoFromChartSources(t *testing.T) {
	t.Parallel()

	dep := Dependency{
		Datasource:   "helm",
		PackageName:  "cert-manager",
		ChartSources: []string{"https://github.com/cert-manager/cert-manager.git"},
	}
	owner, repo, ok := ResolveUpstreamRepo(dep, nil)
	if !ok || owner != "cert-manager" || repo != "cert-manager" {
		t.Fatalf("ResolveUpstreamRepo(chart sources) = (%q, %q, %v)", owner, repo, ok)
	}
}
