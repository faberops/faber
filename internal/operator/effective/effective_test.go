package effective_test

import (
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/faberops/faber/internal/operator/effective"
)

func TestTrustLevelOrderingAndMinTrust(t *testing.T) {
	t.Parallel()

	if effective.TrustLevelObserve.Rank() >= effective.TrustLevelHITL.Rank() ||
		effective.TrustLevelHITL.Rank() >= effective.TrustLevelAITL.Rank() ||
		effective.TrustLevelAITL.Rank() >= effective.TrustLevelAuto.Rank() {
		t.Fatal("expected monotonic trust rank Observe < HITL < AITL < Auto")
	}

	if got := effective.ParseTrustLevel("  aitl "); got != effective.TrustLevelAITL {
		t.Fatalf("ParseTrustLevel = %q, want AITL", got)
	}
	if got := effective.ParseTrustLevel("unknown"); got != "" {
		t.Fatalf("ParseTrustLevel(unknown) = %q, want empty", got)
	}

	if got := effective.MinTrust(effective.TrustLevelAuto, effective.TrustLevelAITL, effective.TrustLevelHITL); got != effective.TrustLevelHITL {
		t.Fatalf("MinTrust = %q, want HITL", got)
	}
	if got := effective.MinTrust("", "invalid"); got != effective.TrustLevelHITL {
		t.Fatalf("MinTrust(empty/invalid) = %q, want fail-closed HITL", got)
	}
}

func TestEffectiveTrustComputeFormula(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name        string
		trust       effective.EffectiveTrust
		wantLevel   effective.TrustLevel
		wantContain string
	}{
		{
			name:        "defaults to HITL when unset",
			trust:       effective.EffectiveTrust{},
			wantLevel:   effective.TrustLevelHITL,
			wantContain: "requested",
		},
		{
			name: "shadow mode overrides to Observe",
			trust: effective.EffectiveTrust{
				Requested:  effective.TrustLevelAuto,
				ShadowMode: true,
			},
			wantLevel:   effective.TrustLevelObserve,
			wantContain: "shadowMode",
		},
		{
			name: "action ceiling caps requested Auto",
			trust: effective.EffectiveTrust{
				Requested: effective.TrustLevelAuto,
				Ceiling:   effective.TrustLevelAITL,
			},
			wantLevel:   effective.TrustLevelAITL,
			wantContain: "action ceiling",
		},
		{
			name: "trust policy ceiling caps action ceiling",
			trust: effective.EffectiveTrust{
				Requested:     effective.TrustLevelAuto,
				Ceiling:       effective.TrustLevelAITL,
				PolicyCeiling: effective.TrustLevelHITL,
			},
			wantLevel:   effective.TrustLevelHITL,
			wantContain: "trust policy ceiling",
		},
		{
			name: "earned trust caps higher ceilings",
			trust: effective.EffectiveTrust{
				Requested:     effective.TrustLevelAuto,
				Ceiling:       effective.TrustLevelAuto,
				PolicyCeiling: effective.TrustLevelAITL,
				Earned:        effective.TrustLevelHITL,
			},
			wantLevel:   effective.TrustLevelHITL,
			wantContain: "earned trust",
		},
		{
			name: "all Auto yields Auto",
			trust: effective.EffectiveTrust{
				Requested:     effective.TrustLevelAuto,
				Ceiling:       effective.TrustLevelAuto,
				PolicyCeiling: effective.TrustLevelAuto,
				Earned:        effective.TrustLevelAuto,
			},
			wantLevel:   effective.TrustLevelAuto,
			wantContain: "requested",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, summary := tc.trust.ComputeEffective()
			if got != tc.wantLevel {
				t.Fatalf("ComputeEffective() = %q (%s), want %q", got, summary, tc.wantLevel)
			}
			if !strings.Contains(summary, tc.wantContain) {
				t.Fatalf("summary = %q, want substring %q", summary, tc.wantContain)
			}
		})
	}
}

func TestEffectiveAutomationHelpersAndValidation(t *testing.T) {
	t.Parallel()

	auto := &effective.EffectiveAutomation{
		SourceAPIVersion: "faberops.dev/v1alpha1",
		Name:             "oomkill-fixer",
		Namespace:        "faber",
		PlaybookName:     "oomkill-rightsizer",
		Model: effective.Model{
			ConnectorName: "litellm",
			Primary:       "gemini-4-neon",
		},
		Connectors: []effective.EffectiveConnector{
			{
				Name:         "litellm",
				Namespace:    "faber",
				Type:         effective.ConnectorTypeLLM,
				Protocol:     "openai",
				URL:          "http://litellm.ai.svc.cluster.local:4000/v1",
				Capabilities: []effective.ConnectorCapability{effective.ConnectorCapabilityRead},
				Default:      true,
			},
			{
				Name:         "matrix-ops",
				Namespace:    "faber",
				Type:         effective.ConnectorTypeMatrix,
				URL:          "https://matrix.example.com",
				Capabilities: []effective.ConnectorCapability{effective.ConnectorCapabilityNotify},
			},
		},
		Repositories: []effective.EffectiveRepository{
			{
				Name:          "home-ops",
				Namespace:     "faber",
				Kind:          "gitops",
				Provider:      "github",
				Owner:         "janpuc",
				Repo:          "home-ops",
				DefaultBranch: "main",
			},
		},
		Actions: []effective.EffectiveAction{
			{
				Name:           "open-fix-pr",
				Kind:           "OpenPR",
				When:           "output.needs_fix == true",
				RequestedTrust: effective.TrustLevelAITL,
				Ceiling:        effective.TrustLevelHITL,
				BlastRadius: effective.BlastRadius{
					Paths:    []string{"kubernetes/apps/**"},
					MaxFiles: 3,
					MaxLines: 80,
				},
			},
			{
				Name:           "notify-team",
				Kind:           "Notify",
				When:           "true",
				RequestedTrust: effective.TrustLevelAuto,
				Ceiling:        effective.TrustLevelAuto,
			},
		},
		Trust: effective.EffectiveTrust{
			Requested:     effective.TrustLevelAITL,
			Ceiling:       effective.TrustLevelAuto,
			PolicyCeiling: effective.TrustLevelAITL,
			Effective:     effective.TrustLevelAITL,
			Approvers: effective.ApproverPolicy{
				Configured: true,
				Users:      []string{"jan@example.com"},
			},
		},
		Targets: []effective.EffectiveTarget{
			{
				Cluster:    "local",
				Namespaces: []string{"media"},
				Resources:  []string{"pods", "deployments"},
			},
		},
		Limits: effective.EffectiveLimits{
			MaxSteps:        12,
			MaxInputTokens:  100000,
			MaxOutputTokens: 4096,
			MaxCostUSD:      "0.25",
			Timeout:         2 * time.Minute,
			MaxConcurrent:   2,
		},
	}

	if err := auto.Validate(); err != nil {
		t.Fatalf("Validate() unexpected error: %v", err)
	}
	if !auto.HasMutatingAction() {
		t.Fatal("expected HasMutatingAction to be true")
	}
	if repo := auto.PrimaryRepository(); repo == nil || repo.Name != "home-ops" {
		t.Fatalf("PrimaryRepository() = %+v, want home-ops", repo)
	}
	if llms := auto.ConnectorsByType(effective.ConnectorTypeLLM); len(llms) != 1 || !llms[0].HasCapability(effective.ConnectorCapabilityRead) {
		t.Fatalf("ConnectorsByType(llm) = %+v", llms)
	}
	if got := auto.EffectiveTrustForAction("open-fix-pr"); got != effective.TrustLevelHITL {
		t.Fatalf("EffectiveTrustForAction(open-fix-pr) = %q, want HITL", got)
	}
	if got := auto.EffectiveTrustForAction("notify-team"); got != effective.TrustLevelAITL {
		t.Fatalf("EffectiveTrustForAction(notify-team) = %q, want AITL (capped by PolicyCeiling)", got)
	}
	if got := auto.Limits.EffectiveMaxConcurrent(); got != 2 {
		t.Fatalf("EffectiveMaxConcurrent() = %d, want 2", got)
	}
	if got := (effective.EffectiveLimits{}).EffectiveMaxConcurrent(); got != 1 {
		t.Fatalf("zero EffectiveMaxConcurrent() = %d, want 1", got)
	}
	if got := auto.Trust.Approvers.EffectiveMinApprovals(); got != 1 {
		t.Fatalf("EffectiveMinApprovals() = %d, want 1", got)
	}
	if !auto.Targets[0].IsLocal() {
		t.Fatal("expected local target to report IsLocal() == true")
	}

	invalid := *auto
	invalid.Name = ""
	if err := invalid.Validate(); err == nil {
		t.Fatal("expected error for empty automation name")
	}
}

// TestEffectivePackageIsVersionAgnostic guarantees core files in internal/operator/effective
// never import CRD API packages, and no file in internal/operator/effective ever imports
// legacy api/v1alpha1 or internal/operator/controller.
func TestEffectivePackageIsVersionAgnostic(t *testing.T) {
	t.Parallel()

	alwaysForbidden := []string{
		"github.com/faberops/faber/api/v1alpha1",
		"github.com/faberops/faber/internal/operator/controller",
	}

	fset := token.NewFileSet()
	checked := 0
	err := filepath.WalkDir(".", func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		file, parseErr := parser.ParseFile(fset, path, nil, parser.ImportsOnly)
		if parseErr != nil {
			t.Fatalf("parse imports of %s: %v", path, parseErr)
		}
		checked++
		allowV1Beta1 := filepath.Base(path) == "v1beta1_builder.go"
		for _, imp := range file.Imports {
			importPath, unqErr := strconv.Unquote(imp.Path.Value)
			if unqErr != nil {
				t.Fatalf("unquote import %s: %v", imp.Path.Value, unqErr)
			}
			for _, prefix := range alwaysForbidden {
				if importPath == strings.TrimSuffix(prefix, "/") || strings.HasPrefix(importPath, prefix) {
					t.Errorf("effective seam violation: %s imports forbidden package %q", path, importPath)
				}
			}
			if !allowV1Beta1 && strings.HasPrefix(importPath, "github.com/faberops/faber/api/") {
				t.Errorf("effective core seam violation: %s must stay API-version-agnostic (imported %q)", path, importPath)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk internal/operator/effective: %v", err)
	}
	if checked == 0 {
		t.Fatal("expected at least one Go source file in internal/operator/effective")
	}
}
