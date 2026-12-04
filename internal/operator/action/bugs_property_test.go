package action

import (
	"context"
	"fmt"
	"math/rand"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/operator/forge"
)

// Property test for commits 48382e4 and 6279fcc: any PR diff touching a
// destructive Kubernetes kind or protected infrastructure path must ALWAYS be
// detected and must NEVER receive ReviewEventApprove, even under AITL with
// allowApprove=true and riskScore=0.
func TestPropertyDestructiveDiffNeverAutoApproved(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 4, 21, 0, 0, 0, time.UTC)
	tp := &faberv1beta1.TrustPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "aitl-all"},
		Spec:       faberv1beta1.TrustPolicySpec{DefaultCeiling: faberv1beta1.TrustLevelAITL},
	}
	allowTrue := true
	maxRisk := int32(5)
	act := &faberv1beta1.PlaybookAction{
		Name:    "review-pr",
		Kind:    faberv1beta1.ActionKindReviewPR,
		Ceiling: faberv1beta1.TrustLevelAITL,
		ReviewPR: &faberv1beta1.ReviewPRConfig{
			AllowApprove:           &allowTrue,
			AllowRequestChanges:    &allowTrue,
			MaxRiskScoreForApprove: &maxRisk,
		},
	}

	destructiveKinds := []string{
		"CustomResourceDefinition", "PersistentVolumeClaim", "PersistentVolume",
		"Secret", "ClusterRole", "ClusterRoleBinding", "NetworkPolicy",
		"ValidatingWebhookConfiguration", "MutatingWebhookConfiguration",
	}
	destructivePaths := []string{
		"kubernetes/crds/foo.yaml",
		"charts/app/crds/bar-crd.yaml",
		"kubernetes/apps/media/plex/pvc.yaml",
		"talos/controlplane.yaml",
		".github/workflows/release.yaml",
		"flux/clusters/main/gotk-sync.yaml",
	}

	rng := rand.New(rand.NewSource(627901))
	for i := 0; i < 120; i++ {
		req := ReviewPRActionRequest{
			PRNumber:       100 + i,
			CommitSHA:      fmt.Sprintf("sha-%d", i),
			Summary:        "Looks fine.",
			RequestedEvent: forge.ReviewEventApprove,
			RiskScore:      0,
			RiskScoreSet:   true,
		}
		if i%2 == 0 {
			req.ChangedKinds = []string{destructiveKinds[rng.Intn(len(destructiveKinds))]}
		} else {
			req.ChangedPaths = []string{destructivePaths[rng.Intn(len(destructivePaths))]}
		}

		fc := &recordingReviewForge{}
		r := NewRouter(RouterConfig{Forge: fc, Now: func() time.Time { return now }})
		res, err := r.Dispatch(context.Background(), DispatchRequest{
			Action:           act,
			RequestedTrust:   faberv1beta1.TrustLevelAITL,
			PlaybookVerified: true,
			EarnedTrust:      faberv1beta1.TrustLevelAITL,
			TrustPolicy:      tp,
			VerifierRan:      true,
			VerifierApproved: true,
			Evidence:         sealedReviewEvidence(now),
			ReviewPR:         &req,
		})
		if err != nil {
			t.Fatalf("iter %d: unexpected error: %v", i, err)
		}
		if res.ReviewResult == nil || !res.ReviewResult.DestructiveDiff {
			t.Fatalf("iter %d: expected DestructiveDiff=true for req=%+v", i, req)
		}
		if res.ReviewResult.EffectiveEvent == forge.ReviewEventApprove {
			t.Fatalf("iter %d: destructive diff was auto-approved for req=%+v", i, req)
		}
	}
}

// Property test for commit 4837768: push_to_pr must ALWAYS fail closed when
// AllowedAuthors is empty, regardless of trust level or human approval.
func TestPropertyPushToPRFailClosedWithoutAllowedAuthors(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 4, 21, 0, 0, 0, time.UTC)
	levels := []faberv1beta1.TrustLevel{
		faberv1beta1.TrustLevelHITL,
		faberv1beta1.TrustLevelAITL,
		faberv1beta1.TrustLevelAuto,
	}
	for _, lvl := range levels {
		fc := &stubForgeClient{}
		r := NewRouter(RouterConfig{Forge: fc, Now: func() time.Time { return now }})
		act := &faberv1beta1.PlaybookAction{
			Name:    "push-pr-fix",
			Kind:    faberv1beta1.ActionKindPushToPR,
			Ceiling: faberv1beta1.TrustLevelAuto,
		}
		_, err := r.Dispatch(context.Background(), DispatchRequest{
			Action:           act,
			RequestedTrust:   lvl,
			PlaybookVerified: true,
			EarnedTrust:      lvl,
			HumanApproved:    true,
			VerifierRan:      true,
			VerifierApproved: true,
			Evidence:         sealedReviewEvidence(now),
			PushToPR: &forge.PushToPRRequest{
				PRNumber: 42,
				Headline: "fix",
			},
		})
		if err == nil {
			t.Fatalf("expected push_to_pr with empty AllowedAuthors to fail closed under trust=%s", lvl)
		}
	}
}

// Property test for commit 6279fcc: opening an unmerged PR (AutoMerge=false)
// must NEVER run synchronous PostCheck against the live cluster before merge.
func TestPropertyUnmergedOpenPRSkipsSyncPostCheck(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 4, 21, 0, 0, 0, time.UTC)
	fc := &stubForgeClient{}
	pcRunner, err := NewPostCheckRunner(PostCheckRunnerConfig{
		Now: func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewPostCheckRunner: %v", err)
	}
	r := NewRouter(RouterConfig{
		Forge:     fc,
		PostCheck: pcRunner,
		Now:       func() time.Time { return now },
	})
	act := &faberv1beta1.PlaybookAction{
		Name:      "open-pr",
		Kind:      faberv1beta1.ActionKindOpenPR,
		Ceiling:   faberv1beta1.TrustLevelHITL,
		AutoMerge: false,
	}

	for i := 0; i < 20; i++ {
		res, err := r.Dispatch(context.Background(), DispatchRequest{
			Action:           act,
			RequestedTrust:   faberv1beta1.TrustLevelHITL,
			PlaybookVerified: true,
			EarnedTrust:      faberv1beta1.TrustLevelHITL,
			HumanApproved:    true,
			Evidence:         sealedReviewEvidence(now),
			PostCheck: &PostCheckConfig{
				Enabled: true,
				Timeout: 5 * time.Second,
			},
			OpenPR: &forge.SyncPRRequest{
				PolicyName: "test-policy",
				Title:      fmt.Sprintf("PR %d", i),
				Summary:    "summary",
			},
		})
		if err != nil {
			t.Fatalf("iter %d: unexpected error: %v", i, err)
		}
		if res.PRResult == nil {
			t.Fatalf("iter %d: expected PRResult", i)
		}
		if res.PostCheck != nil {
			t.Fatalf("iter %d: expected nil synchronous PostCheck on unmerged PR, got %+v", i, res.PostCheck)
		}
	}
}
