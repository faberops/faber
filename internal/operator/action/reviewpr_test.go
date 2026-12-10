package action

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/operator/effective"
	"github.com/faberops/faber/internal/operator/forge"
	"github.com/faberops/faber/internal/operator/forge/forgetypes"
	"github.com/faberops/faber/internal/store"
)

type recordingReviewForge struct {
	stubForgeClient
	mu         sync.Mutex
	reviews    []forge.PRReviewRequest
	statuses   []forge.CommitStatusRequest
	comments   []forge.CommentOnPRRequest
	reviewErr  error
	commentErr error
	statusErr  error
}

func (r *recordingReviewForge) FindPRAnswer(_ context.Context, pr int, marker string, review bool) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if review {
		for _, req := range r.reviews {
			if req.PRNumber == pr && forgetypes.HasReviewAnswerMarker(req.Body, marker) {
				return true, nil
			}
		}
	} else {
		for _, req := range r.comments {
			if req.PRNumber == pr && forgetypes.HasReviewAnswerMarker(req.Body, marker) {
				return true, nil
			}
		}
	}
	return false, nil
}

func (r *recordingReviewForge) CommentOnPR(_ context.Context, req forge.CommentOnPRRequest) (*forge.CommentResult, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.commentErr != nil {
		return nil, r.commentErr
	}
	r.comments = append(r.comments, req)
	return &forge.CommentResult{
		ID:  int64(len(r.comments)),
		URL: "https://github.com/example/demo/pull/42#issuecomment-1",
	}, nil
}

func (r *recordingReviewForge) CreatePRReview(_ context.Context, req forge.PRReviewRequest) (*forge.PRReviewResult, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.reviewErr != nil {
		return nil, r.reviewErr
	}
	r.reviews = append(r.reviews, req)
	return &forge.PRReviewResult{
		ID:    int64(len(r.reviews)),
		URL:   "https://github.com/example/demo/pull/42#pullrequestreview-1",
		Event: req.Event,
	}, nil
}

func (r *recordingReviewForge) SetCommitStatus(_ context.Context, req forge.CommitStatusRequest) (*forge.CommitStatusResult, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.statusErr != nil {
		return nil, r.statusErr
	}
	r.statuses = append(r.statuses, req)
	return &forge.CommitStatusResult{
		ID:    int64(len(r.statuses)),
		URL:   "https://api.github.com/repos/example/demo/statuses/" + req.SHA,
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

func TestReviewPRNoFindingsDefaultsAndDedup(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	tp := &faberv1beta1.TrustPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "default"},
		Spec:       faberv1beta1.TrustPolicySpec{DefaultCeiling: faberv1beta1.TrustLevelHITL},
	}
	act := &faberv1beta1.PlaybookAction{
		Name:     "review-pr",
		Kind:     faberv1beta1.ActionKindReviewPR,
		Ceiling:  faberv1beta1.TrustLevelHITL,
		ReviewPR: &faberv1beta1.ReviewPRConfig{},
	}

	t.Run("comment command noop posts COMMENT review and success status", func(t *testing.T) {
		t.Parallel()
		fc := &recordingReviewForge{}
		router := NewRouter(RouterConfig{Forge: fc, Now: func() time.Time { return now }})

		req := DispatchRequest{
			Action:           act,
			RequestedTrust:   faberv1beta1.TrustLevelHITL,
			PlaybookVerified: true,
			EarnedTrust:      faberv1beta1.TrustLevelHITL,
			TrustPolicy:      tp,
			ReviewPR: &ReviewPRActionRequest{
				RepoKey:            "github.com/acme/demo",
				PRNumber:           42,
				CommitSHA:          "abcdef1234567890",
				Summary:            "Diff matches chart defaults with no policy violations.\nSecond line ignored.",
				NoFindings:         true,
				FromCommentCommand: true,
			},
		}

		res, err := router.Dispatch(context.Background(), req)
		if err != nil {
			t.Fatalf("Dispatch: %v", err)
		}
		if res.Status.Status != "succeeded" {
			t.Fatalf("status = %q, want succeeded", res.Status.Status)
		}
		if len(fc.reviews) != 1 {
			t.Fatalf("expected 1 review, got %d", len(fc.reviews))
		}
		if fc.reviews[0].Event != forge.ReviewEventComment {
			t.Fatalf("review event = %q, want COMMENT", fc.reviews[0].Event)
		}
		if !strings.Contains(fc.reviews[0].Body, "No findings at abcdef1") {
			t.Fatalf("review body missing short SHA line: %q", fc.reviews[0].Body)
		}
		if !strings.Contains(fc.reviews[0].Body, "Diff matches chart defaults with no policy violations.") {
			t.Fatalf("review body missing one-line reason: %q", fc.reviews[0].Body)
		}
		if strings.Contains(fc.reviews[0].Body, "Second line ignored.") {
			t.Fatalf("review body should only include one-line reason: %q", fc.reviews[0].Body)
		}
		if len(fc.statuses) != 1 || fc.statuses[0].Context != "faber/review" || fc.statuses[0].State != forge.CommitStatusStateSuccess {
			t.Fatalf("unexpected commit statuses: %+v", fc.statuses)
		}

		// Repeated at the same head SHA must not post a second identical comment.
		res2, err := router.Dispatch(context.Background(), req)
		if err != nil {
			t.Fatalf("second Dispatch: %v", err)
		}
		if len(fc.reviews) != 1 {
			t.Fatalf("expected no second identical review at same SHA, got %d", len(fc.reviews))
		}
		if res2.ReviewResult == nil || !res2.ReviewResult.CommentSkippedDuplicate {
			t.Fatalf("expected CommentSkippedDuplicate=true on repeat at same SHA")
		}
	})

	t.Run("automatic PR event noop posts only success status", func(t *testing.T) {
		t.Parallel()
		fc := &recordingReviewForge{}
		router := NewRouter(RouterConfig{Forge: fc, Now: func() time.Time { return now }})

		res, err := router.Dispatch(context.Background(), DispatchRequest{
			Action:           act,
			RequestedTrust:   faberv1beta1.TrustLevelHITL,
			PlaybookVerified: true,
			EarnedTrust:      faberv1beta1.TrustLevelHITL,
			TrustPolicy:      tp,
			ReviewPR: &ReviewPRActionRequest{
				RepoKey:            "github.com/acme/demo",
				PRNumber:           42,
				CommitSHA:          "abcdef1234567890",
				Summary:            "Nothing to flag.",
				NoFindings:         true,
				FromCommentCommand: false,
			},
		})
		if err != nil {
			t.Fatalf("Dispatch: %v", err)
		}
		if res.Status.Status != "succeeded" {
			t.Fatalf("status = %q, want succeeded", res.Status.Status)
		}
		if len(fc.reviews) != 0 || len(fc.comments) != 0 {
			t.Fatalf("expected no review or comment on automatic PR event noop, got reviews=%d comments=%d", len(fc.reviews), len(fc.comments))
		}
		if len(fc.statuses) != 1 || fc.statuses[0].Context != "faber/review" || fc.statuses[0].State != forge.CommitStatusStateSuccess || fc.statuses[0].Description != "No findings" {
			t.Fatalf("unexpected commit status: %+v", fc.statuses)
		}
	})
}

func TestReviewPRFailureReportingAndDedup(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)

	t.Run("automatic PR event failure posts error status only", func(t *testing.T) {
		t.Parallel()
		fc := &recordingReviewForge{}
		router := NewRouter(RouterConfig{Forge: fc, Now: func() time.Time { return now }})

		res, err := router.PublishReviewPRFailure(context.Background(), ReviewPRFailureRequest{
			RepoKey:            "github.com/acme/demo",
			PRNumber:           42,
			CommitSHA:          "abcdef1234567890",
			Reason:             "context deadline exceeded",
			FromCommentCommand: false,
		})
		if err != nil {
			t.Fatalf("PublishReviewPRFailure: %v", err)
		}
		if res.CommitStatusState != forge.CommitStatusStateError {
			t.Fatalf("status state = %q, want error", res.CommitStatusState)
		}
		if len(fc.statuses) != 1 || fc.statuses[0].State != forge.CommitStatusStateError || fc.statuses[0].Context != "faber/review" || !strings.Contains(fc.statuses[0].Description, "context deadline exceeded") {
			t.Fatalf("unexpected commit statuses: %+v", fc.statuses)
		}
		if len(fc.comments) != 0 {
			t.Fatalf("expected no PR comment for automatic PR event failure, got %+v", fc.comments)
		}
	})

	t.Run("comment command failure posts error status and deduplicated comment", func(t *testing.T) {
		t.Parallel()
		fc := &recordingReviewForge{}
		router := NewRouter(RouterConfig{Forge: fc, Now: func() time.Time { return now }})

		req := ReviewPRFailureRequest{
			RepoKey:            "github.com/acme/demo",
			PRNumber:           42,
			CommitSHA:          "abcdef1234567890",
			Reason:             "context deadline exceeded",
			FromCommentCommand: true,
		}
		res, err := router.PublishReviewPRFailure(context.Background(), req)
		if err != nil {
			t.Fatalf("PublishReviewPRFailure: %v", err)
		}
		if res.CommentSkippedDuplicate {
			t.Fatalf("first failure comment should not be skipped")
		}
		if len(fc.statuses) != 1 || fc.statuses[0].State != forge.CommitStatusStateError || !strings.Contains(fc.statuses[0].Description, "context deadline exceeded") {
			t.Fatalf("unexpected commit statuses: %+v", fc.statuses)
		}
		if len(fc.comments) != 1 || !strings.Contains(fc.comments[0].Body, "context deadline exceeded") {
			t.Fatalf("unexpected failure comments: %+v", fc.comments)
		}

		res2, err := router.PublishReviewPRFailure(context.Background(), req)
		if err != nil {
			t.Fatalf("second PublishReviewPRFailure: %v", err)
		}
		if !res2.CommentSkippedDuplicate || len(fc.comments) != 1 {
			t.Fatalf("expected duplicate failure comment skipped at same SHA, got count=%d skipped=%v", len(fc.comments), res2.CommentSkippedDuplicate)
		}
	})
}

func TestReviewPROnNoFindingsConfigModes(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	autoPolicy := &faberv1beta1.TrustPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "auto"},
		Spec:       faberv1beta1.TrustPolicySpec{DefaultCeiling: faberv1beta1.TrustLevelAuto},
	}
	hitlPolicy := &faberv1beta1.TrustPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "hitl"},
		Spec:       faberv1beta1.TrustPolicySpec{DefaultCeiling: faberv1beta1.TrustLevelHITL},
	}

	t.Run("status overrides comment command default", func(t *testing.T) {
		t.Parallel()
		fc := &recordingReviewForge{}
		router := NewRouter(RouterConfig{Forge: fc, Now: func() time.Time { return now }})
		act := &faberv1beta1.PlaybookAction{
			Name:    "review-pr",
			Kind:    faberv1beta1.ActionKindReviewPR,
			Ceiling: faberv1beta1.TrustLevelHITL,
			ReviewPR: &faberv1beta1.ReviewPRConfig{
				OnNoFindings: faberv1beta1.ReviewPROnNoFindingsStatus,
			},
		}
		if _, err := router.Dispatch(context.Background(), DispatchRequest{
			Action:           act,
			RequestedTrust:   faberv1beta1.TrustLevelHITL,
			PlaybookVerified: true,
			EarnedTrust:      faberv1beta1.TrustLevelHITL,
			TrustPolicy:      hitlPolicy,
			ReviewPR: &ReviewPRActionRequest{
				PRNumber:           42,
				CommitSHA:          "1111111aaaa",
				Summary:            "Clean.",
				NoFindings:         true,
				FromCommentCommand: true,
			},
		}); err != nil {
			t.Fatalf("Dispatch: %v", err)
		}
		if len(fc.reviews) != 0 || len(fc.statuses) != 1 || fc.statuses[0].Description != "No findings" {
			t.Fatalf("expected status only, got reviews=%+v statuses=%+v", fc.reviews, fc.statuses)
		}
	})

	t.Run("comment overrides automatic PR event default", func(t *testing.T) {
		t.Parallel()
		fc := &recordingReviewForge{}
		router := NewRouter(RouterConfig{Forge: fc, Now: func() time.Time { return now }})
		act := &faberv1beta1.PlaybookAction{
			Name:    "review-pr",
			Kind:    faberv1beta1.ActionKindReviewPR,
			Ceiling: faberv1beta1.TrustLevelHITL,
			ReviewPR: &faberv1beta1.ReviewPRConfig{
				OnNoFindings: faberv1beta1.ReviewPROnNoFindingsComment,
			},
		}
		if _, err := router.Dispatch(context.Background(), DispatchRequest{
			Action:           act,
			RequestedTrust:   faberv1beta1.TrustLevelHITL,
			PlaybookVerified: true,
			EarnedTrust:      faberv1beta1.TrustLevelHITL,
			TrustPolicy:      hitlPolicy,
			ReviewPR: &ReviewPRActionRequest{
				PRNumber:           42,
				CommitSHA:          "2222222bbbb",
				Summary:            "Clean.",
				NoFindings:         true,
				FromCommentCommand: false,
			},
		}); err != nil {
			t.Fatalf("Dispatch: %v", err)
		}
		if len(fc.reviews) != 1 || fc.reviews[0].Event != forge.ReviewEventComment || len(fc.statuses) != 1 {
			t.Fatalf("expected COMMENT review + status, got reviews=%+v statuses=%+v", fc.reviews, fc.statuses)
		}
	})

	t.Run("none posts nothing", func(t *testing.T) {
		t.Parallel()
		fc := &recordingReviewForge{}
		router := NewRouter(RouterConfig{Forge: fc, Now: func() time.Time { return now }})
		act := &faberv1beta1.PlaybookAction{
			Name:    "review-pr",
			Kind:    faberv1beta1.ActionKindReviewPR,
			Ceiling: faberv1beta1.TrustLevelHITL,
			ReviewPR: &faberv1beta1.ReviewPRConfig{
				OnNoFindings: faberv1beta1.ReviewPROnNoFindingsNone,
			},
		}
		if _, err := router.Dispatch(context.Background(), DispatchRequest{
			Action:           act,
			RequestedTrust:   faberv1beta1.TrustLevelHITL,
			PlaybookVerified: true,
			EarnedTrust:      faberv1beta1.TrustLevelHITL,
			TrustPolicy:      hitlPolicy,
			ReviewPR: &ReviewPRActionRequest{
				PRNumber:           42,
				CommitSHA:          "3333333cccc",
				Summary:            "Clean.",
				NoFindings:         true,
				FromCommentCommand: true,
			},
		}); err != nil {
			t.Fatalf("Dispatch: %v", err)
		}
		if len(fc.reviews) != 0 || len(fc.statuses) != 0 || len(fc.comments) != 0 {
			t.Fatalf("expected nothing posted for onNoFindings=none, got reviews=%d statuses=%d comments=%d", len(fc.reviews), len(fc.statuses), len(fc.comments))
		}
	})

	t.Run("approve submits APPROVE when allowed and falls back to COMMENT otherwise", func(t *testing.T) {
		t.Parallel()

		// Allowed: allowApprove=true, riskScore 1 <= maxRisk 1, TrustPolicy Auto, sealed evidence.
		fcAllowed := &recordingReviewForge{}
		rAllowed := NewRouter(RouterConfig{Forge: fcAllowed, Now: func() time.Time { return now }})
		actAllowed := &faberv1beta1.PlaybookAction{
			Name:    "review-pr",
			Kind:    faberv1beta1.ActionKindReviewPR,
			Ceiling: faberv1beta1.TrustLevelAuto,
			ReviewPR: &faberv1beta1.ReviewPRConfig{
				OnNoFindings:           faberv1beta1.ReviewPROnNoFindingsApprove,
				AllowApprove:           boolPtr(true),
				MaxRiskScoreForApprove: int32Ptr(1),
			},
		}
		if _, err := rAllowed.Dispatch(context.Background(), DispatchRequest{
			Action:           actAllowed,
			RequestedTrust:   faberv1beta1.TrustLevelAuto,
			PlaybookVerified: true,
			EarnedTrust:      faberv1beta1.TrustLevelAuto,
			TrustPolicy:      autoPolicy,
			Evidence:         sealedReviewEvidence(now),
			ReviewPR: &ReviewPRActionRequest{
				PRNumber:     42,
				CommitSHA:    "4444444dddd",
				Summary:      "All checks passed.",
				RiskScore:    1,
				RiskScoreSet: true,
				NoFindings:   true,
			},
		}); err != nil {
			t.Fatalf("Dispatch allowed approve: %v", err)
		}
		if len(fcAllowed.reviews) != 1 || fcAllowed.reviews[0].Event != forge.ReviewEventApprove {
			t.Fatalf("expected APPROVE review when allowed, got %+v", fcAllowed.reviews)
		}

		// Fallback 1: allowApprove=false -> COMMENT.
		fcNoAllow := &recordingReviewForge{}
		rNoAllow := NewRouter(RouterConfig{Forge: fcNoAllow, Now: func() time.Time { return now }})
		actNoAllow := actAllowed.DeepCopy()
		actNoAllow.ReviewPR.AllowApprove = boolPtr(false)
		if _, err := rNoAllow.Dispatch(context.Background(), DispatchRequest{
			Action:           actNoAllow,
			RequestedTrust:   faberv1beta1.TrustLevelAuto,
			PlaybookVerified: true,
			EarnedTrust:      faberv1beta1.TrustLevelAuto,
			TrustPolicy:      autoPolicy,
			Evidence:         sealedReviewEvidence(now),
			ReviewPR: &ReviewPRActionRequest{
				PRNumber:     42,
				CommitSHA:    "5555555eeee",
				Summary:      "All checks passed.",
				RiskScore:    0,
				RiskScoreSet: true,
				NoFindings:   true,
			},
		}); err != nil {
			t.Fatalf("Dispatch allowApprove=false: %v", err)
		}
		if len(fcNoAllow.reviews) != 1 || fcNoAllow.reviews[0].Event != forge.ReviewEventComment {
			t.Fatalf("expected fallback to COMMENT when allowApprove=false, got %+v", fcNoAllow.reviews)
		}

		// Fallback 2: riskScore > maxRiskScoreForApprove -> COMMENT.
		fcHighRisk := &recordingReviewForge{}
		rHighRisk := NewRouter(RouterConfig{Forge: fcHighRisk, Now: func() time.Time { return now }})
		if _, err := rHighRisk.Dispatch(context.Background(), DispatchRequest{
			Action:           actAllowed,
			RequestedTrust:   faberv1beta1.TrustLevelAuto,
			PlaybookVerified: true,
			EarnedTrust:      faberv1beta1.TrustLevelAuto,
			TrustPolicy:      autoPolicy,
			Evidence:         sealedReviewEvidence(now),
			ReviewPR: &ReviewPRActionRequest{
				PRNumber:     42,
				CommitSHA:    "6666666ffff",
				Summary:      "Medium risk.",
				RiskScore:    2,
				RiskScoreSet: true,
				NoFindings:   true,
			},
		}); err != nil {
			t.Fatalf("Dispatch high risk: %v", err)
		}
		if len(fcHighRisk.reviews) != 1 || fcHighRisk.reviews[0].Event != forge.ReviewEventComment {
			t.Fatalf("expected fallback to COMMENT when riskScore > maxRiskScoreForApprove, got %+v", fcHighRisk.reviews)
		}

		// Fallback 3: TrustPolicy restricts to HITL -> COMMENT.
		fcHITL := &recordingReviewForge{}
		rHITL := NewRouter(RouterConfig{Forge: fcHITL, Now: func() time.Time { return now }})
		if _, err := rHITL.Dispatch(context.Background(), DispatchRequest{
			Action:           actAllowed,
			RequestedTrust:   faberv1beta1.TrustLevelAuto,
			PlaybookVerified: true,
			EarnedTrust:      faberv1beta1.TrustLevelAuto,
			TrustPolicy:      hitlPolicy,
			Evidence:         sealedReviewEvidence(now),
			ReviewPR: &ReviewPRActionRequest{
				PRNumber:     42,
				CommitSHA:    "77777770000",
				Summary:      "Clean.",
				RiskScore:    0,
				RiskScoreSet: true,
				NoFindings:   true,
			},
		}); err != nil {
			t.Fatalf("Dispatch HITL policy: %v", err)
		}
		if len(fcHITL.reviews) != 1 || fcHITL.reviews[0].Event != forge.ReviewEventComment {
			t.Fatalf("expected fallback to COMMENT when TrustPolicy restricts to HITL, got %+v", fcHITL.reviews)
		}
	})
}

func TestReviewPRSecretScanBlocksStatusOnlyNoFindings(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	fc := &recordingReviewForge{}
	router := NewRouter(RouterConfig{Forge: fc, Now: func() time.Time { return now }})
	secFalse := false

	res, err := router.Dispatch(context.Background(), DispatchRequest{
		Action: &faberv1beta1.PlaybookAction{
			Name:    "review-pr",
			Kind:    faberv1beta1.ActionKindReviewPR,
			Ceiling: faberv1beta1.TrustLevelHITL,
			ReviewPR: &faberv1beta1.ReviewPRConfig{
				OnNoFindings: faberv1beta1.ReviewPROnNoFindingsStatus,
			},
		},
		RequestedTrust:   faberv1beta1.TrustLevelHITL,
		PlaybookVerified: true,
		EarnedTrust:      faberv1beta1.TrustLevelHITL,
		TrustPolicy: &faberv1beta1.TrustPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "default"},
			Spec:       faberv1beta1.TrustPolicySpec{DefaultCeiling: faberv1beta1.TrustLevelHITL},
		},
		Evidence: &faberv1beta1.EvidenceStatus{
			SecretScanPassed: &secFalse,
		},
		ReviewPR: &ReviewPRActionRequest{
			RepoKey:    "github.com/acme/demo",
			PRNumber:   42,
			CommitSHA:  "abc1234deadbeef",
			NoFindings: true,
		},
	})
	if !errors.Is(err, effective.ErrSecretScanFailed) {
		t.Fatalf("expected ErrSecretScanFailed, got %v", err)
	}
	if res.Status.Status != "blocked" {
		t.Fatalf("status = %q, want blocked", res.Status.Status)
	}
	if len(fc.statuses) != 0 || len(fc.reviews) != 0 {
		t.Fatalf("expected no green status or review when secret scan failed, got statuses=%d reviews=%d", len(fc.statuses), len(fc.reviews))
	}
}

func TestReviewPRDedupScopesByRepoAtomicAndPreservesMergeGating(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	autoPolicy := &faberv1beta1.TrustPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "auto"},
		Spec:       faberv1beta1.TrustPolicySpec{DefaultCeiling: faberv1beta1.TrustLevelAuto},
	}

	t.Run("same PR number and SHA across two repos do not suppress each other", func(t *testing.T) {
		t.Parallel()
		tracker := NewReviewAnswerTracker()
		fcA := &recordingReviewForge{}
		fcB := &recordingReviewForge{}
		rA := NewRouter(RouterConfig{Forge: fcA, ReviewAnswers: tracker, Now: func() time.Time { return now }})
		rB := NewRouter(RouterConfig{Forge: fcB, ReviewAnswers: tracker, Now: func() time.Time { return now }})

		act := &faberv1beta1.PlaybookAction{
			Name:     "review-pr",
			Kind:     faberv1beta1.ActionKindReviewPR,
			Ceiling:  faberv1beta1.TrustLevelHITL,
			ReviewPR: &faberv1beta1.ReviewPRConfig{},
		}
		makeReq := func(repoKey string) DispatchRequest {
			return DispatchRequest{
				Action:           act,
				RequestedTrust:   faberv1beta1.TrustLevelHITL,
				PlaybookVerified: true,
				EarnedTrust:      faberv1beta1.TrustLevelHITL,
				TrustPolicy:      autoPolicy,
				ReviewPR: &ReviewPRActionRequest{
					RepoKey:            repoKey,
					PRNumber:           42,
					CommitSHA:          "abcdef1234567890",
					Summary:            "Clean diff.",
					NoFindings:         true,
					FromCommentCommand: true,
				},
			}
		}

		if _, err := rA.Dispatch(context.Background(), makeReq("github.com/acme/repo-a")); err != nil {
			t.Fatalf("Dispatch repo A: %v", err)
		}
		if _, err := rB.Dispatch(context.Background(), makeReq("github.com/acme/repo-b")); err != nil {
			t.Fatalf("Dispatch repo B: %v", err)
		}
		if len(fcA.reviews) != 1 || len(fcB.reviews) != 1 {
			t.Fatalf("expected 1 review per repo, got repoA=%d repoB=%d", len(fcA.reviews), len(fcB.reviews))
		}
	})

	t.Run("concurrent comment dispatch posts once and release allows retry after error", func(t *testing.T) {
		t.Parallel()
		tracker := NewReviewAnswerTracker()
		fc := &recordingReviewForge{}
		router := NewRouter(RouterConfig{Forge: fc, ReviewAnswers: tracker, Now: func() time.Time { return now }})
		act := &faberv1beta1.PlaybookAction{
			Name:     "review-pr",
			Kind:     faberv1beta1.ActionKindReviewPR,
			Ceiling:  faberv1beta1.TrustLevelHITL,
			ReviewPR: &faberv1beta1.ReviewPRConfig{},
		}
		req := DispatchRequest{
			Action:           act,
			RequestedTrust:   faberv1beta1.TrustLevelHITL,
			PlaybookVerified: true,
			EarnedTrust:      faberv1beta1.TrustLevelHITL,
			TrustPolicy:      autoPolicy,
			ReviewPR: &ReviewPRActionRequest{
				RepoKey:            "github.com/acme/demo",
				PRNumber:           42,
				CommitSHA:          "1111222233334444",
				Summary:            "Clean diff.",
				NoFindings:         true,
				FromCommentCommand: true,
			},
		}

		// First attempt fails on forge write and must release its claim.
		fc.reviewErr = errors.New("temporary forge 502")
		if _, err := router.Dispatch(context.Background(), req); err == nil {
			t.Fatalf("expected error on transient forge failure")
		}
		fc.reviewErr = nil

		// Concurrent retries must post exactly once.
		const workers = 8
		start := make(chan struct{})
		var wg sync.WaitGroup
		for range workers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				if _, err := router.Dispatch(context.Background(), req); err != nil {
					t.Errorf("concurrent Dispatch: %v", err)
				}
			}()
		}
		close(start)
		wg.Wait()
		if len(fc.reviews) != 1 {
			t.Fatalf("expected exactly 1 review posted across %d concurrent calls, got %d", workers, len(fc.reviews))
		}
	})

	t.Run("APPROVE and REQUEST_CHANGES reviews are never deduplicated", func(t *testing.T) {
		t.Parallel()
		fc := &recordingReviewForge{}
		router := NewRouter(RouterConfig{Forge: fc, Now: func() time.Time { return now }})
		allowTrue := true
		maxRisk := int32(1)
		act := &faberv1beta1.PlaybookAction{
			Name:    "review-pr",
			Kind:    faberv1beta1.ActionKindReviewPR,
			Ceiling: faberv1beta1.TrustLevelAuto,
			ReviewPR: &faberv1beta1.ReviewPRConfig{
				AllowApprove:           &allowTrue,
				AllowRequestChanges:    &allowTrue,
				MaxRiskScoreForApprove: &maxRisk,
				OnNoFindings:           faberv1beta1.ReviewPROnNoFindingsApprove,
			},
		}

		approveReq := DispatchRequest{
			Action:           act,
			RequestedTrust:   faberv1beta1.TrustLevelAuto,
			PlaybookVerified: true,
			EarnedTrust:      faberv1beta1.TrustLevelAuto,
			TrustPolicy:      autoPolicy,
			Evidence:         sealedReviewEvidence(now),
			ReviewPR: &ReviewPRActionRequest{
				RepoKey:        "github.com/acme/demo",
				PRNumber:       42,
				CommitSHA:      "aaaa1111bbbb2222",
				Summary:        "Looks good.",
				RequestedEvent: forge.ReviewEventApprove,
				RiskScore:      0,
				RiskScoreSet:   true,
			},
		}
		if _, err := router.Dispatch(context.Background(), approveReq); err != nil {
			t.Fatalf("first APPROVE: %v", err)
		}
		if _, err := router.Dispatch(context.Background(), approveReq); err != nil {
			t.Fatalf("second APPROVE: %v", err)
		}

		rcReq := approveReq
		rcReq.ReviewPR = &ReviewPRActionRequest{
			RepoKey:        "github.com/acme/demo",
			PRNumber:       42,
			CommitSHA:      "aaaa1111bbbb2222",
			Summary:        "Blocking issue found.",
			RequestedEvent: forge.ReviewEventRequestChanges,
			RiskScore:      4,
			RiskScoreSet:   true,
		}
		if _, err := router.Dispatch(context.Background(), rcReq); err != nil {
			t.Fatalf("first REQUEST_CHANGES: %v", err)
		}
		if _, err := router.Dispatch(context.Background(), rcReq); err != nil {
			t.Fatalf("second REQUEST_CHANGES: %v", err)
		}

		noFindingsApprove := approveReq
		noFindingsApprove.ReviewPR = &ReviewPRActionRequest{
			RepoKey:      "github.com/acme/demo",
			PRNumber:     42,
			CommitSHA:    "aaaa1111bbbb2222",
			Summary:      "No findings.",
			RiskScore:    0,
			RiskScoreSet: true,
			NoFindings:   true,
		}
		if _, err := router.Dispatch(context.Background(), noFindingsApprove); err != nil {
			t.Fatalf("first no-findings APPROVE: %v", err)
		}
		if _, err := router.Dispatch(context.Background(), noFindingsApprove); err != nil {
			t.Fatalf("second no-findings APPROVE: %v", err)
		}

		if len(fc.reviews) != 6 {
			t.Fatalf("expected all 6 merge-gating reviews to post without deduplication, got %d", len(fc.reviews))
		}
	})
}

func TestReviewPRFailureKillSwitchAndSanitization(t *testing.T) {
	t.Parallel()

	fc := &recordingReviewForge{}
	router := NewRouter(RouterConfig{Forge: fc})

	if _, err := router.PublishReviewPRFailure(context.Background(), ReviewPRFailureRequest{
		RepoKey:            "github.com/acme/demo",
		PRNumber:           42,
		CommitSHA:          "abcdef1234567890",
		Reason:             "context deadline exceeded",
		FromCommentCommand: true,
		KillSwitchActive:   true,
	}); err != nil {
		t.Fatalf("PublishReviewPRFailure with kill switch: %v", err)
	}
	if len(fc.statuses) != 0 || len(fc.comments) != 0 {
		t.Fatalf("expected zero forge writes when kill switch is active, got statuses=%d comments=%d", len(fc.statuses), len(fc.comments))
	}

	// Raw internal error containing secret/URL must be sanitized before publishing.
	if _, err := router.PublishReviewPRFailure(context.Background(), ReviewPRFailureRequest{
		RepoKey:            "github.com/acme/demo",
		PRNumber:           42,
		CommitSHA:          "abcdef1234567890",
		Reason:             "Post https://internal-llm.corp.local/v1/chat: Bearer sk-live-secret-123 failed with 500",
		FromCommentCommand: true,
	}); err != nil {
		t.Fatalf("PublishReviewPRFailure raw error: %v", err)
	}
	if len(fc.statuses) != 1 || strings.Contains(fc.statuses[0].Description, "sk-live-secret") || strings.Contains(fc.statuses[0].Description, "internal-llm") {
		t.Fatalf("expected sanitized status description, got %+v", fc.statuses)
	}
	if len(fc.comments) != 1 || strings.Contains(fc.comments[0].Body, "sk-live-secret") || strings.Contains(fc.comments[0].Body, "internal-llm") {
		t.Fatalf("expected sanitized failure comment, got %+v", fc.comments)
	}
}

type interruptedReviewForge struct {
	*recordingReviewForge
	cancel context.CancelFunc
	posted bool
}

func (f *interruptedReviewForge) CommentOnPR(ctx context.Context, req forge.CommentOnPRRequest) (*forge.CommentResult, error) {
	if f.cancel != nil {
		if f.posted {
			if _, err := f.recordingReviewForge.CommentOnPR(ctx, req); err != nil {
				return nil, err
			}
		}
		f.cancel()
		f.cancel = nil
		return nil, ctx.Err()
	}
	return f.recordingReviewForge.CommentOnPR(ctx, req)
}

func TestReviewPRInterruptedCommentChecksForgeBeforeRetry(t *testing.T) {
	for _, posted := range []bool{false, true} {
		name := "interrupted before write"
		if posted {
			name = "response lost after write"
		}
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			fc := &interruptedReviewForge{recordingReviewForge: &recordingReviewForge{}, cancel: cancel, posted: posted}
			st, err := store.OpenSQLite(ctx, store.SQLiteOptions{Path: filepath.Join(t.TempDir(), "answers.db")})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := st.Close(); err != nil {
					t.Error(err)
				}
			})
			router := NewRouter(RouterConfig{Forge: fc, ReviewAnswers: st})
			req := ReviewPRFailureRequest{RepoKey: "github.com/example/demo", PRNumber: 42, CommitSHA: "abcd1234", FromCommentCommand: true}
			if _, err := router.PublishReviewPRFailure(ctx, req); !errors.Is(err, context.Canceled) {
				t.Fatalf("expected canceled write, got %v", err)
			}
			if _, err := router.PublishReviewPRFailure(context.Background(), req); err != nil {
				t.Fatal(err)
			}
			if len(fc.comments) != 1 {
				t.Fatalf("got %d comments, want exactly one", len(fc.comments))
			}
		})
	}
}

func TestReviewPRRecoversExpiredClaimAfterRestart(t *testing.T) {
	for _, posted := range []bool{false, true} {
		name := "crash before posting"
		if posted {
			name = "crash after posting"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			path := filepath.Join(t.TempDir(), "answers.db")
			st, err := store.OpenSQLite(ctx, store.SQLiteOptions{Path: path})
			if err != nil {
				t.Fatal(err)
			}
			const repo, sha, marker = "github.com/example/demo", "abcd1234", "original-attempt"
			body := renderReviewPRFailureComment(sha, SanitizeReviewFailureReason(""))
			key := reviewAnswerDedupKey(repo, 42, sha, "failure-comment", body, nil)
			past := time.Now().Add(-2 * reviewAnswerLeaseDuration)
			if got, delivered, err := st.ClaimReviewAnswer(ctx, key, marker, past, past.Add(reviewAnswerLeaseDuration)); err != nil || delivered || got != marker {
				t.Fatalf("seed interrupted claim: marker=%q delivered=%v err=%v", got, delivered, err)
			}
			fc := &recordingReviewForge{}
			if posted {
				if _, err := fc.CommentOnPR(ctx, forge.CommentOnPRRequest{PRNumber: 42, Body: forgetypes.AppendReviewAnswerMarker(body, marker)}); err != nil {
					t.Fatal(err)
				}
			}
			if err := st.Close(); err != nil {
				t.Fatal(err)
			}
			reopened, err := store.OpenSQLite(ctx, store.SQLiteOptions{Path: path})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := reopened.Close(); err != nil {
					t.Error(err)
				}
			})
			router := NewRouter(RouterConfig{Forge: fc, ReviewAnswers: reopened})
			req := ReviewPRFailureRequest{RepoKey: repo, PRNumber: 42, CommitSHA: sha, FromCommentCommand: true}
			result, err := router.PublishReviewPRFailure(ctx, req)
			if err != nil || result.CommentSkippedDuplicate != posted || len(fc.comments) != 1 {
				t.Fatalf("recovery: result=%+v comments=%d err=%v", result, len(fc.comments), err)
			}
			if got, delivered, err := reopened.ClaimReviewAnswer(ctx, key, "later-attempt", time.Now(), time.Now().Add(reviewAnswerLeaseDuration)); err != nil || !delivered || got != "" {
				t.Fatalf("expected confirmed delivery: marker=%q delivered=%v err=%v", got, delivered, err)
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
