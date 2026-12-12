package upgrades

import (
	"strings"
	"testing"

	"github.com/faberops/faber/internal/upgrades/datasource"
)

func TestUpstreamBriefMarkdownIncludesQuickSummaryFirst(t *testing.T) {
	t.Parallel()

	brief := &UpstreamBrief{
		PackageName:    "ghcr.io/home-operations/charts/tuppr",
		OldTag:         "0.5.14",
		NewTag:         "0.5.16",
		UpstreamOwner:  "home-operations",
		UpstreamRepo:   "tuppr",
		CompareAheadBy: 39,
		RelevantFiles: []UpstreamFileMatch{
			{Filename: "charts/tuppr/values.yaml", Status: "modified", CommitSHA: "abc1234", RelevantSnippet: "+  jobPodLabels: {}"},
		},
		CodeDiffFiles: []UpstreamFileMatch{
			{Filename: "internal/controller/job.go", Status: "modified", CommitSHA: "def5678", RelevantSnippet: "+flag := \"--job-pod-labels\""},
		},
		Releases: []datasource.Release{
			{Version: "0.5.16", Title: "0.5.16", Body: "Bug fixes"},
		},
	}

	md := brief.Markdown()
	idxSummary := strings.Index(md, "## Quick summary (read this first)")
	idxRelevant := strings.Index(md, "## Relevant upstream config")
	if idxSummary < 0 {
		t.Fatalf("expected Quick summary heading in markdown:\n%s", md)
	}
	if idxRelevant >= 0 && idxSummary > idxRelevant {
		t.Fatalf("expected Quick summary before detailed sections")
	}
	for _, want := range []string{
		"Commits between `0.5.14` and `0.5.16`: 39",
		"Chart/config/migration files (1): `charts/tuppr/values.yaml`",
		"Source code diff files (1): `internal/controller/job.go`",
		"Release notes included (1): `0.5.16`",
	} {
		if !strings.Contains(md, want) {
			t.Errorf("markdown missing %q:\n%s", want, md)
		}
	}
}
