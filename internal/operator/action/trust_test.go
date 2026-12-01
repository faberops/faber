package action

import (
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/operator/trust"
)

func TestEvaluateTrustDecisionModes(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	autoPolicy := &faberv1beta1.TrustPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "prod-trust"},
		Spec: faberv1beta1.TrustPolicySpec{
			DefaultCeiling: faberv1beta1.TrustLevelAuto,
		},
	}

	// 1. DryRun / Observe captures ObservePlan with zero mutations.
	obsDec := EvaluateTrustDecision(TrustInput{
		Now:              now,
		Requested:        faberv1beta1.TrustLevelAuto,
		PlaybookCeiling:  faberv1beta1.TrustLevelAuto,
		PlaybookVerified: true,
		TrustPolicy:      autoPolicy,
		EarnedLevel:      faberv1beta1.TrustLevelAuto,
		DryRun:           true,
		ActionKind:       faberv1beta1.ActionKindK8sAction,
		K8sOperations:    []faberv1beta1.K8sActionOperation{faberv1beta1.K8sActionOperationRolloutRestart},
		Targets:          []string{"Deployment/apps/api"},
		ProposedSummary:  "Restart wedged API pods",
	})
	if obsDec.Outcome != TrustOutcomeObserve || obsDec.Allowed || obsDec.ObservePlan == nil {
		t.Fatalf("observe decision = %+v, want Observe with ObservePlan", obsDec)
	}

	// 2. AITL requires independent verifier AND blast-radius pass.
	aitlReject := EvaluateTrustDecision(TrustInput{
		Now:               now,
		Requested:         faberv1beta1.TrustLevelAITL,
		PlaybookCeiling:   faberv1beta1.TrustLevelAITL,
		PlaybookVerified:  true,
		TrustPolicy:       autoPolicy,
		EarnedLevel:       faberv1beta1.TrustLevelAITL,
		ActionKind:        faberv1beta1.ActionKindK8sAction,
		K8sOperations:     []faberv1beta1.K8sActionOperation{faberv1beta1.K8sActionOperationRolloutRestart},
		VerifierRan:       true,
		VerifierApproved:  false,
		VerifierReason:    "ambiguous root cause",
		BlastRadiusPassed: true,
	})
	if aitlReject.Outcome != TrustOutcomeBlocked || aitlReject.Allowed {
		t.Fatalf("AITL rejected verifier = %+v, want Blocked", aitlReject)
	}

	aitlApprove := EvaluateTrustDecision(TrustInput{
		Now:               now,
		Requested:         faberv1beta1.TrustLevelAITL,
		PlaybookCeiling:   faberv1beta1.TrustLevelAITL,
		PlaybookVerified:  true,
		TrustPolicy:       autoPolicy,
		EarnedLevel:       faberv1beta1.TrustLevelAITL,
		ActionKind:        faberv1beta1.ActionKindK8sAction,
		K8sOperations:     []faberv1beta1.K8sActionOperation{faberv1beta1.K8sActionOperationRolloutRestart},
		VerifierRan:       true,
		VerifierApproved:  true,
		BlastRadiusPassed: true,
	})
	if aitlApprove.Outcome != TrustOutcomeExecute || !aitlApprove.Allowed {
		t.Fatalf("AITL approved = %+v, want Execute", aitlApprove)
	}

	// 3. Destructive K8s ops (delete-pod, cordon) are capped below Auto by refusal list.
	for _, op := range []faberv1beta1.K8sActionOperation{
		faberv1beta1.K8sActionOperationDeletePod,
		faberv1beta1.K8sActionOperationCordon,
	} {
		dec := EvaluateTrustDecision(TrustInput{
			Now:               now,
			Requested:         faberv1beta1.TrustLevelAuto,
			PlaybookCeiling:   faberv1beta1.TrustLevelAuto,
			PlaybookVerified:  true,
			TrustPolicy:       autoPolicy,
			EarnedLevel:       faberv1beta1.TrustLevelAuto,
			ActionKind:        faberv1beta1.ActionKindK8sAction,
			K8sOperations:     []faberv1beta1.K8sActionOperation{op},
			BlastRadiusPassed: true,
		})
		if dec.Formula.Effective != faberv1beta1.TrustLevelAITL || dec.Outcome != TrustOutcomeBlocked {
			t.Fatalf("Auto + %s = %+v, want capped to AITL and blocked without verifier", op, dec)
		}
	}

	// 4. Active ChangeFreeze caps Auto strictly to Observe.
	freezePolicy := &faberv1beta1.TrustPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "freeze-policy"},
		Spec: faberv1beta1.TrustPolicySpec{
			DefaultCeiling: faberv1beta1.TrustLevelAuto,
			ChangeFreeze: []faberv1beta1.ChangeFreezeWindow{
				{
					Name:       "friday-night",
					DaysOfWeek: []string{"Fri"},
					StartHour:  22,
					EndHour:    6,
					Timezone:   "UTC",
				},
			},
		},
	}
	friNight := time.Date(2026, 11, 27, 23, 0, 0, 0, time.UTC)
	freezeDec := EvaluateTrustDecision(TrustInput{
		Now:               friNight,
		Requested:         faberv1beta1.TrustLevelAuto,
		PlaybookCeiling:   faberv1beta1.TrustLevelAuto,
		PlaybookVerified:  true,
		TrustPolicy:       freezePolicy,
		EarnedLevel:       faberv1beta1.TrustLevelAuto,
		ActionKind:        faberv1beta1.ActionKindOpenPR,
		BlastRadiusPassed: true,
	})
	if freezeDec.Outcome != TrustOutcomeObserve || !freezeDec.Formula.FreezeActive || freezeDec.Formula.FreezeWindow != "friday-night" {
		t.Fatalf("freeze decision = %+v, want Observe with FreezeActive=true", freezeDec)
	}
}

func TestTrustPromotionAndDemotionOnAutomationStatus(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	auto := &faberv1beta1.Automation{
		ObjectMeta: metav1.ObjectMeta{Name: "oom-rightsizer", Namespace: "faber"},
	}

	// 1. Evidence-gated promotion requires TrustPolicy criteria (e.g. minVerified=10, not streak of 5).
	fiveOutcomes := make([]trust.VerificationOutcome, 5)
	for i := range fiveOutcomes {
		fiveOutcomes[i] = trust.VerificationOutcome{
			State:     faberv1beta1.VerificationStateVerified,
			CheckedAt: now.Add(-time.Duration(i+1) * time.Hour),
		}
	}
	res5, _ := ApplyPromotionToAutomation(auto, "open-pr", faberv1beta1.TrustLevelAuto, &faberv1beta1.PromotionCriteria{
		MinVerified: 10,
		AutoPromote: true,
	}, fiveOutcomes, faberv1beta1.TrustLevelHITL, now)
	if res5.Eligible || EarnedTrustForAction(auto, "open-pr") != faberv1beta1.TrustLevelHITL {
		t.Fatalf("5 verified outcomes must not promote when minVerified=10: res=%+v earned=%s", res5, EarnedTrustForAction(auto, "open-pr"))
	}

	// 2. 10 verified outcomes with AutoPromote promotes HITL -> AITL.
	tenOutcomes := make([]trust.VerificationOutcome, 10)
	for i := range tenOutcomes {
		tenOutcomes[i] = trust.VerificationOutcome{
			State:     faberv1beta1.VerificationStateVerified,
			CheckedAt: now.Add(-time.Duration(i+1) * time.Hour),
		}
	}
	res10, changed := ApplyPromotionToAutomation(auto, "open-pr", faberv1beta1.TrustLevelAuto, &faberv1beta1.PromotionCriteria{
		MinVerified: 10,
		AutoPromote: true,
	}, tenOutcomes, faberv1beta1.TrustLevelAITL, now)
	if !res10.Eligible || !changed || EarnedTrustForAction(auto, "open-pr") != faberv1beta1.TrustLevelAITL {
		t.Fatalf("expected promotion to AITL, got res=%+v changed=%v earned=%s", res10, changed, EarnedTrustForAction(auto, "open-pr"))
	}

	// 3. Post-check failure immediately demotes Automation.status.trust[] back to HITL.
	demotePC, changedPC := ApplyDemotionToAutomation(
		auto,
		"open-pr",
		trust.DemotionTriggerPostCheckFailure,
		nil, // default demotion policy enables postCheck + revert -> HITL
		"deployment readiness probe regressed",
		now.Add(5*time.Minute),
	)
	if !demotePC.Demoted || !changedPC || EarnedTrustForAction(auto, "open-pr") != faberv1beta1.TrustLevelHITL {
		t.Fatalf("expected immediate demotion on postCheck failure, got res=%+v changed=%v status=%+v", demotePC, changedPC, auto.Status.Trust)
	}

	// 4. Promote again to Auto and verify PR revert immediately demotes to HITL.
	auto.Status.Trust[0].Earned = faberv1beta1.TrustLevelAuto
	auto.Status.Trust[0].Effective = faberv1beta1.TrustLevelAuto
	demoteRev, changedRev := ApplyDemotionToAutomation(
		auto,
		"open-pr",
		trust.DemotionTriggerRevert,
		nil,
		"PR #88 reverted",
		now.Add(10*time.Minute),
	)
	if !demoteRev.Demoted || !changedRev || EarnedTrustForAction(auto, "open-pr") != faberv1beta1.TrustLevelHITL {
		t.Fatalf("expected immediate demotion on PR revert, got res=%+v changed=%v status=%+v", demoteRev, changedRev, auto.Status.Trust)
	}
	if auto.Status.Trust[0].Effective != faberv1beta1.TrustLevelHITL || auto.Status.Trust[0].RevertedCount != 2 {
		t.Fatalf("expected effective capped to HITL and revertedCount incremented, got %+v", auto.Status.Trust[0])
	}
}
