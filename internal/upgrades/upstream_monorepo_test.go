package upgrades

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/faberops/faber/internal/upgrades/datasource"
)

func TestBuildUpstreamBriefMonorepoTagFallbackAndChartScoping(t *testing.T) {
	var comparePaths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/repos/prometheus-community/helm-charts/releases":
			// First page contains only sibling charts, forcing tag-convention fallback.
			if err := json.NewEncoder(w).Encode([]map[string]any{
				{"tag_name": "alertmanager-1.15.0", "name": "alertmanager-1.15.0", "body": "unrelated chart"},
			}); err != nil {
				t.Errorf("encode releases: %v", err)
			}
		case strings.HasPrefix(r.URL.Path, "/repos/prometheus-community/helm-charts/compare/"):
			comparePaths = append(comparePaths, r.URL.Path)
			if r.URL.Path == "/repos/prometheus-community/helm-charts/compare/prometheus-smartctl-exporter-0.19.2...prometheus-smartctl-exporter-0.20.1" {
				if err := json.NewEncoder(w).Encode(map[string]any{
					"ahead_by": 92,
					"html_url": "https://github.com/prometheus-community/helm-charts/compare/prometheus-smartctl-exporter-0.19.2...prometheus-smartctl-exporter-0.20.1",
					"commits":  []map[string]any{{"sha": "abcdef1234567890"}},
					"files": []map[string]any{
						{
							"filename": "charts/alertmanager/values.yaml",
							"status":   "modified",
							"patch":    "@@ -1 +1 @@\n-old: 1\n+deprecated: 2",
						},
						{
							"filename": "charts/prometheus-smartctl-exporter/values.yaml",
							"status":   "modified",
							"patch":    "@@ -1 +1 @@\n-tag: 0.13.0\n+tag: 0.14.0",
						},
					},
				}); err != nil {
					t.Errorf("encode compare: %v", err)
				}
				return
			}
			http.Error(w, "Not Found", http.StatusNotFound)
		default:
			http.Error(w, "unexpected path "+r.URL.Path, http.StatusNotFound)
		}
	}))
	defer srv.Close()

	parsedURL, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatalf("url.Parse: %v", err)
	}
	gh, err := datasource.NewGitHubReleasesClient(srv.URL, datasource.HTTPConfig{
		AllowedHosts:                   []string{parsedURL.Host},
		AllowPrivateNetworksForTesting: true,
		UsePlainHTTPForTesting:         true,
	})
	if err != nil {
		t.Fatalf("NewGitHubReleasesClient: %v", err)
	}

	brief, err := BuildUpstreamBrief(context.Background(), UpstreamBriefRequest{
		Dependency: Dependency{
			PackageName: "ghcr.io/prometheus-community/charts/prometheus-smartctl-exporter",
		},
		Owner:        "prometheus-community",
		Repo:         "helm-charts",
		OldTag:       "0.19.2",
		NewTag:       "0.20.1",
		GitHubClient: gh,
	})
	if err != nil {
		t.Fatalf("BuildUpstreamBrief: %v", err)
	}
	if brief.Degraded {
		t.Fatalf("expected non-degraded brief after monorepo tag fallback, got reasons=%v", brief.DegradedReasons)
	}
	if !strings.HasSuffix(brief.CompareURL, "prometheus-smartctl-exporter-0.19.2...prometheus-smartctl-exporter-0.20.1") {
		t.Fatalf("CompareURL = %q, want monorepo chart tag compare URL", brief.CompareURL)
	}
	if len(brief.RelevantFiles) != 1 || brief.RelevantFiles[0].Filename != "charts/prometheus-smartctl-exporter/values.yaml" {
		t.Fatalf("RelevantFiles = %+v, want only scoped charts/prometheus-smartctl-exporter/values.yaml", brief.RelevantFiles)
	}
	if len(comparePaths) < 2 {
		t.Fatalf("expected fallback after initial 404, comparePaths=%v", comparePaths)
	}
}

func TestSelectReleaseRangeMonorepoPrefix(t *testing.T) {
	releases := []datasource.Release{
		{Version: "other-chart-2.0.0"},
		{Version: "coredns-1.50.8"},
		{Version: "other-chart-1.9.9"},
		{Version: "coredns-1.50.7"},
		{Version: "coredns-1.48.2"},
		{Version: "coredns-1.48.1"},
	}
	got := selectReleaseRange(releases, "coredns", "1.48.2", "1.50.8")
	if len(got) != 2 || got[0].Version != "coredns-1.50.8" || got[1].Version != "coredns-1.50.7" {
		t.Fatalf("selectReleaseRange = %+v, want [coredns-1.50.8 coredns-1.50.7]", got)
	}
}

func TestFilterMonorepoChartFilesPreservesSingleAppRepo(t *testing.T) {
	files := []datasource.GitHubCompareFile{
		{Filename: "pkg/server/config.go"},
		{Filename: "charts/llmkube/values.yaml"},
	}
	got := filterMonorepoChartFiles(files, "llmkube")
	if len(got) != 2 {
		t.Fatalf("single-chart app repo should retain source + chart files, got %+v", got)
	}
}
