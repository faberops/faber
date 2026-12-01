package trust

import (
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
)

func boolPtr(v bool) *bool { return &v }

func TestEvaluateCanonicalFormula(t *testing.T) {
	t.Parallel()

	tuesdayNoonUTC := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	saturdayNoonUTC := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	saturdayTwoAMUTC := time.Date(2026, 12, 5, 2, 0, 0, 0, time.UTC)

	permissivePolicy := &faberv1beta1.TrustPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "allow-auto", Namespace: "faber"},
		Spec: faberv1beta1.TrustPolicySpec{
			DefaultCeiling: faberv1beta1.TrustLevelAuto,
		},
	}

	aitlPolicy := &faberv1beta1.TrustPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "prod-guard", Namespace: "faber"},
		Spec: faberv1beta1.TrustPolicySpec{
			DefaultCeiling: faberv1beta1.TrustLevelAuto,
			ActionCeilings: []faberv1beta1.ActionCeilingRule{
				{ActionKind: faberv1beta1.ActionKindOpenPR, Ceiling: faberv1beta1.TrustLevelAITL},
				{ActionKind: faberv1beta1.ActionKindK8sAction, Ceiling: faberv1beta1.TrustLevelHITL, Workloads: []string{"payments-api"}},
			},
			ProtectedWorkloads: []faberv1beta1.ProtectedWorkloadSelector{
				{
					Name:          "gpu-pods",
					Namespaces:    []string{"ai"},
					WorkloadNames: []string{"bge-embedding"},
					Ceiling:       faberv1beta1.TrustLevelObserve,
				},
			},
		},
	}

	freezePolicy := &faberv1beta1.TrustPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "weekend-freeze", Namespace: "faber"},
		Spec: faberv1beta1.TrustPolicySpec{
			DefaultCeiling: faberv1beta1.TrustLevelAuto,
			ChangeFreeze: []faberv1beta1.ChangeFreezeWindow{
				{
					Name:       "friday-overnight",
					DaysOfWeek: []string{"Fri"},
					StartHour:  22,
					EndHour:    6,
					Timezone:   "UTC",
				},
				{
					Name:       "saturday-day",
					DaysOfWeek: []string{"Sat"},
					StartHour:  10,
					EndHour:    18,
					Timezone:   "UTC",
				},
			},
		},
	}

	invalidTZPolicy := &faberv1beta1.TrustPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "bad-tz", Namespace: "faber"},
		Spec: faberv1beta1.TrustPolicySpec{
			DefaultCeiling: faberv1beta1.TrustLevelAuto,
			ChangeFreeze: []faberv1beta1.ChangeFreezeWindow{
				{Name: "broken", StartHour: 0, EndHour: 23, Timezone: "Mars/Olympus"},
			},
		},
	}

	killSwitchPolicy := &faberv1beta1.TrustPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "emergency", Namespace: "faber"},
		Spec: faberv1beta1.TrustPolicySpec{
			DefaultCeiling: faberv1beta1.TrustLevelAuto,
			KillSwitch:     true,
		},
	}

	budgetPolicy := &faberv1beta1.TrustPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "budgeted", Namespace: "faber"},
		Spec: faberv1beta1.TrustPolicySpec{
			DefaultCeiling: faberv1beta1.TrustLevelAuto,
			Budgets: &faberv1beta1.ActionBudgetConfig{
				MaxActionsPerHour: 3,
				MaxActionsPerDay:  10,
				MaxCostUSDPerDay:  "5.00",
			},
		},
	}

	cases := []struct {
		name           string
		in             Input
		wantEffective  faberv1beta1.TrustLevel
		wantBlockedBy  string
		wantFreeze     bool
		wantKillSwitch bool
		wantBudget     bool
	}{
		{
			name: "no TrustPolicy defaults ceiling to HITL even when all else Auto",
			in: Input{
				Now:              tuesdayNoonUTC,
				Requested:        faberv1beta1.TrustLevelAuto,
				PlaybookCeiling:  faberv1beta1.TrustLevelAuto,
				PlaybookVerified: true,
				EarnedLevel:      faberv1beta1.TrustLevelAuto,
			},
			wantEffective: faberv1beta1.TrustLevelHITL,
			wantBlockedBy: BlockedByDefaultTrustPolicy,
		},
		{
			name: "day 1 Observe works without TrustPolicy or earned trust",
			in: Input{
				Now:              tuesdayNoonUTC,
				Requested:        faberv1beta1.TrustLevelObserve,
				PlaybookCeiling:  faberv1beta1.TrustLevelAuto,
				PlaybookVerified: false,
			},
			wantEffective: faberv1beta1.TrustLevelObserve,
			wantBlockedBy: BlockedByNone,
		},
		{
			name: "unverified playbook caps AITL/Auto down to HITL",
			in: Input{
				Now:              tuesdayNoonUTC,
				Requested:        faberv1beta1.TrustLevelAuto,
				PlaybookCeiling:  faberv1beta1.TrustLevelAuto,
				PlaybookVerified: false,
				TrustPolicy:      permissivePolicy,
				EarnedLevel:      faberv1beta1.TrustLevelAuto,
			},
			wantEffective: faberv1beta1.TrustLevelHITL,
			wantBlockedBy: BlockedByUnverifiedPlaybook,
		},
		{
			name: "verified playbook ceiling limits higher requested Auto",
			in: Input{
				Now:              tuesdayNoonUTC,
				Requested:        faberv1beta1.TrustLevelAuto,
				PlaybookCeiling:  faberv1beta1.TrustLevelAITL,
				PlaybookVerified: true,
				TrustPolicy:      permissivePolicy,
				EarnedLevel:      faberv1beta1.TrustLevelAuto,
			},
			wantEffective: faberv1beta1.TrustLevelAITL,
			wantBlockedBy: BlockedByPlaybookCeiling,
		},
		{
			name: "earned level limits Auto when only HITL earned",
			in: Input{
				Now:              tuesdayNoonUTC,
				Requested:        faberv1beta1.TrustLevelAuto,
				PlaybookCeiling:  faberv1beta1.TrustLevelAuto,
				PlaybookVerified: true,
				TrustPolicy:      permissivePolicy,
				EarnedLevel:      faberv1beta1.TrustLevelHITL,
			},
			wantEffective: faberv1beta1.TrustLevelHITL,
			wantBlockedBy: BlockedByEarnedLevel,
		},
		{
			name: "empty earned level defaults to HITL and caps AITL",
			in: Input{
				Now:              tuesdayNoonUTC,
				Requested:        faberv1beta1.TrustLevelAITL,
				PlaybookCeiling:  faberv1beta1.TrustLevelAuto,
				PlaybookVerified: true,
				TrustPolicy:      permissivePolicy,
			},
			wantEffective: faberv1beta1.TrustLevelHITL,
			wantBlockedBy: BlockedByEarnedLevel,
		},
		{
			name: "all inputs Auto grants Auto",
			in: Input{
				Now:              tuesdayNoonUTC,
				Requested:        faberv1beta1.TrustLevelAuto,
				PlaybookCeiling:  faberv1beta1.TrustLevelAuto,
				PlaybookVerified: true,
				TrustPolicy:      permissivePolicy,
				EarnedLevel:      faberv1beta1.TrustLevelAuto,
			},
			wantEffective: faberv1beta1.TrustLevelAuto,
			wantBlockedBy: BlockedByNone,
		},
		{
			name: "TrustPolicy actionCeiling caps open_pr to AITL",
			in: Input{
				Now:              tuesdayNoonUTC,
				Requested:        faberv1beta1.TrustLevelAuto,
				PlaybookCeiling:  faberv1beta1.TrustLevelAuto,
				PlaybookVerified: true,
				ActionKind:       faberv1beta1.ActionKindOpenPR,
				TrustPolicy:      aitlPolicy,
				EarnedLevel:      faberv1beta1.TrustLevelAuto,
			},
			wantEffective: faberv1beta1.TrustLevelAITL,
			wantBlockedBy: BlockedByTrustPolicyCeiling,
		},
		{
			name: "TrustPolicy workload-scoped actionCeiling caps payments-api k8s_action to HITL",
			in: Input{
				Now:              tuesdayNoonUTC,
				Requested:        faberv1beta1.TrustLevelAuto,
				PlaybookCeiling:  faberv1beta1.TrustLevelAuto,
				PlaybookVerified: true,
				ActionKind:       faberv1beta1.ActionKindK8sAction,
				Workload:         "payments-api",
				TrustPolicy:      aitlPolicy,
				EarnedLevel:      faberv1beta1.TrustLevelAuto,
			},
			wantEffective: faberv1beta1.TrustLevelHITL,
			wantBlockedBy: BlockedByTrustPolicyCeiling,
		},
		{
			name: "protected workload caps bge-embedding in ai namespace to Observe",
			in: Input{
				Now:               tuesdayNoonUTC,
				Requested:         faberv1beta1.TrustLevelAuto,
				PlaybookCeiling:   faberv1beta1.TrustLevelAuto,
				PlaybookVerified:  true,
				ActionKind:        faberv1beta1.ActionKindOpenPR,
				Workload:          "bge-embedding",
				WorkloadNamespace: "ai",
				TrustPolicy:       aitlPolicy,
				EarnedLevel:       faberv1beta1.TrustLevelAuto,
			},
			wantEffective: faberv1beta1.TrustLevelObserve,
			wantBlockedBy: BlockedByProtectedWorkload,
		},
		{
			name: "controller refusal list caps Secret target to HITL",
			in: Input{
				Now:              tuesdayNoonUTC,
				Requested:        faberv1beta1.TrustLevelAuto,
				PlaybookCeiling:  faberv1beta1.TrustLevelAuto,
				PlaybookVerified: true,
				TargetKinds:      []string{"Secret"},
				TrustPolicy:      permissivePolicy,
				EarnedLevel:      faberv1beta1.TrustLevelAuto,
			},
			wantEffective: faberv1beta1.TrustLevelHITL,
			wantBlockedBy: BlockedByRefusalList,
		},
		{
			name: "controller refusal list caps NodePool to Observe",
			in: Input{
				Now:              tuesdayNoonUTC,
				Requested:        faberv1beta1.TrustLevelAuto,
				PlaybookCeiling:  faberv1beta1.TrustLevelAuto,
				PlaybookVerified: true,
				TargetKinds:      []string{"NodePool"},
				TrustPolicy:      permissivePolicy,
				EarnedLevel:      faberv1beta1.TrustLevelAuto,
			},
			wantEffective: faberv1beta1.TrustLevelObserve,
			wantBlockedBy: BlockedByRefusalList,
		},
		{
			name: "controller refusal list forbids Auto for delete-pod",
			in: Input{
				Now:              tuesdayNoonUTC,
				Requested:        faberv1beta1.TrustLevelAuto,
				PlaybookCeiling:  faberv1beta1.TrustLevelAuto,
				PlaybookVerified: true,
				ActionKind:       faberv1beta1.ActionKindK8sAction,
				K8sOperations:    []faberv1beta1.K8sActionOperation{faberv1beta1.K8sActionOperationDeletePod},
				TrustPolicy:      permissivePolicy,
				EarnedLevel:      faberv1beta1.TrustLevelAuto,
			},
			wantEffective: faberv1beta1.TrustLevelAITL,
			wantBlockedBy: BlockedByRefusalList,
		},
		{
			name: "active same-day changeFreeze caps Auto to Observe",
			in: Input{
				Now:              saturdayNoonUTC,
				Requested:        faberv1beta1.TrustLevelAuto,
				PlaybookCeiling:  faberv1beta1.TrustLevelAuto,
				PlaybookVerified: true,
				TrustPolicy:      freezePolicy,
				EarnedLevel:      faberv1beta1.TrustLevelAuto,
			},
			wantEffective: faberv1beta1.TrustLevelObserve,
			wantBlockedBy: BlockedByChangeFreeze,
			wantFreeze:    true,
		},
		{
			name: "active overnight changeFreeze (Fri 22:00 to Sat 06:00) caps at Sat 02:00",
			in: Input{
				Now:              saturdayTwoAMUTC,
				Requested:        faberv1beta1.TrustLevelAuto,
				PlaybookCeiling:  faberv1beta1.TrustLevelAuto,
				PlaybookVerified: true,
				TrustPolicy:      freezePolicy,
				EarnedLevel:      faberv1beta1.TrustLevelAuto,
			},
			wantEffective: faberv1beta1.TrustLevelObserve,
			wantBlockedBy: BlockedByChangeFreeze,
			wantFreeze:    true,
		},
		{
			name: "inactive changeFreeze allows Auto on Tuesday",
			in: Input{
				Now:              tuesdayNoonUTC,
				Requested:        faberv1beta1.TrustLevelAuto,
				PlaybookCeiling:  faberv1beta1.TrustLevelAuto,
				PlaybookVerified: true,
				TrustPolicy:      freezePolicy,
				EarnedLevel:      faberv1beta1.TrustLevelAuto,
			},
			wantEffective: faberv1beta1.TrustLevelAuto,
			wantBlockedBy: BlockedByNone,
			wantFreeze:    false,
		},
		{
			name: "invalid changeFreeze timezone fails closed to Observe",
			in: Input{
				Now:              tuesdayNoonUTC,
				Requested:        faberv1beta1.TrustLevelAuto,
				PlaybookCeiling:  faberv1beta1.TrustLevelAuto,
				PlaybookVerified: true,
				TrustPolicy:      invalidTZPolicy,
				EarnedLevel:      faberv1beta1.TrustLevelAuto,
			},
			wantEffective: faberv1beta1.TrustLevelObserve,
			wantBlockedBy: BlockedByChangeFreeze,
			wantFreeze:    true,
		},
		{
			name: "TrustPolicy killSwitch caps to Observe",
			in: Input{
				Now:              tuesdayNoonUTC,
				Requested:        faberv1beta1.TrustLevelAuto,
				PlaybookCeiling:  faberv1beta1.TrustLevelAuto,
				PlaybookVerified: true,
				TrustPolicy:      killSwitchPolicy,
				EarnedLevel:      faberv1beta1.TrustLevelAuto,
			},
			wantEffective:  faberv1beta1.TrustLevelObserve,
			wantBlockedBy:  BlockedByKillSwitch,
			wantKillSwitch: true,
		},
		{
			name: "global killSwitch overrides freeze and caps to Observe",
			in: Input{
				Now:              saturdayNoonUTC,
				Requested:        faberv1beta1.TrustLevelAuto,
				PlaybookCeiling:  faberv1beta1.TrustLevelAuto,
				PlaybookVerified: true,
				TrustPolicy:      freezePolicy,
				EarnedLevel:      faberv1beta1.TrustLevelAuto,
				GlobalKillSwitch: true,
			},
			wantEffective:  faberv1beta1.TrustLevelObserve,
			wantBlockedBy:  BlockedByKillSwitch,
			wantFreeze:     true,
			wantKillSwitch: true,
		},
		{
			name: "hourly action budget exhausted caps to Observe",
			in: Input{
				Now:               tuesdayNoonUTC,
				Requested:         faberv1beta1.TrustLevelAuto,
				PlaybookCeiling:   faberv1beta1.TrustLevelAuto,
				PlaybookVerified:  true,
				TrustPolicy:       budgetPolicy,
				EarnedLevel:       faberv1beta1.TrustLevelAuto,
				ActionsInLastHour: 3,
			},
			wantEffective: faberv1beta1.TrustLevelObserve,
			wantBlockedBy: BlockedByBudgetExceeded,
			wantBudget:    true,
		},
		{
			name: "daily cost budget exhausted caps to Observe",
			in: Input{
				Now:              tuesdayNoonUTC,
				Requested:        faberv1beta1.TrustLevelAuto,
				PlaybookCeiling:  faberv1beta1.TrustLevelAuto,
				PlaybookVerified: true,
				TrustPolicy:      budgetPolicy,
				EarnedLevel:      faberv1beta1.TrustLevelAuto,
				CostUSDLastDay:   5.01,
			},
			wantEffective: faberv1beta1.TrustLevelObserve,
			wantBlockedBy: BlockedByBudgetExceeded,
			wantBudget:    true,
		},
		{
			name: "within budget allows Auto",
			in: Input{
				Now:               tuesdayNoonUTC,
				Requested:         faberv1beta1.TrustLevelAuto,
				PlaybookCeiling:   faberv1beta1.TrustLevelAuto,
				PlaybookVerified:  true,
				TrustPolicy:       budgetPolicy,
				EarnedLevel:       faberv1beta1.TrustLevelAuto,
				ActionsInLastHour: 2,
				ActionsInLastDay:  9,
				CostUSDLastDay:    4.99,
			},
			wantEffective: faberv1beta1.TrustLevelAuto,
			wantBlockedBy: BlockedByNone,
			wantBudget:    false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := Evaluate(tc.in)
			if got.Effective != tc.wantEffective {
				t.Fatalf("Effective = %q (reason: %s), want %q", got.Effective, got.Reason, tc.wantEffective)
			}
			if got.BlockedBy != tc.wantBlockedBy {
				t.Fatalf("BlockedBy = %q (reason: %s), want %q", got.BlockedBy, got.Reason, tc.wantBlockedBy)
			}
			if got.FreezeActive != tc.wantFreeze {
				t.Fatalf("FreezeActive = %v, want %v", got.FreezeActive, tc.wantFreeze)
			}
			if got.KillSwitchActive != tc.wantKillSwitch {
				t.Fatalf("KillSwitchActive = %v, want %v", got.KillSwitchActive, tc.wantKillSwitch)
			}
			if got.BudgetExceeded != tc.wantBudget {
				t.Fatalf("BudgetExceeded = %v, want %v", got.BudgetExceeded, tc.wantBudget)
			}
			if strings.TrimSpace(got.Reason) == "" {
				t.Fatal("Reason must never be empty")
			}
		})
	}
}

func makeOutcomes(now time.Time, verified, reverted, failed, pending, skipped int, ageDays int) []VerificationOutcome {
	ts := now.AddDate(0, 0, -ageDays)
	out := make([]VerificationOutcome, 0, verified+reverted+failed+pending+skipped)
	for range verified {
		out = append(out, VerificationOutcome{State: faberv1beta1.VerificationStateVerified, CheckedAt: ts})
	}
	for range reverted {
		out = append(out, VerificationOutcome{State: faberv1beta1.VerificationStateReverted, CheckedAt: ts})
	}
	for range failed {
		out = append(out, VerificationOutcome{State: faberv1beta1.VerificationStateFailed, CheckedAt: ts})
	}
	for range pending {
		out = append(out, VerificationOutcome{State: faberv1beta1.VerificationStatePending, CheckedAt: ts})
	}
	for range skipped {
		out = append(out, VerificationOutcome{State: faberv1beta1.VerificationStateSkipped, CheckedAt: ts})
	}
	return out
}

func TestEvaluatePromotionEvidenceGated(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

	cases := []struct {
		name            string
		in              PromotionInput
		wantEligible    bool
		wantAutoPromote bool
		wantPromoted    faberv1beta1.TrustLevel
		wantVerified    int32
		wantReverted    int32
	}{
		{
			name: "5 verified is NOT enough under default 10 minVerified (no hardcoded streak of 5)",
			in: PromotionInput{
				Now:           now,
				CurrentEarned: faberv1beta1.TrustLevelHITL,
				Outcomes:      makeOutcomes(now, 5, 0, 0, 0, 0, 1),
			},
			wantEligible:    false,
			wantAutoPromote: false,
			wantPromoted:    faberv1beta1.TrustLevelHITL,
			wantVerified:    5,
		},
		{
			name: "10 verified meets default criteria and requires human approval by default",
			in: PromotionInput{
				Now:           now,
				CurrentEarned: faberv1beta1.TrustLevelHITL,
				Outcomes:      makeOutcomes(now, 10, 0, 0, 3, 2, 2),
			},
			wantEligible:    true,
			wantAutoPromote: false,
			wantPromoted:    faberv1beta1.TrustLevelHITL,
			wantVerified:    10,
		},
		{
			name: "autoPromote enabled promotes HITL to AITL when criteria met",
			in: PromotionInput{
				Now:           now,
				CurrentEarned: faberv1beta1.TrustLevelHITL,
				Criteria: &faberv1beta1.PromotionCriteria{
					MinVerified:  8,
					MaxReverted:  0,
					MinPrecision: "0.95",
					WindowDays:   30,
					AutoPromote:  true,
				},
				Outcomes: makeOutcomes(now, 8, 0, 0, 0, 0, 3),
			},
			wantEligible:    true,
			wantAutoPromote: true,
			wantPromoted:    faberv1beta1.TrustLevelAITL,
			wantVerified:    8,
		},
		{
			name: "reverted outcome blocks promotion when maxReverted is 0",
			in: PromotionInput{
				Now:           now,
				CurrentEarned: faberv1beta1.TrustLevelHITL,
				Criteria: &faberv1beta1.PromotionCriteria{
					MinVerified:  10,
					MaxReverted:  0,
					MinPrecision: "0.90",
					WindowDays:   30,
					AutoPromote:  true,
				},
				Outcomes: makeOutcomes(now, 19, 1, 0, 0, 0, 1),
			},
			wantEligible:    false,
			wantAutoPromote: false,
			wantPromoted:    faberv1beta1.TrustLevelHITL,
			wantVerified:    19,
			wantReverted:    1,
		},
		{
			name: "precision threshold blocks promotion even when maxReverted allows 1",
			in: PromotionInput{
				Now:           now,
				CurrentEarned: faberv1beta1.TrustLevelAITL,
				Criteria: &faberv1beta1.PromotionCriteria{
					MinVerified:  10,
					MaxReverted:  2,
					MinPrecision: "0.95",
					WindowDays:   30,
					AutoPromote:  true,
				},
				Outcomes: makeOutcomes(now, 10, 1, 0, 0, 0, 1), // 10/11 = 0.9090 < 0.95
			},
			wantEligible:    false,
			wantAutoPromote: false,
			wantPromoted:    faberv1beta1.TrustLevelAITL,
			wantVerified:    10,
			wantReverted:    1,
		},
		{
			name: "outcomes outside rolling windowDays are ignored",
			in: PromotionInput{
				Now:           now,
				CurrentEarned: faberv1beta1.TrustLevelHITL,
				Criteria: &faberv1beta1.PromotionCriteria{
					MinVerified:  5,
					MaxReverted:  0,
					MinPrecision: "0.95",
					WindowDays:   7,
					AutoPromote:  true,
				},
				Outcomes: append(
					makeOutcomes(now, 3, 0, 0, 0, 0, 2),
					makeOutcomes(now, 10, 0, 0, 0, 0, 14)..., // expired
				),
			},
			wantEligible:    false,
			wantAutoPromote: false,
			wantPromoted:    faberv1beta1.TrustLevelHITL,
			wantVerified:    3,
		},
		{
			name: "ceiling prevents promoting beyond permitted level",
			in: PromotionInput{
				Now:           now,
				CurrentEarned: faberv1beta1.TrustLevelAITL,
				Ceiling:       faberv1beta1.TrustLevelAITL,
				Criteria: &faberv1beta1.PromotionCriteria{
					MinVerified:  5,
					MaxReverted:  0,
					MinPrecision: "0.95",
					WindowDays:   30,
					AutoPromote:  true,
				},
				Outcomes: makeOutcomes(now, 12, 0, 0, 0, 0, 1),
			},
			wantEligible:    false,
			wantAutoPromote: false,
			wantPromoted:    faberv1beta1.TrustLevelAITL,
			wantVerified:    12,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := EvaluatePromotion(tc.in)
			if got.Eligible != tc.wantEligible {
				t.Fatalf("Eligible = %v (reason: %s), want %v", got.Eligible, got.Reason, tc.wantEligible)
			}
			if got.AutoPromote != tc.wantAutoPromote {
				t.Fatalf("AutoPromote = %v, want %v", got.AutoPromote, tc.wantAutoPromote)
			}
			if got.PromotedLevel != tc.wantPromoted {
				t.Fatalf("PromotedLevel = %q, want %q", got.PromotedLevel, tc.wantPromoted)
			}
			if got.VerifiedCount != tc.wantVerified {
				t.Fatalf("VerifiedCount = %d, want %d", got.VerifiedCount, tc.wantVerified)
			}
			if got.RevertedCount != tc.wantReverted {
				t.Fatalf("RevertedCount = %d, want %d", got.RevertedCount, tc.wantReverted)
			}
		})
	}
}

func TestEvaluateDemotion(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

	cases := []struct {
		name        string
		in          DemotionInput
		wantDemoted bool
		wantLevel   faberv1beta1.TrustLevel
	}{
		{
			name: "default policy demotes Auto to HITL on postCheck failure",
			in: DemotionInput{
				CurrentEarned: faberv1beta1.TrustLevelAuto,
				Trigger:       DemotionTriggerPostCheckFailure,
				Now:           now,
				Detail:        "pod entered CrashLoopBackOff",
			},
			wantDemoted: true,
			wantLevel:   faberv1beta1.TrustLevelHITL,
		},
		{
			name: "default policy demotes AITL to HITL on PR revert",
			in: DemotionInput{
				CurrentEarned: faberv1beta1.TrustLevelAITL,
				Trigger:       DemotionTriggerRevert,
				Now:           now,
				Detail:        "commit reverted by operator",
			},
			wantDemoted: true,
			wantLevel:   faberv1beta1.TrustLevelHITL,
		},
		{
			name: "policy targeting Observe demotes HITL to Observe on revert",
			in: DemotionInput{
				CurrentEarned: faberv1beta1.TrustLevelHITL,
				Trigger:       DemotionTriggerRevert,
				Policy: &faberv1beta1.DemotionPolicy{
					OnRevert:    boolPtr(true),
					TargetLevel: faberv1beta1.TrustLevelObserve,
				},
				Now: now,
			},
			wantDemoted: true,
			wantLevel:   faberv1beta1.TrustLevelObserve,
		},
		{
			name: "already at Observe is never upgraded to HITL on demotion",
			in: DemotionInput{
				CurrentEarned: faberv1beta1.TrustLevelObserve,
				Trigger:       DemotionTriggerPostCheckFailure,
				Policy: &faberv1beta1.DemotionPolicy{
					TargetLevel: faberv1beta1.TrustLevelHITL,
				},
				Now: now,
			},
			wantDemoted: false,
			wantLevel:   faberv1beta1.TrustLevelObserve,
		},
		{
			name: "explicitly disabled onRevert does not demote",
			in: DemotionInput{
				CurrentEarned: faberv1beta1.TrustLevelAuto,
				Trigger:       DemotionTriggerRevert,
				Policy: &faberv1beta1.DemotionPolicy{
					OnRevert: boolPtr(false),
				},
				Now: now,
			},
			wantDemoted: false,
			wantLevel:   faberv1beta1.TrustLevelAuto,
		},
		{
			name: "explicitly disabled onPostCheckFailure does not demote",
			in: DemotionInput{
				CurrentEarned: faberv1beta1.TrustLevelAITL,
				Trigger:       DemotionTriggerPostCheckFailure,
				Policy: &faberv1beta1.DemotionPolicy{
					OnPostCheckFailure: boolPtr(false),
				},
				Now: now,
			},
			wantDemoted: false,
			wantLevel:   faberv1beta1.TrustLevelAITL,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := EvaluateDemotion(tc.in)
			if got.Demoted != tc.wantDemoted {
				t.Fatalf("Demoted = %v (reason: %s), want %v", got.Demoted, got.Reason, tc.wantDemoted)
			}
			if got.NewLevel != tc.wantLevel {
				t.Fatalf("NewLevel = %q, want %q", got.NewLevel, tc.wantLevel)
			}
			if strings.TrimSpace(got.Reason) == "" {
				t.Fatal("Reason must never be empty")
			}
		})
	}
}
