package action

import (
	"context"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/operator/effective"
	"github.com/faberops/faber/internal/operator/forge"
)

type recordingReviewForge struct {
	stubForgeClient
	reviews  []forge.PRReviewRequest
	statuses []forge.CommitStatusRequest
}

func (r *recordingReviewForge) CreatePRReview(_ context.Context, req forge.PRReviewRequest) (*forge.PRReviewResult, error) {
	r.reviews = append(r.reviews, req)
	return &forge.PRReviewResult{
		ID:    int64(len(r.reviews)),
		URL:   "https://github.com/faberops/home-ops/pull/42#pullrequestreview-1",
		Event: req.Event,
	}, nil
}

func (r *recordingReviewForge) SetCommitStatus(_ context.Context, req forge.CommitStatusRequest) (*forge.CommitStatusResult, error) {
	r.statuses = append(r.statuses, req)
	return &forge.CommitStatusResult{
		ID:    int64(len(r.statuses)),
		URL:   "https://api.github.com/repos/faberops/home-ops/statuses/" + req.SHA,
		State: req.State,
	}, nil
}

func sealedReviewEvidence(now time.Time) *faberv1beta1.EvidenceStatus {
	zero := int32(0)
	sec := true
	ts := metav1.NewTime(now)
	digest := effective.ComputeVerdictDigest(effective.EvidenceInput{
		InputsDigest:      "sha256:0000000000000000000000000000000000000000000000000000000000000001",
		ModelDigest:       "sha256:0000000000000000000000000000000000000000000000000000000000000002",
		SandboxClass:      "image",
		ValidatorCommand:  "flate && kubeconform",
		ValidatorExitCode: 0,
		SecretScanPassed:  true,
	})
	return &faberv1beta1.EvidenceStatus{
		VerdictDigest:     digest,
		ValidatorExitCode: &zero,
		SecretScanPassed:  &sec,
		RecordedAt:        &ts,
	}
}

func TestReviewPRObserveAndHITLPostCommentAndCommitStatus(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 2, 11, 0, 0, 0, time.UTC)
	for _, trustLvl := range []faberv1beta1.TrustLevel{faberv1beta1.TrustLevelObserve, faberv1beta1.TrustLevelHITL} {
		t.Run(string(trustLvl), func(t *testing.T) {
			t.Parallel()
			fc := &recordingReviewForge{}
			router := NewRouter(RouterConfig{Forge: fc, Now: func() time.Time { return now }})

			act := &faberv1beta1.PlaybookAction{
				Name:    "review-pr",
				Kind:    faberv1beta1.ActionKindReviewPR,
				Ceiling: faberv1beta1.TrustLevelAuto,
				ReviewPR: &faberv1beta1.ReviewPRConfig{
					AllowApprove:           boolPtr(true),
					AllowRequestChanges:    boolPtr(true),
					MaxRiskScoreForApprove: int32Ptr(1),
				},
			}

			res, err := router.Dispatch(context.Background(), DispatchRequest{
				Action:           act,
				RequestedTrust:   trustLvl,
				PlaybookVerified: true,
				EarnedTrust:      trustLvl,
				TrustPolicy: &faberv1beta1.TrustPolicy{
					ObjectMeta: metav1.ObjectMeta{Name: "default"},
					Spec:       faberv1beta1.TrustPolicySpec{DefaultCeiling: faberv1beta1.TrustLevelAuto},
				},
				ReviewPR: &ReviewPRActionRequest{
					PRNumber:       42,
					CommitSHA:      "abc1234",
					Summary:        "Clean HelmRelease patch bump.",
					RequestedEvent: forge.ReviewEventApprove,
					RiskScore:      1,
					RiskScoreSet:   true,
					Comments: []forge.PRReviewComment{
						{Path: "kubernetes/apps/app/helmrelease.yaml", Line: 18, Body: "Image digest verified."},
					},
				},
			})
			if err != nil {
				t.Fatalf("Dispatch(%s): %v", trustLvl, err)
			}
			if res.Status.Status != "succeeded" {
				t.Fatalf("status = %q, want succeeded (msg=%q)", res.Status.Status, res.Status.Message)
			}
			if len(fc.reviews) != 1 || fc.reviews[0].Event != forge.ReviewEventComment {
				t.Fatalf("expected 1 COMMENT review under %s, got %+v", trustLvl, fc.reviews)
			}
			if len(fc.reviews[0].Comments) != 1 {
				t.Fatalf("expected inline comment preserved, got %+v", fc.reviews[0].Comments)
			}
			if len(fc.statuses) != 1 || fc.statuses[0].Context != "faber/review" || fc.statuses[0].State != forge.CommitStatusStateSuccess {
				t.Fatalf("unexpected commit status under %s: %+v", trustLvl, fc.statuses)
			}
			if res.ReviewResult == nil || res.ReviewResult.DowngradedFrom != forge.ReviewEventApprove {
				t.Fatalf("expected downgrade from APPROVE recorded, got %+v", res.ReviewResult)
			}
		})
	}
}

func TestReviewPRAITLApproveRequestChangesAndRiskCeiling(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 2, 11, 0, 0, 0, time.UTC)
	tp := &faberv1beta1.TrustPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "pr-aitl"},
		Spec:       faberv1beta1.TrustPolicySpec{DefaultCeiling: faberv1beta1.TrustLevelAITL},
	}

	// 1. Passing AITL verifier + risk 0 <= maxRisk 0 + allowApprove + sealed evidence -> APPROVE.
	fcApprove := &recordingReviewForge{}
	rApprove := NewRouter(RouterConfig{Forge: fcApprove, Now: func() time.Time { return now }})
	actApprove := &faberv1beta1.PlaybookAction{
		Name:    "review-pr",
		Kind:    faberv1beta1.ActionKindReviewPR,
		Ceiling: faberv1beta1.TrustLevelAITL,
		ReviewPR: &faberv1beta1.ReviewPRConfig{
			AllowApprove:           boolPtr(true),
			AllowRequestChanges:    boolPtr(true),
			MaxRiskScoreForApprove: int32Ptr(0),
		},
	}
	res, err := rApprove.Dispatch(context.Background(), DispatchRequest{
		Action:           actApprove,
		RequestedTrust:   faberv1beta1.TrustLevelAITL,
		PlaybookVerified: true,
		EarnedTrust:      faberv1beta1.TrustLevelAITL,
		TrustPolicy:      tp,
		VerifierRan:      true,
		VerifierApproved: true,
		VerifierReason:   "Independent verifier confirmed clean diff.",
		Evidence:         sealedReviewEvidence(now),
		ReviewPR: &ReviewPRActionRequest{
			PRNumber:       42,
			CommitSHA:      "sha-ok",
			Summary:        "No schema or workload risk.",
			RequestedEvent: forge.ReviewEventApprove,
			RiskScore:      0,
			RiskScoreSet:   true,
			VerifierModel:  "openai/gpt-6.2-sol",
		},
	})
	if err != nil {
		t.Fatalf("AITL APPROVE dispatch failed: %v", err)
	}
	if len(fcApprove.reviews) != 1 || fcApprove.reviews[0].Event != forge.ReviewEventApprove {
		t.Fatalf("expected APPROVE under passing AITL, got %+v", fcApprove.reviews)
	}
	if !strings.Contains(fcApprove.reviews[0].Body, "Cross-vendor verifier (openai/gpt-6.2-sol):** approved") {
		t.Fatalf("review body missing cross-vendor verifier summary:\n%s", fcApprove.reviews[0].Body)
	}
	if res.ReviewResult.CommitStatusState != forge.CommitStatusStateSuccess {
		t.Fatalf("status state = %q, want success", res.ReviewResult.CommitStatusState)
	}

	// 2. Risk score 1 exceeds explicit maxRiskScoreForApprove=0 -> downgraded to COMMENT.
	fcRisk := &recordingReviewForge{}
	rRisk := NewRouter(RouterConfig{Forge: fcRisk, Now: func() time.Time { return now }})
	resRisk, err := rRisk.Dispatch(context.Background(), DispatchRequest{
		Action:           actApprove,
		RequestedTrust:   faberv1beta1.TrustLevelAITL,
		PlaybookVerified: true,
		EarnedTrust:      faberv1beta1.TrustLevelAITL,
		TrustPolicy:      tp,
		VerifierRan:      true,
		VerifierApproved: true,
		Evidence:         sealedReviewEvidence(now),
		ReviewPR: &ReviewPRActionRequest{
			PRNumber:       42,
			CommitSHA:      "sha-risk1",
			Summary:        "Minor risk.",
			RequestedEvent: forge.ReviewEventApprove,
			RiskScore:      1,
			RiskScoreSet:   true,
		},
	})
	if err != nil {
		t.Fatalf("risk exceeded dispatch failed: %v", err)
	}
	if fcRisk.reviews[0].Event != forge.ReviewEventComment {
		t.Fatalf("expected downgrade to COMMENT when risk 1 > maxRisk 0, got %q", fcRisk.reviews[0].Event)
	}
	if !strings.Contains(resRisk.ReviewResult.DowngradeReason, "exceeds maxRiskScoreForApprove 0") {
		t.Fatalf("unexpected downgrade reason: %q", resRisk.ReviewResult.DowngradeReason)
	}

	// 3. Cross-vendor verifier rejection fails closed on APPROVE and posts failure commit status.
	fcRej := &recordingReviewForge{}
	rRej := NewRouter(RouterConfig{Forge: fcRej, Now: func() time.Time { return now }})
	resRej, err := rRej.Dispatch(context.Background(), DispatchRequest{
		Action:           actApprove,
		RequestedTrust:   faberv1beta1.TrustLevelAITL,
		PlaybookVerified: true,
		EarnedTrust:      faberv1beta1.TrustLevelAITL,
		TrustPolicy:      tp,
		VerifierRan:      true,
		VerifierApproved: false,
		VerifierReason:   "Missing resource limits on new container.",
		Evidence:         sealedReviewEvidence(now),
		ReviewPR: &ReviewPRActionRequest{
			PRNumber:       42,
			CommitSHA:      "sha-rej",
			Summary:        "Looks okay.",
			RequestedEvent: forge.ReviewEventApprove,
			RiskScore:      0,
			RiskScoreSet:   true,
		},
	})
	if err != nil {
		t.Fatalf("verifier rejected dispatch failed: %v", err)
	}
	if fcRej.reviews[0].Event != forge.ReviewEventComment {
		t.Fatalf("expected verifier rejection to downgrade APPROVE to COMMENT, got %q", fcRej.reviews[0].Event)
	}
	if resRej.ReviewResult.CommitStatusState != forge.CommitStatusStateFailure {
		t.Fatalf("expected failure commit status when verifier rejected, got %q", resRej.ReviewResult.CommitStatusState)
	}

	// 4. AITL REQUEST_CHANGES posts REQUEST_CHANGES + failure commit status.
	fcRC := &recordingReviewForge{}
	rRC := NewRouter(RouterConfig{Forge: fcRC, Now: func() time.Time { return now }})
	resRC, err := rRC.Dispatch(context.Background(), DispatchRequest{
		Action:           actApprove,
		RequestedTrust:   faberv1beta1.TrustLevelAITL,
		PlaybookVerified: true,
		EarnedTrust:      faberv1beta1.TrustLevelAITL,
		TrustPolicy:      tp,
		VerifierRan:      true,
		VerifierApproved: true,
		Evidence:         sealedReviewEvidence(now),
		ReviewPR: &ReviewPRActionRequest{
			PRNumber:       42,
			CommitSHA:      "sha-rc",
			Summary:        "Helm values break strict schema.",
			RequestedEvent: forge.ReviewEventRequestChanges,
			RiskScore:      4,
			RiskScoreSet:   true,
		},
	})
	if err != nil {
		t.Fatalf("AITL REQUEST_CHANGES dispatch failed: %v", err)
	}
	if fcRC.reviews[0].Event != forge.ReviewEventRequestChanges {
		t.Fatalf("expected REQUEST_CHANGES, got %q", fcRC.reviews[0].Event)
	}
	if resRC.ReviewResult.CommitStatusState != forge.CommitStatusStateFailure {
		t.Fatalf("expected failure commit status for REQUEST_CHANGES, got %q", resRC.ReviewResult.CommitStatusState)
	}
}

func TestReviewPRNeverApprovesDestructiveCRDOrPVCDiffs(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 2, 11, 0, 0, 0, time.UTC)
	tp := &faberv1beta1.TrustPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "auto-policy"},
		Spec:       faberv1beta1.TrustPolicySpec{DefaultCeiling: faberv1beta1.TrustLevelAuto},
	}
	act := &faberv1beta1.PlaybookAction{
		Name:    "review-pr",
		Kind:    faberv1beta1.ActionKindReviewPR,
		Ceiling: faberv1beta1.TrustLevelAuto,
		ReviewPR: &faberv1beta1.ReviewPRConfig{
			AllowApprove:           boolPtr(true),
			MaxRiskScoreForApprove: int32Ptr(5),
		},
	}

	cases := []struct {
		name string
		req  ReviewPRActionRequest
	}{
		{
			name: "crd kind",
			req: ReviewPRActionRequest{
				PRNumber:       10,
				CommitSHA:      "sha-crd",
				RequestedEvent: forge.ReviewEventApprove,
				RiskScore:      0,
				RiskScoreSet:   true,
				ChangedKinds:   []string{"CustomResourceDefinition"},
			},
		},
		{
			name: "pvc kind",
			req: ReviewPRActionRequest{
				PRNumber:       11,
				CommitSHA:      "sha-pvc",
				RequestedEvent: forge.ReviewEventApprove,
				RiskScore:      0,
				RiskScoreSet:   true,
				ChangedKinds:   []string{"PersistentVolumeClaim"},
			},
		},
		{
			name: "crd path",
			req: ReviewPRActionRequest{
				PRNumber:       12,
				CommitSHA:      "sha-crd-path",
				RequestedEvent: forge.ReviewEventApprove,
				RiskScore:      0,
				RiskScoreSet:   true,
				ChangedPaths:   []string{"charts/faber/crds/faberops.dev_playbooks.yaml"},
			},
		},
		{
			name: "statefulset volumeClaimTemplates diff",
			req: ReviewPRActionRequest{
				PRNumber:       13,
				CommitSHA:      "sha-vct",
				RequestedEvent: forge.ReviewEventApprove,
				RiskScore:      0,
				RiskScoreSet:   true,
				UnifiedDiff:    "+  volumeClaimTemplates:\n+    - metadata:\n+        name: data\n",
			},
		},
		{
			name: "explicit destructive flag",
			req: ReviewPRActionRequest{
				PRNumber:          14,
				CommitSHA:         "sha-dest",
				RequestedEvent:    forge.ReviewEventApprove,
				RiskScore:         0,
				RiskScoreSet:      true,
				DestructiveDiff:   true,
				DestructiveReason: "immutable pod selector changed",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fc := &recordingReviewForge{}
			router := NewRouter(RouterConfig{Forge: fc, Now: func() time.Time { return now }})
			res, err := router.Dispatch(context.Background(), DispatchRequest{
				Action:           act,
				RequestedTrust:   faberv1beta1.TrustLevelAuto,
				PlaybookVerified: true,
				EarnedTrust:      faberv1beta1.TrustLevelAuto,
				TrustPolicy:      tp,
				HumanApproved:    true,
				Evidence:         sealedReviewEvidence(now),
				ReviewPR:         &tc.req,
			})
			if err != nil {
				t.Fatalf("Dispatch(%s): %v", tc.name, err)
			}
			if len(fc.reviews) != 1 {
				t.Fatalf("expected 1 review call, got %d", len(fc.reviews))
			}
			if fc.reviews[0].Event != forge.ReviewEventComment {
				t.Fatalf("%s: expected destructive/CRD/PVC diff to block APPROVE and downgrade to COMMENT, got %q", tc.name, fc.reviews[0].Event)
			}
			if !res.ReviewResult.DestructiveDiff {
				t.Fatalf("%s: expected DestructiveDiff=true", tc.name)
			}
		})
	}
}

func TestRenderReviewPRBodyCommandHints(t *testing.T) {
	t.Parallel()

	body := renderReviewPRBody(
		ReviewPRActionRequest{
			Summary: "Looks good overall.",
		},
		reviewPolicyOutcome{
			RiskScore:      1,
			EffectiveEvent: forge.ReviewEventComment,
		},
	)
	for _, want := range []string{"`@faberops-bot review`", "`@faberops-bot fix <instruction>`"} {
		if !strings.Contains(body, want) {
			t.Fatalf("renderReviewPRBody() missing %s:\n%s", want, body)
		}
	}
}
