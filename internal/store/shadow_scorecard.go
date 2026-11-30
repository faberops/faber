package store

import (
	"encoding/json"
	"math"
	"sort"
	"strings"
	"time"
)

type shadowRunRow struct {
	ID         string
	Namespace  string
	PolicyName string
	DryRun     bool
	OutputJSON string
	CostUSD    float64
}

type shadowOutputPayload struct {
	ShadowMode      bool                  `json:"shadowMode"`
	HasChanges      bool                  `json:"hasChanges"`
	ProposedActions json.RawMessage       `json:"proposedActions"`
	ShadowPlan      *shadowPlanPayload    `json:"shadowPlan"`
	ActionResults   []shadowActionPayload `json:"actionResults"`
}

type shadowPlanPayload struct {
	WouldExecute []string `json:"wouldExecute"`
	Targets      []string `json:"targets"`
	Summary      string   `json:"summary"`
}

type shadowActionPayload struct {
	Status string `json:"status"`
	Shadow bool   `json:"shadow"`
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

func inspectShadowOutput(outputJSON string) (isShadow bool, proposed int, hasChanges bool) {
	trimmed := strings.TrimSpace(outputJSON)
	if trimmed == "" || !strings.HasPrefix(trimmed, "{") {
		return false, 0, false
	}
	var parsed shadowOutputPayload
	if err := json.Unmarshal([]byte(trimmed), &parsed); err != nil {
		return false, 0, false
	}

	if parsed.ShadowMode {
		isShadow = true
	}
	hasChanges = parsed.HasChanges

	if parsed.ShadowPlan != nil {
		if len(parsed.ShadowPlan.WouldExecute) > 0 {
			isShadow = true
			if len(parsed.ShadowPlan.WouldExecute) > proposed {
				proposed = len(parsed.ShadowPlan.WouldExecute)
			}
		} else if strings.TrimSpace(parsed.ShadowPlan.Summary) != "" || len(parsed.ShadowPlan.Targets) > 0 {
			isShadow = true
		}
	}

	shadowActions := 0
	for _, ar := range parsed.ActionResults {
		if ar.Shadow || strings.EqualFold(strings.TrimSpace(ar.Status), "shadow") {
			shadowActions++
		}
	}
	if shadowActions > 0 {
		isShadow = true
		if shadowActions > proposed {
			proposed = shadowActions
		}
	}

	if len(parsed.ProposedActions) > 0 {
		var arr []any
		if err := json.Unmarshal(parsed.ProposedActions, &arr); err == nil {
			if len(arr) > proposed {
				proposed = len(arr)
			}
		} else {
			var count float64
			if err := json.Unmarshal(parsed.ProposedActions, &count); err == nil && count > 0 {
				if int(count) > proposed {
					proposed = int(count)
				}
			}
		}
	}

	return isShadow, proposed, hasChanges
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
	return parsed.Shadow || strings.EqualFold(strings.TrimSpace(parsed.Status), "shadow")
}

func buildShadowScorecard(since, now time.Time, rows []shadowRunRow, stepShadowCounts map[string]int) ShadowScorecard {
	out := ShadowScorecard{
		WindowDays: computeWindowDays(since, now),
		ByPolicy:   []PolicyShadowSummary{},
	}

	type policyKey struct {
		namespace  string
		policyName string
	}
	byPolicy := make(map[policyKey]*PolicyShadowSummary)

	for _, r := range rows {
		out.TotalRuns++

		outShadow, outProposed, hasChanges := inspectShadowOutput(r.OutputJSON)
		stepCount := stepShadowCounts[r.ID]
		isShadow := r.DryRun || outShadow || stepCount > 0
		if !isShadow {
			continue
		}

		proposed := outProposed
		if stepCount > proposed {
			proposed = stepCount
		}
		if proposed == 0 && hasChanges {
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
