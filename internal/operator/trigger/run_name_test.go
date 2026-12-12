package trigger

import (
	"regexp"
	"strings"
	"testing"
)

var dns1123LabelRe = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)

func TestGenerateRunNameReadableAndDNS1123Valid(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name       string
		automation string
		hints      []string
		wantPrefix string
	}{
		{
			name:       "dependency upgrade shortens automation and extracts package",
			automation: "gitops-dependency-upgrader",
			hints:      []string{"ghcr.io/spegel-org/spegel", "upgrade/kubernetes/apps/kube-system/spegel/app/helmrelease.yaml:ghcr.io/spegel-org/spegel@0.2.1"},
			wantPrefix: "deps-spegel-",
		},
		{
			name:       "dependency upgrade from legacy upgrade dedupe key",
			automation: "gitops-dependency-upgrader",
			hints:      []string{"upgrade/kubernetes/apps/kube-system/spegel/app/helmrelease.yaml:ghcr.io/spegel-org/spegel@0.2.1"},
			wantPrefix: "deps-spegel-",
		},
		{
			name:       "cron omits random default dedupe hash",
			automation: "webhook-cert-daily",
			hints:      []string{"webhook-cert-daily-a1b2c3d4e5f67890"},
			wantPrefix: "webhook-cert-daily-",
		},
		{
			name:       "flux fixer includes target workload slug",
			automation: "flux-reconciliation-fixer",
			hints:      []string{"tuppr", "flux-system/tuppr"},
			wantPrefix: "flux-fix-tuppr-",
		},
		{
			name:       "pr webhook includes pr number",
			automation: "pr-reviewer",
			hints:      []string{"pr-42"},
			wantPrefix: "pr-reviewer-pr-42-",
		},
		{
			name:       "extremely long automation and target stay within 63 chars",
			automation: strings.Repeat("very-long-automation-name-", 4),
			hints:      []string{strings.Repeat("very-long-target-workload-name-", 4)},
			wantPrefix: "very-long-automation-nam-",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := generateRunName(tc.automation, tc.hints...)
			if len(got) > 63 {
				t.Fatalf("generateRunName() length %d > 63: %q", len(got), got)
			}
			if !dns1123LabelRe.MatchString(got) {
				t.Fatalf("generateRunName() %q is not a valid DNS-1123 label", got)
			}
			if !strings.HasPrefix(got, tc.wantPrefix) {
				t.Fatalf("generateRunName() = %q, want prefix %q", got, tc.wantPrefix)
			}
			parts := strings.Split(got, "-")
			suffix := parts[len(parts)-1]
			if len(suffix) != 6 {
				t.Fatalf("expected 6-hex suffix on %q, got %q", got, suffix)
			}
		})
	}

	// Uniqueness check across successive calls.
	first := generateRunName("gitops-dependency-upgrader", "ghcr.io/spegel-org/spegel")
	second := generateRunName("gitops-dependency-upgrader", "ghcr.io/spegel-org/spegel")
	if first == second {
		t.Fatalf("expected unique run names across calls, got identical %q", first)
	}
}
