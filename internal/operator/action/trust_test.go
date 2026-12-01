package action

import (
	"testing"
	"time"

	faberv1alpha1 "github.com/faberops/faber/api/v1alpha1"
)

func TestResolveEffectiveTrustMode(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name        string
		policy      faberv1alpha1.TrustMode
		route       faberv1alpha1.TrustMode
		profile     faberv1alpha1.TrustMode
		isK8sAction bool
		shadowMode  bool
		want        faberv1alpha1.TrustMode
	}{
		{
			name:        "shadow mode forces Observe over Auto",
			policy:      faberv1alpha1.TrustModeAuto,
			route:       faberv1alpha1.TrustModeAuto,
			profile:     faberv1alpha1.TrustModeAITL,
			isK8sAction: true,
			shadowMode:  true,
			want:        faberv1alpha1.TrustModeObserve,
		},
		{
			name:        "unspecified K8sAction defaults to HITL",
			isK8sAction: true,
			want:        faberv1alpha1.TrustModeHITL,
		},
		{
			name:    "route overrides policy and profile",
			policy:  faberv1alpha1.TrustModeHITL,
			route:   faberv1alpha1.TrustModeAITL,
			profile: faberv1alpha1.TrustModeObserve,
			want:    faberv1alpha1.TrustModeAITL,
		},
		{
			name:    "policy overrides profile",
			policy:  faberv1alpha1.TrustModeAITL,
			profile: faberv1alpha1.TrustModeHITL,
			want:    faberv1alpha1.TrustModeAITL,
		},
		{
			name:    "profile applies when route and policy unset",
			profile: faberv1alpha1.TrustModeObserve,
			want:    faberv1alpha1.TrustModeObserve,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := ResolveEffectiveTrustMode(tc.policy, tc.route, tc.profile, tc.isK8sAction, tc.shadowMode)
			if got != tc.want {
				t.Fatalf("ResolveEffectiveTrustMode() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestEvaluateChangeFreezeTimezoneAndOvernight(t *testing.T) {
	t.Parallel()

	freeze := &faberv1alpha1.ChangeFreezeConfig{
		Windows: []faberv1alpha1.ChangeFreezeWindow{
			{
				Name:       "friday-night-freeze",
				DaysOfWeek: []string{"Fri"},
				StartHour:  22,
				EndHour:    6,
				Timezone:   "Europe/Warsaw",
				Mode:       faberv1alpha1.ChangeFreezeModeDowngradeToHITL,
			},
			{
				Name:       "sunday-block",
				DaysOfWeek: []string{"Sun"},
				StartHour:  0,
				EndHour:    0, // full day
				Timezone:   "UTC",
				Mode:       faberv1alpha1.ChangeFreezeModeBlock,
			},
		},
	}

	// Friday 2026-11-27 21:30 UTC == 22:30 CET (Europe/Warsaw, UTC+1 in winter) -> inside Friday overnight freeze.
	friNightUTC := time.Date(2026, 11, 27, 21, 30, 0, 0, time.UTC)
	res := EvaluateChangeFreeze(friNightUTC, freeze, faberv1alpha1.TrustModeAITL)
	if !res.Active || res.WindowName != "friday-night-freeze" || res.EffectiveMode != faberv1alpha1.TrustModeHITL || res.Blocked {
		t.Fatalf("Friday 22:30 CET freeze = %+v, want active downgrade to HITL", res)
	}

	// Saturday 2026-11-28 04:30 UTC == 05:30 CET -> still inside Friday's overnight wraparound!
	satEarlyUTC := time.Date(2026, 11, 28, 4, 30, 0, 0, time.UTC)
	res = EvaluateChangeFreeze(satEarlyUTC, freeze, faberv1alpha1.TrustModeAuto)
	if !res.Active || res.WindowName != "friday-night-freeze" || res.EffectiveMode != faberv1alpha1.TrustModeHITL {
		t.Fatalf("Saturday 05:30 CET overnight wraparound = %+v, want active downgrade to HITL", res)
	}

	// Saturday 2026-11-28 05:00 UTC == 06:00 CET -> endHour is exclusive, outside freeze.
	satSixCET := time.Date(2026, 11, 28, 5, 0, 0, 0, time.UTC)
	res = EvaluateChangeFreeze(satSixCET, freeze, faberv1alpha1.TrustModeAuto)
	if res.Active || res.EffectiveMode != faberv1alpha1.TrustModeAuto {
		t.Fatalf("Saturday 06:00 CET = %+v, want inactive Auto", res)
	}

	// Friday 2026-11-27 01:30 UTC == 02:30 CET -> yesterday was Thursday, must NOT match Friday's overnight tail.
	friEarlyUTC := time.Date(2026, 11, 27, 1, 30, 0, 0, time.UTC)
	res = EvaluateChangeFreeze(friEarlyUTC, freeze, faberv1alpha1.TrustModeAITL)
	if res.Active || res.EffectiveMode != faberv1alpha1.TrustModeAITL {
		t.Fatalf("Friday 02:30 CET = %+v, want inactive AITL", res)
	}

	// Sunday full-day block window.
	sunUTC := time.Date(2026, 11, 29, 14, 0, 0, 0, time.UTC)
	res = EvaluateChangeFreeze(sunUTC, freeze, faberv1alpha1.TrustModeHITL)
	if !res.Active || !res.Blocked || res.WindowName != "sunday-block" {
		t.Fatalf("Sunday block = %+v, want active Blocked=true", res)
	}

	// Observe-only freeze downgrades Auto to Observe.
	obsFreeze := &faberv1alpha1.ChangeFreezeConfig{
		Windows: []faberv1alpha1.ChangeFreezeWindow{
			{
				Name:      "maintenance-observe",
				StartHour: 10,
				EndHour:   12,
				Timezone:  "UTC",
				Mode:      faberv1alpha1.ChangeFreezeModeObserveOnly,
			},
		},
	}
	res = EvaluateChangeFreeze(time.Date(2026, 11, 30, 11, 0, 0, 0, time.UTC), obsFreeze, faberv1alpha1.TrustModeAuto)
	if !res.Active || res.EffectiveMode != faberv1alpha1.TrustModeObserve {
		t.Fatalf("observe_only freeze = %+v, want Observe", res)
	}

	// Invalid timezone fails closed.
	badTZ := &faberv1alpha1.ChangeFreezeConfig{
		Windows: []faberv1alpha1.ChangeFreezeWindow{
			{
				Name:      "bad-tz",
				StartHour: 0,
				EndHour:   23,
				Timezone:  "Mars/Olympus",
				Mode:      faberv1alpha1.ChangeFreezeModeDowngradeToHITL,
			},
		},
	}
	res = EvaluateChangeFreeze(time.Date(2026, 11, 30, 11, 0, 0, 0, time.UTC), badTZ, faberv1alpha1.TrustModeAuto)
	if !res.Active || res.EffectiveMode != faberv1alpha1.TrustModeHITL {
		t.Fatalf("invalid timezone = %+v, want fail-closed HITL", res)
	}
}

func TestEvaluateTrustDecisionModes(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)

	// 1. Observe / Shadow Mode captures ShadowPlan with zero mutations.
	shadowDec := EvaluateTrustDecision(TrustInput{
		Now:             now,
		PolicyTrust:     faberv1alpha1.TrustModeAuto,
		ShadowMode:      true,
		Action:          faberv1alpha1.RouteActionK8sAction,
		K8sOperation:    faberv1alpha1.K8sActionOperationRolloutRestart,
		Targets:         []string{"Deployment/apps/api"},
		ProposedSummary: "Restart wedged API pods",
	})
	if shadowDec.Outcome != TrustOutcomeShadow || shadowDec.Allowed || shadowDec.ShadowPlan == nil {
		t.Fatalf("shadow decision = %+v, want Shadow with ShadowPlan", shadowDec)
	}
	if len(shadowDec.ShadowPlan.WouldExecute) != 1 || shadowDec.ShadowPlan.WouldExecute[0] != faberv1alpha1.RouteActionK8sAction {
		t.Fatalf("unexpected ShadowPlan.WouldExecute = %+v", shadowDec.ShadowPlan.WouldExecute)
	}

	// 2. AITL requires independent verifier AND blast-radius pass.
	aitlReject := EvaluateTrustDecision(TrustInput{
		Now:               now,
		ProfileTrust:      faberv1alpha1.TrustModeAITL,
		Action:            faberv1alpha1.RouteActionK8sAction,
		K8sOperation:      faberv1alpha1.K8sActionOperationRolloutRestart,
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
		ProfileTrust:      faberv1alpha1.TrustModeAITL,
		Action:            faberv1alpha1.RouteActionK8sAction,
		K8sOperation:      faberv1alpha1.K8sActionOperationRolloutRestart,
		VerifierRan:       true,
		VerifierApproved:  true,
		BlastRadiusPassed: true,
	})
	if aitlApprove.Outcome != TrustOutcomeExecute || !aitlApprove.Allowed || !aitlApprove.StreakEligible {
		t.Fatalf("AITL approved = %+v, want Execute + StreakEligible", aitlApprove)
	}

	// 3. Auto is unconditionally forbidden on destructive K8s ops (delete-pod, cordon).
	for _, op := range []faberv1alpha1.K8sActionOperation{
		faberv1alpha1.K8sActionOperationDeletePod,
		faberv1alpha1.K8sActionOperationCordon,
	} {
		dec := EvaluateTrustDecision(TrustInput{
			Now:               now,
			ProfileTrust:      faberv1alpha1.TrustModeAuto,
			Action:            faberv1alpha1.RouteActionK8sAction,
			K8sOperation:      op,
			BlastRadiusPassed: true,
		})
		if dec.Outcome != TrustOutcomeBlocked || dec.Allowed {
			t.Fatalf("Auto + %s = %+v, want Blocked", op, dec)
		}
	}

	// 4. Demoted profile downgrades AITL back to HITL.
	demoted := EvaluateTrustDecision(TrustInput{
		Now:               now,
		ProfileTrust:      faberv1alpha1.TrustModeAITL,
		ProfileDemoted:    true,
		Action:            faberv1alpha1.RouteActionK8sAction,
		K8sOperation:      faberv1alpha1.K8sActionOperationRolloutRestart,
		VerifierRan:       true,
		VerifierApproved:  true,
		BlastRadiusPassed: true,
	})
	if demoted.Outcome != TrustOutcomeWaitApproval || demoted.EffectiveMode != faberv1alpha1.TrustModeHITL {
		t.Fatalf("demoted AITL = %+v, want WaitApproval under HITL", demoted)
	}

	// 5. HITL approval tracks streak graduation recommendation.
	hitlGrad := EvaluateTrustDecision(TrustInput{
		Now:                    now,
		ProfileTrust:           faberv1alpha1.TrustModeHITL,
		Action:                 faberv1alpha1.RouteActionK8sAction,
		K8sOperation:           faberv1alpha1.K8sActionOperationRolloutRestart,
		HumanApproved:          true,
		CurrentTrustStreak:     4,
		GraduationStreakTarget: 5,
	})
	if hitlGrad.Outcome != TrustOutcomeExecute || !hitlGrad.GraduationRecommended {
		t.Fatalf("HITL graduation = %+v, want Execute + GraduationRecommended", hitlGrad)
	}
}
