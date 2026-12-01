package action

import (
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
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
