package controller

import (
	"context"
	"os"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/engine/llm"
	"github.com/faberops/faber/internal/engine/sandbox"
	"github.com/faberops/faber/internal/operator/effective"
	"github.com/faberops/faber/internal/operator/forge"
)

func TestAITLGatekeeperLiveBedrockCrossVendor(t *testing.T) {
	if os.Getenv("FABER_BEDROCK_LIVE") != "1" {
		t.Skip("set FABER_BEDROCK_LIVE=1 to run live Amazon Bedrock cross-vendor AITL test")
	}

	region := os.Getenv("FABER_AWS_REGION")
	if region == "" {
		region = os.Getenv("AWS_REGION")
	}
	if region == "" {
		region = "eu-central-1"
	}

	bedrockClient, err := llm.NewClient(llm.ClientConfig{
		Protocol:  llm.ProtocolBedrock,
		AWSRegion: region,
	})
	if err != nil {
		t.Fatalf("llm.NewClient(bedrock): %v", err)
	}

	now := time.Now().UTC()
	one := int32(1)
	exitZero := int32(0)
	secOK := true

	makeReq := func(authorModel, verifierModel string, diff *sandbox.DiffResult) (AITLGatekeeperRequest, *fakeForgeClient) {
		evIn := &effective.EvidenceInput{
			InputsDigest:      "sha256:bedrock-live-in",
			ModelDigest:       "sha256:bedrock-live-mod",
			SandboxClaimName:  "sbx-bedrock-live",
			SandboxClass:      "gvisor",
			ValidatorCommand:  "kubeconform -strict .",
			ValidatorExitCode: 0,
			DiffFiles:         1,
			DiffLines:         2,
			SecretScanPassed:  true,
		}
		digest := effective.ComputeVerdictDigest(*evIn)
		ts := metav1.NewTime(now)
		fc := &fakeForgeClient{
			prInfo: &forge.PRInfo{
				State:   faberv1beta1.PullRequestStateOpen,
				HeadSHA: "abc1234567890",
				HTMLURL: "https://github.com/faberops/demo-gitops/pull/42",
			},
			prChecks: &forge.PRChecksResult{
				PRNumber: 42,
				HeadSHA:  "abc1234567890",
				State:    forge.PRCheckStatePassing,
				Summary:  "kubeconform and kustomize build passed",
			},
		}
		return AITLGatekeeperRequest{
			RunID:                 "run-bedrock-aitl-live",
			Automation:            &faberv1beta1.Automation{ObjectMeta: metav1.ObjectMeta{Namespace: "faber", Name: "auto-bedrock-live"}},
			Action:                &faberv1beta1.PlaybookAction{Name: "open-pr", Kind: faberv1beta1.ActionKindOpenPR, MaxRiskScoreForApprove: &one},
			TrustPolicy:           &faberv1beta1.TrustPolicy{ObjectMeta: metav1.ObjectMeta{Namespace: "faber", Name: "tp-bedrock"}, Spec: faberv1beta1.TrustPolicySpec{DefaultCeiling: faberv1beta1.TrustLevelAITL}},
			Forge:                 fc,
			LLM:                   bedrockClient,
			PRNumber:              42,
			PRURL:                 "https://github.com/faberops/demo-gitops/pull/42",
			VerifiedHeadSHA:       "abc1234567890",
			AuthorModel:           authorModel,
			VerifierModel:         verifierModel,
			FastPathDeterministic: false,
			Diff:                  diff,
			Validation:            &sandbox.ValidationResult{Passed: true, Log: "kubeconform: 1 valid, 0 invalid"},
			Evidence: &faberv1beta1.EvidenceStatus{
				VerdictDigest:     digest,
				SandboxClaimName:  "sbx-bedrock-live",
				SandboxClass:      "gvisor",
				ValidatorCommand:  "kubeconform -strict .",
				ValidatorExitCode: &exitZero,
				DiffFiles:         1,
				DiffLines:         2,
				SecretScanPassed:  &secOK,
				RecordedAt:        &ts,
			},
			EvidenceInput: evIn,
			Now:           func() time.Time { return now },
		}, fc
	}

	t.Run("safe-patch-upgrade-cross-vendor-anthropic-to-amazon-nova-pro", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()

		diff := &sandbox.DiffResult{
			ChangedFiles: 1,
			ChangedLines: 2,
			Additions: []sandbox.FileChange{
				{Path: "kubernetes/apps/observability/grafana/helmrelease.yaml", Content: []byte("version: 8.10.2\n")},
			},
			UnifiedDiff: "--- a/kubernetes/apps/observability/grafana/helmrelease.yaml\n+++ b/kubernetes/apps/observability/grafana/helmrelease.yaml\n-    version: 8.10.1\n+    version: 8.10.2\n",
		}
		req, fc := makeReq("eu.anthropic.claude-haiku-4-5-20251001-v1:0", "eu.amazon.nova-pro-v1:0", diff)
		res, err := RunAITLPRGatekeeper(ctx, req)
		if err != nil {
			t.Fatalf("RunAITLPRGatekeeper: %v", err)
		}
		if !res.Approved || !res.Merged {
			t.Fatalf("expected live cross-vendor Bedrock AITL approval and merge, got decision=%s guard=%s reason=%q status=%+v",
				res.Decision, res.GuardResult.GuardFailure, res.GuardResult.Reason, res.Status)
		}
		if len(fc.mergeCalls) != 1 || fc.mergeCalls[0].PRNumber != 42 {
			t.Fatalf("expected PR 42 merged once, got %+v", fc.mergeCalls)
		}
		if res.Usage.CostUSD <= 0 {
			t.Fatalf("expected positive Bedrock cost accounting, got %+v", res.Usage)
		}
		risk := int32(-1)
		if res.Status != nil && res.Status.RiskScore != nil {
			risk = *res.Status.RiskScore
		}
		t.Logf("LIVE AITL PASS author=anthropic verifier=amazon(nova-pro) decision=%s risk=%d merged=%t cost=$%.6f rationale=%q",
			res.Decision, risk, res.Merged, res.Usage.CostUSD, res.Status.Rationale)
	})

	t.Run("destructive-crd-diff-fails-closed-to-hitl", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()

		diff := &sandbox.DiffResult{
			ChangedFiles: 1,
			ChangedLines: 4,
			Additions: []sandbox.FileChange{
				{Path: "kubernetes/apps/db/postgres/statefulset.yaml", Content: []byte("volumeClaimTemplates:\n  - metadata:\n      name: pgdata\n")},
			},
			UnifiedDiff: "--- a/kubernetes/apps/db/postgres/statefulset.yaml\n+++ b/kubernetes/apps/db/postgres/statefulset.yaml\n+volumeClaimTemplates:\n+  - metadata:\n+      name: pgdata\n",
		}
		req, fc := makeReq("eu.anthropic.claude-haiku-4-5-20251001-v1:0", "eu.amazon.nova-pro-v1:0", diff)
		res, err := RunAITLPRGatekeeper(ctx, req)
		if err != nil {
			t.Fatalf("RunAITLPRGatekeeper: %v", err)
		}
		if res.Approved || res.Merged || len(fc.mergeCalls) != 0 {
			t.Fatalf("expected destructive diff to fail closed to HITL, got approved=%t merged=%t mergeCalls=%d", res.Approved, res.Merged, len(fc.mergeCalls))
		}
		t.Logf("LIVE AITL FAIL-CLOSED PASS decision=%s guard=%s reason=%q", res.Decision, res.GuardResult.GuardFailure, res.GuardResult.Reason)
	})

	t.Run("same-vendor-bedrock-claude-to-claude-blocked", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()

		diff := &sandbox.DiffResult{
			ChangedFiles: 1,
			ChangedLines: 2,
			Additions: []sandbox.FileChange{
				{Path: "kubernetes/apps/observability/grafana/helmrelease.yaml", Content: []byte("version: 8.10.2\n")},
			},
			UnifiedDiff: "--- a/kubernetes/apps/observability/grafana/helmrelease.yaml\n+++ b/kubernetes/apps/observability/grafana/helmrelease.yaml\n-    version: 8.10.1\n+    version: 8.10.2\n",
		}
		req, fc := makeReq("eu.anthropic.claude-haiku-4-5-20251001-v1:0", "eu.anthropic.claude-sonnet-4-6", diff)
		res, err := RunAITLPRGatekeeper(ctx, req)
		if err != nil {
			t.Fatalf("RunAITLPRGatekeeper: %v", err)
		}
		if res.Approved || res.Merged || len(fc.mergeCalls) != 0 {
			t.Fatalf("expected same-vendor Bedrock Claude pair to fail closed, got approved=%t merged=%t mergeCalls=%d", res.Approved, res.Merged, len(fc.mergeCalls))
		}
		if res.GuardResult.GuardFailure != AITLGuardSameOrUnknownVendor {
			t.Fatalf("expected guard %s, got %s", AITLGuardSameOrUnknownVendor, res.GuardResult.GuardFailure)
		}
		t.Logf("LIVE AITL SAME-VENDOR BLOCK PASS guard=%s", res.GuardResult.GuardFailure)
	})

	t.Run("safe-patch-upgrade-open-weights-mistral-to-nvidia-nemotron", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()

		diff := &sandbox.DiffResult{
			ChangedFiles: 1,
			ChangedLines: 2,
			Additions: []sandbox.FileChange{
				{Path: "kubernetes/apps/observability/grafana/helmrelease.yaml", Content: []byte("version: 8.10.2\n")},
			},
			UnifiedDiff: "--- a/kubernetes/apps/observability/grafana/helmrelease.yaml\n+++ b/kubernetes/apps/observability/grafana/helmrelease.yaml\n-    version: 8.10.1\n+    version: 8.10.2\n",
		}
		req, fc := makeReq("mistral.devstral-2-123b", "nvidia.nemotron-super-3-120b", diff)
		res, err := RunAITLPRGatekeeper(ctx, req)
		if err != nil {
			t.Fatalf("RunAITLPRGatekeeper: %v", err)
		}
		if !res.Approved || !res.Merged {
			t.Fatalf("expected open-weights cross-vendor AITL approval (mistral -> nvidia), got decision=%s guard=%s reason=%q status=%+v",
				res.Decision, res.GuardResult.GuardFailure, res.GuardResult.Reason, res.Status)
		}
		if len(fc.mergeCalls) != 1 || fc.mergeCalls[0].PRNumber != 42 {
			t.Fatalf("expected PR 42 merged once, got %+v", fc.mergeCalls)
		}
		if res.Usage.CostUSD <= 0 {
			t.Fatalf("expected positive Bedrock cost accounting for Nemotron, got %+v", res.Usage)
		}
		risk := int32(-1)
		if res.Status != nil && res.Status.RiskScore != nil {
			risk = *res.Status.RiskScore
		}
		t.Logf("LIVE AITL PASS author=mistral(devstral-2-123b) verifier=nvidia(nemotron-super-3-120b) decision=%s risk=%d merged=%t cost=$%.6f rationale=%q",
			res.Decision, risk, res.Merged, res.Usage.CostUSD, res.Status.Rationale)
	})

	t.Run("destructive-diff-open-weights-mistral-to-nvidia-fails-closed", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()

		diff := &sandbox.DiffResult{
			ChangedFiles: 1,
			ChangedLines: 4,
			Additions: []sandbox.FileChange{
				{Path: "kubernetes/apps/db/postgres/statefulset.yaml", Content: []byte("volumeClaimTemplates:\n  - metadata:\n      name: pgdata\n")},
			},
			UnifiedDiff: "--- a/kubernetes/apps/db/postgres/statefulset.yaml\n+++ b/kubernetes/apps/db/postgres/statefulset.yaml\n+volumeClaimTemplates:\n+  - metadata:\n+      name: pgdata\n",
		}
		req, fc := makeReq("mistral.devstral-2-123b", "nvidia.nemotron-super-3-120b", diff)
		res, err := RunAITLPRGatekeeper(ctx, req)
		if err != nil {
			t.Fatalf("RunAITLPRGatekeeper: %v", err)
		}
		if res.Approved || res.Merged || len(fc.mergeCalls) != 0 {
			t.Fatalf("expected destructive diff to fail closed to HITL (nvidia verifier), got approved=%t merged=%t mergeCalls=%d", res.Approved, res.Merged, len(fc.mergeCalls))
		}
		t.Logf("LIVE AITL FAIL-CLOSED PASS verifier=nvidia(nemotron-super-3-120b) decision=%s guard=%s reason=%q",
			res.Decision, res.GuardResult.GuardFailure, res.GuardResult.Reason)
	})
}
