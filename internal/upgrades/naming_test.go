package upgrades

import (
	"strings"
	"testing"

	"github.com/faberops/faber/internal/upgrades/datasource"
)

func TestFormatUpgradePRTitleAndBranchSlug(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name       string
		in         RunInput
		wantTitle  string
		wantBranch string
		wantLabel  string
	}{
		{
			name: "patch oci image strips registry URL",
			in: RunInput{
				Key:         "kubernetes/apps/kube-system/spegel/app/helmrelease.yaml:ghcr.io/spegel-org/spegel@0.2.1",
				PackageName: "ghcr.io/spegel-org/spegel",
				UpdateType:  UpdateTypePatch,
				Changes: []VersionChange{{
					Dependency: Dependency{
						PackageName:  "ghcr.io/spegel-org/spegel",
						CurrentValue: "0.2.0",
					},
					NewVersion: "0.2.1",
				}},
			},
			wantTitle:  "chore(deps): update spegel 0.2.0 to 0.2.1",
			wantBranch: "deps/spegel-0.2.1",
			wantLabel:  "patch",
		},
		{
			name: "minor helm chart uses chore(deps)",
			in: RunInput{
				Key:         "oci://ghcr.io/bjw-s-labs/helm/app-template@3.6.0",
				PackageName: "oci://ghcr.io/bjw-s-labs/helm/app-template",
				UpdateType:  UpdateTypeMinor,
				Changes: []VersionChange{{
					Dependency: Dependency{
						PackageName:  "oci://ghcr.io/bjw-s-labs/helm/app-template",
						CurrentValue: "3.5.0",
					},
					NewVersion: "3.6.0",
				}},
			},
			wantTitle:  "chore(deps): update app-template 3.5.0 to 3.6.0",
			wantBranch: "deps/app-template-3.6.0",
			wantLabel:  "minor",
		},
		{
			name: "major update uses bang prefix",
			in: RunInput{
				Key:         "ghcr.io/bjw-s-labs/helm/app-template@4.0.0",
				PackageName: "ghcr.io/bjw-s-labs/helm/app-template",
				UpdateType:  UpdateTypeMajor,
				Changes: []VersionChange{{
					Dependency: Dependency{
						PackageName:  "ghcr.io/bjw-s-labs/helm/app-template",
						CurrentValue: "3.7.3",
					},
					NewVersion: "4.0.0",
				}},
			},
			wantTitle:  "chore(deps)!: update app-template 3.7.3 to 4.0.0",
			wantBranch: "deps/app-template-4.0.0",
			wantLabel:  "major",
		},
		{
			name: "digest update uses 12-char sha256 digest",
			in: RunInput{
				Key:         "ghcr.io/example/plex@sha256:9b8c7d6e5f4a11223344556677889900aabbccddeeff00112233445566778899",
				PackageName: "ghcr.io/example/plex",
				UpdateType:  UpdateTypeDigest,
				Changes: []VersionChange{{
					Dependency: Dependency{
						PackageName:   "ghcr.io/example/plex",
						CurrentValue:  "1.43.0",
						CurrentDigest: "sha256:4f9aa7fd981d03eca29a98e29159b5273ed411f4a61ec8c70a57c11343355d04",
					},
					NewVersion: "1.43.0",
					NewDigest:  "sha256:9b8c7d6e5f4a11223344556677889900aabbccddeeff00112233445566778899",
				}},
			},
			wantTitle:  "chore(deps): update plex sha256:4f9aa7fd981d to sha256:9b8c7d6e5f4a",
			wantBranch: "deps/plex-9b8c7d6e5f4a",
			wantLabel:  "digest",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			gotTitle := FormatUpgradePRTitle(&tc.in)
			if gotTitle != tc.wantTitle {
				t.Fatalf("FormatUpgradePRTitle() = %q, want %q", gotTitle, tc.wantTitle)
			}
			for _, r := range gotTitle {
				if r < 0x20 || r > 0x7e {
					t.Fatalf("title contains non-ASCII rune %U: %q", r, gotTitle)
				}
			}
			gotBranch := BranchDedupeKey(&tc.in, "fallback")
			if gotBranch != tc.wantBranch {
				t.Fatalf("BranchDedupeKey() = %q, want %q", gotBranch, tc.wantBranch)
			}
			if gotLabel := UpdateTypeLabel(tc.in.UpdateType); gotLabel != tc.wantLabel {
				t.Fatalf("UpdateTypeLabel() = %q, want %q", gotLabel, tc.wantLabel)
			}
		})
	}
}

func TestUpstreamBriefRenderPRSummary(t *testing.T) {
	t.Parallel()

	t.Run("rich upstream evidence with compare link, OCI diff, code diffs, and sanitized release notes", func(t *testing.T) {
		t.Parallel()
		brief := &UpstreamBrief{
			PackageName:    "ghcr.io/example/server",
			UpstreamOwner:  "example",
			UpstreamRepo:   "server",
			OldTag:         "v1.4.0",
			NewTag:         "v2.0.0",
			CompareAheadBy: 12,
			CompareURL:     "https://github.com/example/server/compare/v1.4.0...v2.0.0",
			OCIDiff: &OCIConfigDiff{
				EnvRemoved:  []EnvChange{{Key: "LEGACY_URL", OldValue: "http://old", DeployedIn: true}},
				EnvChanged:  []EnvChange{{Key: "LOG_LEVEL", OldValue: "info", NewValue: "warn"}},
				UserChanged: true,
				OldUser:     "0",
				NewUser:     "65532",
			},
			DeployedKeyHits: []UpstreamFileMatch{{
				Filename:        "cmd/server/main.go",
				Status:          "modified",
				MatchedEnvKeys:  []string{"LEGACY_URL"},
				RelevantSnippet: "-os.Getenv(\"LEGACY_URL\")\n+os.Getenv(\"SERVER_URL\")",
			}},
			RelevantFiles: []UpstreamFileMatch{{
				Filename:        "charts/server/values.yaml",
				Status:          "modified",
				RelevantSnippet: "-legacy: true\n+strict: true",
			}},
			CodeDiffFiles: []UpstreamFileMatch{{
				Filename:        "internal/flags.go",
				Status:          "modified",
				RelevantSnippet: "+flag.Bool(\"require-tls\", true, \"TLS required\")",
			}},
			Releases: []datasource.Release{{
				Version: "v2.0.0",
				Title:   "v2.0.0 Release",
				Body:    "Renamed LEGACY_URL.\n<script>alert(1)</script>\n```sh\necho hi\n```",
			}},
		}

		got := brief.RenderPRSummary()
		for _, want := range []string{
			"Compare `v1.4.0...v2.0.0`",
			"https://github.com/example/server/compare/v1.4.0...v2.0.0",
			"12 commits",
			"OCI image runtime changes:",
			"`LEGACY_URL`",
			"[deployed]",
			"User changed: `0` -> `65532`",
			"Deployed config/env keys touched in upstream diff:",
			"charts/server/values.yaml",
			"internal/flags.go",
			"<details>",
			"Release notes (1 release(s))",
			"&lt;script&gt;alert(1)&lt;/script&gt;",
		} {
			if !strings.Contains(got, want) {
				t.Fatalf("RenderPRSummary() missing %q:\n%s", want, got)
			}
		}
		if strings.Contains(got, "<script>") {
			t.Fatalf("RenderPRSummary() leaked raw HTML tag:\n%s", got)
		}
		if int64(len(got)) > DefaultUpstreamPRSummaryMaxBytes {
			t.Fatalf("RenderPRSummary() exceeded max bytes: %d > %d", len(got), DefaultUpstreamPRSummaryMaxBytes)
		}
	})

	t.Run("clean OCI check and unresolved repo degraded fallback", func(t *testing.T) {
		t.Parallel()
		brief := &UpstreamBrief{
			PackageName:     "registry.example.internal/team/app",
			OldTag:          "1.0.0",
			NewTag:          "1.0.1",
			OCIDiff:         &OCIConfigDiff{},
			Degraded:        true,
			DegradedReasons: []string{"github releases timed out"},
		}
		got := brief.RenderPRSummary()
		for _, want := range []string{
			"Upstream source repository could not be resolved automatically",
			"No OCI image runtime changes",
			"Upstream check degraded: github releases timed out",
		} {
			if !strings.Contains(got, want) {
				t.Fatalf("RenderPRSummary() missing %q:\n%s", want, got)
			}
		}
	})
}
