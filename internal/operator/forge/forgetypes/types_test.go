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
