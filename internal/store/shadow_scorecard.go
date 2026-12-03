package store

import (
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"
)

type shadowRunRow struct {
	ID            string
	Namespace     string
	PolicyName    string
	DryRun        bool
	TrustDecision string
	OutputJSON    string
	CostUSD       float64
	Steps         int
	PRVerified    bool
	PRState       string
	StartedAt     time.Time
	FinishedAt    *time.Time
}

type shadowOutputPayload struct {
	ShadowMode           bool                     `json:"shadowMode"`
	Observe              bool                     `json:"observe"`
	EffectiveTrust       string                   `json:"effectiveTrust"`
	Trust                string                   `json:"trust"`
	TrustDecision        json.RawMessage          `json:"trustDecision"`
	HasChanges           bool                     `json:"hasChanges"`
	PreCheckPassed       bool                     `json:"preCheckPassed"`
	PreCheckShortCircuit bool                     `json:"preCheckShortCircuited"`
	ProposedActions      json.RawMessage          `json:"proposedActions"`
	ShadowPlan           *shadowPlanPayload       `json:"shadowPlan"`
	ActionResults        []shadowActionPayload    `json:"actionResults"`
	Verification         *shadowVerificationState `json:"verification"`
}

type shadowVerificationState struct {
	State string `json:"state"`
}

type shadowPlanPayload struct {
	WouldExecute []string `json:"wouldExecute"`
	Targets      []string `json:"targets"`
	Summary      string   `json:"summary"`
}

type shadowActionPayload struct {
	Status         string `json:"status"`
	Shadow         bool   `json:"shadow"`
	Observe        bool   `json:"observe"`
	EffectiveTrust string `json:"effectiveTrust"`
}

func isObserveTrustValue(v string) bool {
	return strings.EqualFold(strings.TrimSpace(v), "observe")
}

func isShadowActionValue(shadow, observe bool, status string) bool {
	if shadow || observe {
		return true
	}
	s := strings.TrimSpace(status)
	return strings.EqualFold(s, "shadow") || strings.EqualFold(s, "observe")
}

type preCheckStepPayload struct {
	Passed bool `json:"passed"`
}

func normalizeNamespaceFilter(namespaces []string) []string {
	if len(namespaces) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(namespaces))
	out := make([]string, 0, len(namespaces))
	for _, ns := range namespaces {
		trimmed := strings.TrimSpace(ns)
		if trimmed == "" {
			continue
		}
		if _, ok := seen[trimmed]; ok {
			continue
		}
		seen[trimmed] = struct{}{}
		out = append(out, trimmed)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func computeWindowDays(since, now time.Time) int {
	if since.IsZero() {
		return 0
	}
	d := now.UTC().Sub(since.UTC())
	if d <= 0 {
		return 0
	}
	days := int(math.Round(d.Hours() / 24.0))
	if days < 1 {
		days = 1
	}
	return days
}

type parsedShadowOutput struct {
	isShadow          bool
	proposed          int
	hasChanges        bool
	preCheckSkipped   bool
	verificationState string
}

func inspectShadowOutput(outputJSON string) parsedShadowOutput {
	var res parsedShadowOutput
	trimmed := strings.TrimSpace(outputJSON)
	if trimmed == "" || !strings.HasPrefix(trimmed, "{") {
		return res
	}
	var parsed shadowOutputPayload
	if err := json.Unmarshal([]byte(trimmed), &parsed); err != nil {
		return res
	}

	if parsed.ShadowMode || parsed.Observe || isObserveTrustValue(parsed.EffectiveTrust) || isObserveTrustValue(parsed.Trust) {
		res.isShadow = true
	}
	if !res.isShadow && len(parsed.TrustDecision) > 0 {
		var trustStr string
		if err := json.Unmarshal(parsed.TrustDecision, &trustStr); err == nil {
			if isObserveTrustValue(trustStr) {
				res.isShadow = true
			}
		} else {
			var trustObj struct {
				Effective string `json:"effective"`
			}
			if err := json.Unmarshal(parsed.TrustDecision, &trustObj); err == nil && isObserveTrustValue(trustObj.Effective) {
				res.isShadow = true
			}
		}
	}
	res.hasChanges = parsed.HasChanges
	if parsed.PreCheckPassed || parsed.PreCheckShortCircuit {
		res.preCheckSkipped = true
	}
	if parsed.Verification != nil {
		res.verificationState = strings.TrimSpace(parsed.Verification.State)
	}

	if parsed.ShadowPlan != nil {
		if len(parsed.ShadowPlan.WouldExecute) > 0 {
			res.isShadow = true
			if len(parsed.ShadowPlan.WouldExecute) > res.proposed {
				res.proposed = len(parsed.ShadowPlan.WouldExecute)
			}
		} else if strings.TrimSpace(parsed.ShadowPlan.Summary) != "" || len(parsed.ShadowPlan.Targets) > 0 {
			res.isShadow = true
		}
	}

	shadowActions := 0
	for _, ar := range parsed.ActionResults {
		if isShadowActionValue(ar.Shadow, ar.Observe, ar.Status) {
			shadowActions++
		}
	}
	if shadowActions > 0 {
		res.isShadow = true
		if shadowActions > res.proposed {
			res.proposed = shadowActions
		}
	}

	if len(parsed.ProposedActions) > 0 {
		var arr []any
		if err := json.Unmarshal(parsed.ProposedActions, &arr); err == nil {
			if len(arr) > res.proposed {
				res.proposed = len(arr)
			}
		} else {
			var count float64
			if err := json.Unmarshal(parsed.ProposedActions, &count); err == nil && count > 0 {
				if int(count) > res.proposed {
					res.proposed = int(count)
				}
			}
		}
	}

	return res
}

func isShadowActionStep(payloadJSON string) bool {
	trimmed := strings.TrimSpace(payloadJSON)
	if trimmed == "" || !strings.HasPrefix(trimmed, "{") {
		return false
	}
	var parsed shadowActionPayload
	if err := json.Unmarshal([]byte(trimmed), &parsed); err != nil {
		return false
	}
	return isShadowActionValue(parsed.Shadow, parsed.Observe, parsed.Status)
}

func isObserveTrustStep(payloadJSON string) bool {
	trimmed := strings.TrimSpace(payloadJSON)
	if trimmed == "" || !strings.HasPrefix(trimmed, "{") {
		return false
	}
	var parsed shadowActionPayload
	if err := json.Unmarshal([]byte(trimmed), &parsed); err != nil {
		return false
	}
	return isObserveTrustValue(parsed.EffectiveTrust)
}

func isPreCheckSkipStep(stepName, payloadJSON string) bool {
	if strings.EqualFold(strings.TrimSpace(stepName), "ownership_resolve") {
		return false
	}
	trimmed := strings.TrimSpace(payloadJSON)
	if trimmed == "" || !strings.HasPrefix(trimmed, "{") {
		return false
	}
	var parsed preCheckStepPayload
	if err := json.Unmarshal([]byte(trimmed), &parsed); err != nil {
		return false
	}
	return parsed.Passed
}

func computeMedianFloat64(values []float64) float64 {
	if len(values) == 0 {
		return 0
	}
	cp := make([]float64, len(values))
	copy(cp, values)
	sort.Float64s(cp)
	mid := len(cp) / 2
	if len(cp)%2 == 1 {
		return cp[mid]
	}
	return (cp[mid-1] + cp[mid]) / 2.0
}

func buildShadowScorecard(since, now time.Time, rows []shadowRunRow, stepShadowCounts map[string]int, stepObserveRuns map[string]bool, preCheckSkipped map[string]bool) ShadowScorecard {
	out := ShadowScorecard{
		WindowDays:              computeWindowDays(since, now),
		SaaSBenchmarkPerRunUSD:  DefaultSaaSBenchmarkPerRunUSD,
		HumanAckBaselineSeconds: DefaultHumanAckBaselineSeconds,
		ByPolicy:                []PolicyShadowSummary{},
	}

	type policyKey struct {
		namespace  string
		policyName string
	}
	byPolicy := make(map[policyKey]*PolicyShadowSummary)

	var briefDurations []float64
	var allCompletedDurations []float64

	for _, r := range rows {
		out.TotalRuns++
		out.ModelSpendUSD += r.CostUSD

		parsed := inspectShadowOutput(r.OutputJSON)

		skippedByPreCheck := preCheckSkipped[r.ID] || (r.Steps == 0 && r.CostUSD == 0 && parsed.preCheckSkipped)
		if skippedByPreCheck {
			out.PreCheckSkippedTriggers++
		}

		// Evaluate post-merge / verification precision. Negative outcomes take
		// precedence over commit signature verification (r.PRVerified).
		prState := strings.TrimSpace(r.PRState)
		switch {
		case strings.EqualFold(parsed.verificationState, "Failed") || strings.EqualFold(parsed.verificationState, "Reverted"):
			out.VerifiedRuns++
		case strings.EqualFold(prState, "reverted") || strings.EqualFold(prState, "closed"):
			out.VerifiedRuns++
		case strings.EqualFold(parsed.verificationState, "Verified"):
			out.VerifiedRuns++
			out.VerifiedOutcomes++
		case r.PRVerified && (strings.EqualFold(prState, "merged") || prState == ""):
			out.VerifiedRuns++
			out.VerifiedOutcomes++
		}

		// Record time-to-brief durations for completed runs.
		if r.FinishedAt != nil && !r.StartedAt.IsZero() && !r.FinishedAt.Before(r.StartedAt) {
			secs := r.FinishedAt.Sub(r.StartedAt).Seconds()
			allCompletedDurations = append(allCompletedDurations, secs)
			if !skippedByPreCheck {
				briefDurations = append(briefDurations, secs)
			}
		}

		stepCount := stepShadowCounts[r.ID]
		isObserve := isObserveTrustValue(r.TrustDecision) || stepObserveRuns[r.ID]
		isShadow := r.DryRun || isObserve || parsed.isShadow || stepCount > 0
		if !isShadow {
			continue
		}

		proposed := parsed.proposed
		if stepCount > proposed {
			proposed = stepCount
		}
		if proposed == 0 && parsed.hasChanges {
			proposed = 1
		}

		out.ShadowRuns++
		out.ProposedActions += proposed
		out.TotalCostUSD += r.CostUSD

		k := policyKey{namespace: r.Namespace, policyName: r.PolicyName}
		ps, ok := byPolicy[k]
		if !ok {
			ps = &PolicyShadowSummary{
				PolicyName: r.PolicyName,
				Namespace:  r.Namespace,
			}
			byPolicy[k] = ps
		}
		ps.Runs++
		ps.ProposedActions += proposed
		ps.CostUSD += r.CostUSD
	}

	if out.TotalRuns > 0 {
		out.CostPerRunUSD = out.ModelSpendUSD / float64(out.TotalRuns)
		out.SaaSBenchmarkTotalUSD = float64(out.TotalRuns) * out.SaaSBenchmarkPerRunUSD
		if savings := out.SaaSBenchmarkTotalUSD - out.ModelSpendUSD; savings > 0 {
			out.EstimatedSavingsUSD = savings
		}
		out.PreCheckSkipRate = float64(out.PreCheckSkippedTriggers) / float64(out.TotalRuns)
	}
	if out.VerifiedRuns > 0 {
		out.VerifiedPrecision = float64(out.VerifiedOutcomes) / float64(out.VerifiedRuns)
	}

	durations := briefDurations
	if len(durations) == 0 {
		durations = allCompletedDurations
	}
	if len(durations) > 0 {
		out.MedianTimeToBriefSeconds = computeMedianFloat64(durations)
		if saved := out.HumanAckBaselineSeconds - out.MedianTimeToBriefSeconds; saved > 0 {
			out.TimeSavedVsHumanSeconds = saved
		}
	}

	keys := make([]policyKey, 0, len(byPolicy))
	for k := range byPolicy {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].namespace != keys[j].namespace {
			return keys[i].namespace < keys[j].namespace
		}
		return keys[i].policyName < keys[j].policyName
	})

	for _, k := range keys {
		out.ByPolicy = append(out.ByPolicy, *byPolicy[k])
	}
	return out
}

// FormatShadowScorecardMarkdown renders an exportable executive Markdown report
// for a ShadowScorecard window.
func FormatShadowScorecardMarkdown(card ShadowScorecard) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# Faber Shadow Scorecard (%d-Day Executive Report)\n\n", card.WindowDays)

	precisionVal := "n/a (0 verified runs)"
	if card.VerifiedRuns > 0 {
		precisionVal = fmt.Sprintf("%.1f%% (%d/%d verified)", card.VerifiedPrecision*100.0, card.VerifiedOutcomes, card.VerifiedRuns)
	}

	ttbVal := "n/a"
	if card.MedianTimeToBriefSeconds > 0 {
		ttbVal = fmt.Sprintf("%.1fs (%.1fs faster than %.0fs human ack baseline)",
			card.MedianTimeToBriefSeconds,
			card.TimeSavedVsHumanSeconds,
			card.HumanAckBaselineSeconds,
		)
	}

	skipVal := fmt.Sprintf("%.1f%% (%d/%d triggers skipped at $0)",
		card.PreCheckSkipRate*100.0,
		card.PreCheckSkippedTriggers,
		card.TotalRuns,
	)

	b.WriteString("## Summary Metrics\n\n")
	b.WriteString("| Metric | Value |\n")
	b.WriteString("| --- | --- |\n")
	fmt.Fprintf(&b, "| Window | %d days |\n", card.WindowDays)
	fmt.Fprintf(&b, "| Total Runs | %d |\n", card.TotalRuns)
	fmt.Fprintf(&b, "| Shadow Runs | %d |\n", card.ShadowRuns)
	fmt.Fprintf(&b, "| Proposed Actions | %d |\n", card.ProposedActions)
	fmt.Fprintf(&b, "| Verified Precision | %s |\n", precisionVal)
	fmt.Fprintf(&b, "| Median Time to Brief | %s |\n", ttbVal)
	fmt.Fprintf(&b, "| Deterministic $0 Pre-Check Skip Rate | %s |\n", skipVal)
	fmt.Fprintf(&b, "| Model Spend | $%.4f ($%.4f/run) |\n", card.ModelSpendUSD, card.CostPerRunUSD)
	fmt.Fprintf(&b, "| SaaS Benchmark ($%.2f/run) | $%.2f |\n", card.SaaSBenchmarkPerRunUSD, card.SaaSBenchmarkTotalUSD)
	fmt.Fprintf(&b, "| Estimated Savings vs SaaS | $%.2f |\n\n", card.EstimatedSavingsUSD)

	b.WriteString("## Shadow Breakdown by Automation\n\n")
	if len(card.ByPolicy) == 0 {
		fmt.Fprintf(&b, "No shadow mode runs recorded in the last %d days.\n", card.WindowDays)
		return b.String()
	}

	b.WriteString("| Namespace | Automation | Shadow Runs | Proposed Actions | Model Spend |\n")
	b.WriteString("| --- | --- | ---: | ---: | ---: |\n")
	for _, p := range card.ByPolicy {
		fmt.Fprintf(&b, "| `%s` | `%s` | %d | %d | $%.4f |\n",
			p.Namespace,
			p.PolicyName,
			p.Runs,
			p.ProposedActions,
			p.CostUSD,
		)
	}
	return b.String()
}
