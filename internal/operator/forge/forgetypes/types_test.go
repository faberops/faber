package forgetypes_test

import (
	"strings"
	"testing"

	"github.com/faberops/faber/internal/operator/forge/forgetypes"
)

func TestBuildCommitBodyAttribution(t *testing.T) {
	t.Parallel()

	t.Run("enabled appends blank line and trailer", func(t *testing.T) {
		t.Parallel()
		body := forgetypes.BuildCommitBody(forgetypes.SyncPRRequest{
			Summary:    "Fix expired TLS certificate.",
			PolicyName: "cert-watch",
			RunID:      "run-42",
			Attribution: &forgetypes.Attribution{
				Enabled: true,
				Name:    "FaberOps",
				Email:   "noreply@faberops.dev",
			},
		})
		const want = "Fix expired TLS certificate.\n\nPolicy: cert-watch\n\nRun: run-42\n\nCo-authored-by: FaberOps <noreply@faberops.dev>"
		if body != want {
			t.Fatalf("BuildCommitBody() =\n%q\nwant:\n%q", body, want)
		}
	})

	t.Run("does not duplicate existing trailer case-insensitively", func(t *testing.T) {
		t.Parallel()
		body := forgetypes.BuildCommitBody(forgetypes.SyncPRRequest{
			Summary: "Fix drift.\n\nco-authored-by: FaberOps <noreply@faberops.dev>",
			Attribution: &forgetypes.Attribution{
				Enabled: true,
				Name:    "FaberOps",
				Email:   "noreply@faberops.dev",
			},
		})
		if strings.Count(strings.ToLower(body), "co-authored-by:") != 1 {
			t.Fatalf("expected single trailer, got %q", body)
		}
	})

	t.Run("empty body returns trailer directly when enabled", func(t *testing.T) {
		t.Parallel()
		body := forgetypes.BuildCommitBody(forgetypes.SyncPRRequest{
			Attribution: &forgetypes.Attribution{Enabled: true},
		})
		const want = "Co-authored-by: FaberOps <noreply@faberops.dev>"
		if body != want {
			t.Fatalf("BuildCommitBody() = %q, want %q", body, want)
		}
	})

	t.Run("disabled omits trailer", func(t *testing.T) {
		t.Parallel()
		body := forgetypes.BuildCommitBody(forgetypes.SyncPRRequest{
			Summary:     "Fix drift.",
			Attribution: &forgetypes.Attribution{Enabled: false, Name: "FaberOps", Email: "noreply@faberops.dev"},
		})
		if strings.Contains(body, "Co-authored-by:") {
			t.Fatalf("disabled attribution unexpectedly emitted trailer: %q", body)
		}
	})

	t.Run("sanitizes newlines in name and email", func(t *testing.T) {
		t.Parallel()
		got := forgetypes.FormatCoAuthoredBy("Faber\nOps", "bot\r\n@faberops.dev")
		if strings.ContainsAny(got, "\r\n") {
			t.Fatalf("FormatCoAuthoredBy leaked newline: %q", got)
		}
	})
}

func TestBuildPRBodyAttributionFooter(t *testing.T) {
	t.Parallel()

	enabledBody := forgetypes.BuildPRBody(forgetypes.SyncPRRequest{
		PolicyName:  "ops-hygiene",
		Summary:     "Removed expired silence.",
		Attribution: &forgetypes.Attribution{Enabled: true},
	})
	const wantSuffix = "\n---\n*Automated by [FaberOps](https://faberops.dev)*\n"
	if !strings.HasSuffix(enabledBody, wantSuffix) {
		t.Fatalf("enabled BuildPRBody missing expected footer suffix:\n%s", enabledBody)
	}

	disabledBody := forgetypes.BuildPRBody(forgetypes.SyncPRRequest{
		PolicyName:  "ops-hygiene",
		Summary:     "Removed expired silence.",
		Attribution: &forgetypes.Attribution{Enabled: false},
	})
	if strings.Contains(disabledBody, "Automated by [FaberOps]") || strings.Contains(disabledBody, "\n---\n") {
		t.Fatalf("disabled BuildPRBody unexpectedly included footer:\n%s", disabledBody)
	}
}

func TestBuildPRBodyCommandHints(t *testing.T) {
	t.Parallel()

	body := forgetypes.BuildPRBody(forgetypes.SyncPRRequest{
		PolicyName: "ops-hygiene",
		Summary:    "Removed expired silence.",
	})
	for _, want := range []string{"`@faberops-bot review`", "`@faberops-bot fix <instruction>`"} {
		if !strings.Contains(body, want) {
			t.Fatalf("BuildPRBody() missing %s:\n%s", want, body)
		}
	}
}

func TestUnifiedBranchAndTitleNaming(t *testing.T) {
	t.Parallel()

	if forgetypes.DefaultBranchPrefix != "faber/" {
		t.Fatalf("DefaultBranchPrefix = %q, want faber/", forgetypes.DefaultBranchPrefix)
	}

	branchCases := []struct {
		name   string
		prefix string
		policy string
		dedupe string
		want   string
	}{
		{
			name:   "default prefix upgrade deps slug",
			prefix: "",
			policy: "gitops-dependency-upgrader",
			dedupe: "deps/spegel-0.2.1",
			want:   "faber/deps/spegel-0.2.1",
		},
		{
			name:   "explicit custom prefix honored on upgrade",
			prefix: "custom/",
			policy: "gitops-dependency-upgrader",
			dedupe: "deps/spegel-0.2.1",
			want:   "custom/deps/spegel-0.2.1",
		},
		{
			name:   "legacy upgrade dedupe key shortened to deps slug",
			prefix: "",
			policy: "gitops-dependency-upgrader",
			dedupe: "upgrade/kubernetes/apps/media/plex/app/helmrelease.yaml:ghcr.io/example/plex-next@1.43.6",
			want:   "faber/deps/plex-next-1.43.6",
		},
		{
			name:   "non-upgrade remediation uses faber default prefix",
			prefix: "",
			policy: "ops-hygiene",
			dedupe: "observability/silences:2026",
			want:   "faber/ops-hygiene/observability-silences-2026",
		},
	}
	for _, tc := range branchCases {
		got, err := forgetypes.DeterministicBranchName(tc.prefix, tc.policy, tc.dedupe, "main")
		if err != nil {
			t.Fatalf("%s: DeterministicBranchName: %v", tc.name, err)
		}
		if got != tc.want {
			t.Fatalf("%s: DeterministicBranchName = %q, want %q", tc.name, got, tc.want)
		}
	}

	revBranch, err := forgetypes.DeterministicRevertBranchName(42, "main")
	if err != nil {
		t.Fatalf("DeterministicRevertBranchName: %v", err)
	}
	if revBranch != "faber/revert/pr-42" {
		t.Fatalf("DeterministicRevertBranchName = %q, want faber/revert/pr-42", revBranch)
	}

	// Remediation PR title normalization (Unicode arrows/dashes, 100-char cap, clean fallback).
	normUnicode := forgetypes.NormalizePRTitle("Update silence \u2014 staging \u2192 prod", "ops-hygiene", "")
	if normUnicode != "fix(ops-hygiene): Update silence - staging -> prod" {
		t.Fatalf("NormalizePRTitle unicode = %q", normUnicode)
	}
	normNoScope := forgetypes.NormalizePRTitle("fix: reconcile failed kustomization", "flux-fix", "")
	if normNoScope != "fix(flux-fix): reconcile failed kustomization" {
		t.Fatalf("NormalizePRTitle no-scope = %q", normNoScope)
	}
	normFallback := forgetypes.NormalizePRTitle("", "cert-watch", "Renew expiring webhook cert")
	if normFallback != "fix(cert-watch): Renew expiring webhook cert" {
		t.Fatalf("NormalizePRTitle fallback = %q", normFallback)
	}
	normUpgrade := forgetypes.NormalizePRTitle("chore(deps)!: update app-template 3.7.3 to 4.0.0", "gitops-dependency-upgrader", "")
	if normUpgrade != "chore(deps)!: update app-template 3.7.3 to 4.0.0" {
		t.Fatalf("NormalizePRTitle upgrade = %q", normUpgrade)
	}
	longTitle := forgetypes.NormalizePRTitle("fix(ops): "+strings.Repeat("word ", 30), "ops", "")
	if len(longTitle) > 100 {
		t.Fatalf("NormalizePRTitle exceeded 100 chars: len=%d %q", len(longTitle), longTitle)
	}

	// Revert PR title formatting.
	revTitle := forgetypes.FormatRevertPRTitle("spegel", 42, "pod kube-system/spegel-0 container app waiting: CrashLoopBackOff")
	if revTitle != "revert(spegel): undo PR #42 (pod kube-system/spegel-0 container app waiting: CrashLoopBackOff)" {
		t.Fatalf("FormatRevertPRTitle = %q", revTitle)
	}
	if len(revTitle) > 100 {
		t.Fatalf("FormatRevertPRTitle exceeded 100 chars: len=%d", len(revTitle))
	}
}

func TestBuildPRBodyRendersWhatChangedUpstreamBeforeRenderedDiff(t *testing.T) {
	t.Parallel()

	upstreamSection := strings.Join([]string{
		"- Source diff: [Compare `0.2.0...0.2.1`](https://github.com/spegel-org/spegel/compare/v0.2.0...v0.2.1) (3 commits)",
		"- OCI image runtime: No OCI image runtime changes",
		"- Upstream code and config changes: 1 config/chart/migration file(s), 0 source file(s)",
	}, "\n")

	body := forgetypes.BuildPRBody(forgetypes.SyncPRRequest{
		PolicyName:          "gitops-dependency-upgrader",
		Summary:             "| Package | Change |\n|---|---|\n| `spegel` | `0.2.0` -> `0.2.1` |",
		UpstreamSummary:     upstreamSection,
		RenderedDiffSummary: "Deterministic $0 fast path updated 1 file(s) (2 line(s) changed).",
	})

	idxTable := strings.Index(body, "| `spegel` |")
	idxUpstream := strings.Index(body, "### What Changed Upstream")
	idxRendered := strings.Index(body, "### Rendered Diff Impact")
	if idxTable < 0 || idxUpstream < 0 || idxRendered < 0 {
		t.Fatalf("BuildPRBody() missing expected sections:\n%s", body)
	}
	if idxTable >= idxUpstream || idxUpstream >= idxRendered {
		t.Fatalf("expected summary table (%d) < What Changed Upstream (%d) < Rendered Diff Impact (%d):\n%s",
			idxTable, idxUpstream, idxRendered, body)
	}
	for _, want := range []string{
		"Compare `0.2.0...0.2.1`",
		"No OCI image runtime changes",
		"1 config/chart/migration file(s)",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("BuildPRBody() missing %q:\n%s", want, body)
		}
	}
}
