package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"
	"time"
)

func writeJSON(w io.Writer, value any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	return enc.Encode(value)
}

func writeRawJSON(w io.Writer, raw json.RawMessage) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		_, err := fmt.Fprintln(w, "{}")
		return err
	}
	var buf bytes.Buffer
	if err := json.Indent(&buf, trimmed, "", "  "); err != nil {
		return err
	}
	buf.WriteByte('\n')
	_, err := w.Write(buf.Bytes())
	return err
}

func formatVersion(w io.Writer, report VersionReport) error {
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	var err error
	err = errors.Join(err, fprintf(tw, "CLI Version:\t%s\n", report.CLIVersion))
	err = errors.Join(err, fprintf(tw, "Server:\t%s\n", report.Server))
	if report.Health != nil {
		status := report.Health.Status
		if status == "" {
			status = "unknown"
		}
		err = errors.Join(err, fprintf(tw, "Server Status:\t%s\n", status))
		if report.Health.Version != "" {
			err = errors.Join(err, fprintf(tw, "Server Version:\t%s\n", report.Health.Version))
		}
		if report.Health.Error != "" {
			err = errors.Join(err, fprintf(tw, "Server Error:\t%s\n", report.Health.Error))
		}
	}
	return errors.Join(err, tw.Flush())
}

func formatOverview(w io.Writer, stats *OverviewStats) error {
	passRate := "n/a"
	if stats.Runs30d.Total > 0 {
		succeeded := stats.Runs30d.ByPhase["Succeeded"]
		passRate = fmt.Sprintf("%.1f%% (%d/%d)", float64(succeeded)*100/float64(stats.Runs30d.Total), succeeded, stats.Runs30d.Total)
	}
	cachePct := stats.Runs30d.CacheHitRatio * 100
	if stats.Runs30d.InputTokens == 0 && stats.TotalInputTokens > 0 {
		cachePct = stats.CacheHitRatio * 100
	}

	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	var err error
	err = errors.Join(err, fprintf(tw, "Active Runs:\t%d\n", stats.ActiveRuns))
	err = errors.Join(err, fprintf(tw, "30d Pass Rate:\t%s\n", passRate))
	err = errors.Join(err, fprintf(tw, "PRs:\topen=%d merged=%d closed=%d verified=%d (opened=%d)\n",
		stats.PRs.Open, stats.PRs.Merged, stats.PRs.Closed, stats.PRs.Verified, stats.PRs.Opened))
	err = errors.Join(err, fprintf(tw, "30d Spend:\t$%.4f (7d: $%.4f, total: $%.4f)\n",
		stats.Runs30d.CostUSD, stats.Runs7d.CostUSD, stats.TotalCostUSD))
	err = errors.Join(err, fprintf(tw, "Cache Hit:\t%.1f%%\n", cachePct))
	if stats.PolicyDenialsTotal > 0 {
		err = errors.Join(err, fprintf(tw, "Policy Denials:\t%d\n", stats.PolicyDenialsTotal))
	}
	if err = errors.Join(err, tw.Flush()); err != nil {
		return err
	}

	if len(stats.Policies) == 0 {
		return nil
	}

	if err := fprintf(w, "\n"); err != nil {
		return err
	}
	ptw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	err = errors.Join(err, fprintf(ptw, "POLICY\tREPO\tACTIVE\t30D RUNS\t30D OK\t30D FAIL\t30D USD\tCACHE\tPRS\n"))
	for i := range stats.Policies {
		p := &stats.Policies[i]
		err = errors.Join(err, fprintf(ptw, "%s\t%s\t%d\t%d\t%d\t%d\t$%.4f\t%.1f%%\t%d\n",
			p.PolicyName,
			emptyDash(p.RepoName),
			p.ActiveRuns,
			p.Runs30d,
			p.Succeeded30d,
			p.Failed30d,
			p.CostUSD30d,
			p.CacheHitRatio*100,
			p.PRsOpened,
		))
	}
	return errors.Join(err, ptw.Flush())
}

func formatRunsList(w io.Writer, runs []RunRecord) error {
	if len(runs) == 0 {
		return fprintf(w, "No runs found.\n")
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	var err error
	err = errors.Join(err, fprintf(tw, "ID\tPOLICY\tPHASE\tTIER\tSTEPS\tCOST\tPR\tSTARTED\n"))
	for i := range runs {
		r := &runs[i]
		prCol := "-"
		if r.PRNumber > 0 {
			prCol = fmt.Sprintf("#%d", r.PRNumber)
			if r.PRState != "" {
				prCol += " (" + r.PRState + ")"
			}
		}
		err = errors.Join(err, fprintf(tw, "%s\t%s\t%s\t%d\t%d\t$%.4f\t%s\t%s\n",
			r.ID,
			r.PolicyName,
			r.Phase,
			r.Tier,
			r.Steps,
			r.CostUSD,
			prCol,
			formatTime(r.StartedAt),
		))
	}
	return errors.Join(err, tw.Flush())
}

func formatRunDetail(w io.Writer, detail *RunDetailResponse) error {
	r := &detail.Run
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	var err error
	err = errors.Join(err, fprintf(tw, "ID:\t%s\n", r.ID))
	if r.Name != "" {
		err = errors.Join(err, fprintf(tw, "Name:\t%s/%s\n", r.Namespace, r.Name))
	}
	err = errors.Join(err, fprintf(tw, "Policy:\t%s\n", r.PolicyName))
	if r.RepoName != "" {
		err = errors.Join(err, fprintf(tw, "Repository:\t%s\n", r.RepoName))
	}
	err = errors.Join(err, fprintf(tw, "Phase:\t%s\n", r.Phase))
	err = errors.Join(err, fprintf(tw, "Tier:\t%d\n", r.Tier))
	if r.DryRun {
		err = errors.Join(err, fprintf(tw, "Dry Run:\ttrue\n"))
	}
	if r.DedupeKey != "" {
		err = errors.Join(err, fprintf(tw, "Dedupe Key:\t%s\n", r.DedupeKey))
	}
	if r.TriggerSource != "" {
		err = errors.Join(err, fprintf(tw, "Trigger:\t%s\n", r.TriggerSource))
	}
	if r.ModelPrimary != "" {
		err = errors.Join(err, fprintf(tw, "Primary Model:\t%s\n", r.ModelPrimary))
	}
	if r.ModelVerifier != "" {
		err = errors.Join(err, fprintf(tw, "Verifier Model:\t%s\n", r.ModelVerifier))
	}
	err = errors.Join(err, fprintf(tw, "Steps:\t%d\n", r.Steps))
	err = errors.Join(err, fprintf(tw, "Tokens:\tin=%d cached=%d out=%d reasoning=%d\n",
		r.InputTokens, r.CachedTokens, r.OutputTokens, r.ReasoningTokens))
	err = errors.Join(err, fprintf(tw, "Cost:\t$%.4f\n", r.CostUSD))
	err = errors.Join(err, fprintf(tw, "Started:\t%s\n", formatTime(r.StartedAt)))
	if r.FinishedAt != nil && !r.FinishedAt.IsZero() {
		err = errors.Join(err, fprintf(tw, "Finished:\t%s (%s)\n",
			formatTime(*r.FinishedAt), r.FinishedAt.Sub(r.StartedAt).Round(time.Millisecond)))
	}
	if r.PRURL != "" || r.PRNumber > 0 {
		prText := fmt.Sprintf("#%d", r.PRNumber)
		if r.PRState != "" {
			prText += " [" + r.PRState + "]"
		}
		if r.PRVerified {
			prText += " verified"
		}
		if r.PRURL != "" {
			prText += " " + r.PRURL
		}
		err = errors.Join(err, fprintf(tw, "Pull Request:\t%s\n", strings.TrimSpace(prText)))
	}
	if detail.Approval != nil {
		app := detail.Approval
		appText := fmt.Sprintf("state=%s decision=%s", app.State, app.Decision)
		if app.DecidedBy != "" {
			appText += " by=" + app.DecidedBy
		}
		if app.Comment != "" {
			appText += fmt.Sprintf(" comment=%q", app.Comment)
		}
		if !app.ExpiresAt.IsZero() {
			appText += " expires=" + formatTime(app.ExpiresAt)
		}
		err = errors.Join(err, fprintf(tw, "Approval:\t%s\n", appText))
	}
	if verifierSummary := extractVerifierSummary(detail.Steps); verifierSummary != "" {
		err = errors.Join(err, fprintf(tw, "Verifier:\t%s\n", verifierSummary))
	}
	if r.SuggestedRule != "" {
		err = errors.Join(err, fprintf(tw, "Suggested Rule:\t%s\n", r.SuggestedRule))
	}
	if r.Error != "" {
		err = errors.Join(err, fprintf(tw, "Error:\t%s\n", r.Error))
	}
	if err = errors.Join(err, tw.Flush()); err != nil {
		return err
	}

	if len(detail.Steps) == 0 {
		return nil
	}

	if err := fprintf(w, "\n"); err != nil {
		return err
	}
	stw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	err = errors.Join(err, fprintf(stw, "SEQ\tKIND\tNAME\tMODEL\tDURATION\tTOKENS\tCOST\n"))
	for i := range detail.Steps {
		s := &detail.Steps[i]
		dur := "-"
		if s.DurationMs > 0 {
			dur = fmt.Sprintf("%dms", s.DurationMs)
		}
		tok := "-"
		if s.InputTokens > 0 || s.OutputTokens > 0 {
			tok = fmt.Sprintf("%d/%d", s.InputTokens, s.OutputTokens)
		}
		cost := "-"
		if s.CostUSD > 0 {
			cost = fmt.Sprintf("$%.4f", s.CostUSD)
		}
		err = errors.Join(err, fprintf(stw, "%d\t%s\t%s\t%s\t%s\t%s\t%s\n",
			s.Seq,
			s.Kind,
			emptyDash(s.Name),
			emptyDash(s.Model),
			dur,
			tok,
			cost,
		))
	}
	return errors.Join(err, stw.Flush())
}

func extractVerifierSummary(steps []RunStep) string {
	for i := len(steps) - 1; i >= 0; i-- {
		s := &steps[i]
		if s.Kind != "verifier" || strings.TrimSpace(s.PayloadJSON) == "" {
			continue
		}
		var payload struct {
			Approved *bool    `json:"approved"`
			Summary  string   `json:"summary"`
			Issues   []string `json:"issues"`
		}
		if err := json.Unmarshal([]byte(s.PayloadJSON), &payload); err != nil {
			continue
		}
		verdict := "unknown"
		if payload.Approved != nil {
			if *payload.Approved {
				verdict = "approved"
			} else {
				verdict = "rejected"
			}
		}
		parts := []string{verdict}
		if strings.TrimSpace(payload.Summary) != "" {
			parts = append(parts, strings.TrimSpace(payload.Summary))
		}
		if len(payload.Issues) > 0 {
			parts = append(parts, fmt.Sprintf("issues=%d", len(payload.Issues)))
		}
		return strings.Join(parts, " | ")
	}
	return ""
}

func formatWatchEvent(w io.Writer, ev RunEvent) error {
	ts := time.Now().UTC()
	if !ev.CreatedAt.IsZero() {
		ts = ev.CreatedAt.UTC()
	}
	detail := summarizeEventPayload(ev.PayloadJSON)
	if detail != "" {
		return fprintf(w, "[%s] %-22s %s\n", ts.Format("15:04:05"), ev.Type, detail)
	}
	return fprintf(w, "[%s] %s\n", ts.Format("15:04:05"), ev.Type)
}

func summarizeEventPayload(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "{}" {
		return ""
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(trimmed), &m); err != nil {
		return trimmed
	}

	keys := []string{"phase", "seq", "kind", "name", "steps", "costUsd", "approved", "summary", "reason", "error"}
	var parts []string
	for _, k := range keys {
		v, ok := m[k]
		if !ok || v == nil {
			continue
		}
		switch tv := v.(type) {
		case string:
			if strings.TrimSpace(tv) == "" {
				continue
			}
			parts = append(parts, fmt.Sprintf("%s=%s", k, tv))
		case float64:
			if k == "costUsd" {
				parts = append(parts, fmt.Sprintf("%s=$%.4f", k, tv))
			} else {
				parts = append(parts, fmt.Sprintf("%s=%g", k, tv))
			}
		case bool:
			parts = append(parts, fmt.Sprintf("%s=%t", k, tv))
		}
	}
	if len(parts) > 0 {
		return strings.Join(parts, " ")
	}
	return trimmed
}

func formatTriggerResponse(w io.Writer, resp *TriggerRunResponse) error {
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	var err error
	err = errors.Join(err, fprintf(tw, "Run ID:\t%s\n", resp.RunID))
	err = errors.Join(err, fprintf(tw, "Name:\t%s/%s\n", resp.Namespace, resp.Name))
	err = errors.Join(err, fprintf(tw, "Policy:\t%s\n", resp.PolicyName))
	err = errors.Join(err, fprintf(tw, "Phase:\t%s\n", resp.Phase))
	if resp.DryRun {
		err = errors.Join(err, fprintf(tw, "Dry Run:\ttrue\n"))
	}
	if resp.DedupeKey != "" {
		err = errors.Join(err, fprintf(tw, "Dedupe Key:\t%s\n", resp.DedupeKey))
	}
	return errors.Join(err, tw.Flush())
}

func formatInvokeResponse(w io.Writer, resp *InvokeResponse) error {
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	var err error
	err = errors.Join(err, fprintf(tw, "Run ID:\t%s\n", resp.RunID))
	err = errors.Join(err, fprintf(tw, "Name:\t%s/%s\n", resp.Namespace, resp.RunName))
	err = errors.Join(err, fprintf(tw, "Policy:\t%s\n", resp.Policy))
	err = errors.Join(err, fprintf(tw, "Phase:\t%s\n", resp.Phase))
	err = errors.Join(err, fprintf(tw, "Tier:\t%d\n", resp.Tier))
	err = errors.Join(err, fprintf(tw, "Steps:\t%d\n", resp.Steps))
	err = errors.Join(err, fprintf(tw, "Cost:\t$%.4f\n", resp.Usage.CostUSD))
	if resp.DurationMs > 0 {
		err = errors.Join(err, fprintf(tw, "Duration:\t%dms\n", resp.DurationMs))
	}
	if resp.PR != nil && (resp.PR.URL != "" || resp.PR.Number > 0) {
		err = errors.Join(err, fprintf(tw, "Pull Request:\t#%d [%s] %s\n", resp.PR.Number, resp.PR.State, resp.PR.URL))
	}
	if resp.Approval != nil {
		err = errors.Join(err, fprintf(tw, "Approval:\tstate=%s decision=%s\n", resp.Approval.State, resp.Approval.Decision))
	}
	if resp.Error != "" {
		err = errors.Join(err, fprintf(tw, "Error:\t%s\n", resp.Error))
	}
	return errors.Join(err, tw.Flush())
}

func formatCancelResponse(w io.Writer, resp *CancelRunResponse) error {
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	var err error
	err = errors.Join(err, fprintf(tw, "Run ID:\t%s\n", resp.RunID))
	err = errors.Join(err, fprintf(tw, "Phase:\t%s\n", resp.Phase))
	err = errors.Join(err, fprintf(tw, "Cancel Requested:\t%t\n", resp.CancelRequested))
	return errors.Join(err, tw.Flush())
}

func formatApprovalDecision(w io.Writer, resp *ApprovalDecisionResponse) error {
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	var err error
	err = errors.Join(err, fprintf(tw, "Run ID:\t%s\n", resp.RunID))
	err = errors.Join(err, fprintf(tw, "Decision:\t%s\n", resp.Decision))
	err = errors.Join(err, fprintf(tw, "State:\t%s\n", resp.State))
	err = errors.Join(err, fprintf(tw, "Decided By:\t%s\n", resp.DecidedBy))
	if resp.Comment != "" {
		err = errors.Join(err, fprintf(tw, "Comment:\t%s\n", resp.Comment))
	}
	return errors.Join(err, tw.Flush())
}

func formatPoliciesList(w io.Writer, policies []PolicyView) error {
	if len(policies) == 0 {
		return fprintf(w, "No policies found.\n")
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	var err error
	err = errors.Join(err, fprintf(tw, "NAMESPACE\tNAME\tREPO\tTIER\tMODEL\tSUSPENDED\tACTIVE\tREADY\n"))
	for i := range policies {
		p := &policies[i]
		tier := 0
		if p.Spec.Tools.Sandbox != nil && p.Spec.Tools.Sandbox.Enabled {
			tier = 1
		}
		modelName := p.Spec.Model.Primary
		if p.EffectiveModel != nil && p.EffectiveModel.Primary != "" {
			modelName = p.EffectiveModel.Primary
		} else if p.Status.EffectiveModel != "" {
			modelName = p.Status.EffectiveModel
		}
		err = errors.Join(err, fprintf(tw, "%s\t%s\t%s\t%d\t%s\t%t\t%d\t%t\n",
			p.Namespace,
			p.Name,
			emptyDash(p.Spec.RepositoryRef.Name),
			tier,
			emptyDash(modelName),
			p.Spec.Suspended,
			p.Status.ActiveRuns,
			p.Status.Ready,
		))
	}
	return errors.Join(err, tw.Flush())
}

func formatRepositoriesList(w io.Writer, repos []RepositoryView) error {
	if len(repos) == 0 {
		return fprintf(w, "No repositories found.\n")
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	var err error
	err = errors.Join(err, fprintf(tw, "NAMESPACE\tNAME\tFORGE\tREPOSITORY\tBRANCH\tPREFIX\tREADY\n"))
	for i := range repos {
		r := &repos[i]
		provider := r.Forge.Provider
		owner := r.Forge.Owner
		repoName := r.Forge.Repo
		branch := r.Forge.DefaultBranch
		prefix := r.Forge.BranchPrefix
		if owner == "" && repoName == "" && r.Spec.Forge != nil {
			provider = r.Spec.Forge.Provider
			owner = r.Spec.Forge.Owner
			repoName = r.Spec.Forge.Repo
			branch = r.Spec.Forge.DefaultBranch
			prefix = r.Spec.Forge.BranchPrefix
		}
		if owner == "" && repoName == "" {
			if provider == "" && (r.Spec.GitHub.Owner != "" || r.Spec.GitHub.Repo != "") {
				provider = "github"
			}
			owner = r.Spec.GitHub.Owner
			repoName = r.Spec.GitHub.Repo
			if branch == "" {
				branch = r.Spec.GitHub.DefaultBranch
			}
			if prefix == "" {
				prefix = r.Spec.GitHub.BranchPrefix
			}
		}
		slug := strings.Trim(owner+"/"+repoName, "/")
		if branch == "" {
			branch = "main"
		}
		if prefix == "" {
			prefix = "agent/"
		}
		err = errors.Join(err, fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%t\n",
			r.Namespace,
			r.Name,
			emptyDash(provider),
			emptyDash(slug),
			branch,
			prefix,
			r.Status.Ready,
		))
	}
	return errors.Join(err, tw.Flush())
}

func formatAuditTable(w io.Writer, events []AuditEvent) error {
	if len(events) == 0 {
		return fprintf(w, "No audit events found.\n")
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	var err error
	err = errors.Join(err, fprintf(tw, "TIMESTAMP\tTYPE\tNAMESPACE\tPOLICY\tRUN\tACTOR\tOUTCOME\tREASON\n"))
	for i := range events {
		ev := &events[i]
		err = errors.Join(err, fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
			formatTime(ev.Timestamp),
			emptyDash(ev.EventType),
			emptyDash(ev.Namespace),
			emptyDash(ev.Policy),
			emptyDash(ev.RunID),
			emptyDash(ev.Actor),
			emptyDash(ev.Outcome),
			emptyDash(ev.Reason),
		))
	}
	return errors.Join(err, tw.Flush())
}

func formatSystemPauseState(w io.Writer, state *SystemPauseState) error {
	if state == nil {
		return nil
	}
	status := "ACTIVE"
	if state.Paused {
		status = "PAUSED"
	}
	var err error
	err = errors.Join(err, fprintf(w, "System Kill Switch: %s\n", status))
	if strings.TrimSpace(state.Reason) != "" {
		err = errors.Join(err, fprintf(w, "Reason: %s\n", state.Reason))
	}
	if strings.TrimSpace(state.Actor) != "" {
		err = errors.Join(err, fprintf(w, "Actor: %s\n", state.Actor))
	}
	if !state.UpdatedAt.IsZero() {
		err = errors.Join(err, fprintf(w, "Updated: %s\n", formatTime(state.UpdatedAt)))
	}
	return err
}

func formatCircuitReset(w io.Writer, resp *ResetCircuitResponse) error {
	if resp == nil {
		return nil
	}
	previous := "CLOSED"
	if resp.WasOpen {
		previous = "OPEN"
	}
	return fprintf(w, "Circuit Breaker Reset: %s/%s (was %s, now CLOSED)\n",
		emptyDash(resp.Namespace),
		emptyDash(resp.Automation),
		previous,
	)
}

func formatScorecard(w io.Writer, card *ShadowScorecard) error {
	if card == nil {
		return nil
	}
	var err error
	err = errors.Join(err, fprintf(w, "Shadow Mode Scorecard (%dd)\n", card.WindowDays))
	err = errors.Join(err, fprintf(w, "Total Runs: %d  Shadow Runs: %d  Proposed Actions: %d  Total Cost: $%.4f\n",
		card.TotalRuns,
		card.ShadowRuns,
		card.ProposedActions,
		card.TotalCostUSD,
	))

	precisionStr := "n/a (0 verified)"
	if card.VerifiedRuns > 0 {
		precisionStr = fmt.Sprintf("%.1f%% (%d/%d)", card.VerifiedPrecision*100.0, card.VerifiedOutcomes, card.VerifiedRuns)
	}
	ttbStr := "n/a"
	if card.MedianTimeToBriefSeconds > 0 || card.TimeSavedVsHumanSeconds > 0 {
		baseline := card.HumanAckBaselineSeconds
		if baseline <= 0 {
			baseline = 900.0
		}
		ttbStr = fmt.Sprintf("%.1fs (vs %.0fs human ack)", card.MedianTimeToBriefSeconds, baseline)
	}
	skipStr := fmt.Sprintf("%.1f%% (%d/%d at $0)", card.PreCheckSkipRate*100.0, card.PreCheckSkippedTriggers, card.TotalRuns)
	spend := card.ModelSpendUSD
	if spend == 0 && card.TotalCostUSD > 0 {
		spend = card.TotalCostUSD
	}
	benchmark := card.SaaSBenchmarkPerRunUSD
	if benchmark <= 0 {
		benchmark = 4.00
	}
	err = errors.Join(err, fprintf(w, "Verified Precision: %s  Median Time to Brief: %s\n", precisionStr, ttbStr))
	err = errors.Join(err, fprintf(w, "Pre-Check Skip Rate: %s  Model Spend: $%.4f ($%.4f/run)  Estimated Savings vs $%.2f/completed brief SaaS: $%.2f\n",
		skipStr, spend, card.CostPerRunUSD, benchmark, card.EstimatedSavingsUSD,
	))

	if len(card.ByPolicy) == 0 {
		return errors.Join(err, fprintf(w, "\nNo shadow mode runs recorded in the last %d days.\n", card.WindowDays))
	}
	err = errors.Join(err, fprintf(w, "\n"))
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	err = errors.Join(err, fprintf(tw, "NAMESPACE\tPOLICY\tSHADOW RUNS\tPROPOSED ACTIONS\tCOST USD\n"))
	for i := range card.ByPolicy {
		p := &card.ByPolicy[i]
		err = errors.Join(err, fprintf(tw, "%s\t%s\t%d\t%d\t$%.4f\n",
			emptyDash(p.Namespace),
			emptyDash(p.PolicyName),
			p.Runs,
			p.ProposedActions,
			p.CostUSD,
		))
	}
	return errors.Join(err, tw.Flush())
}

func formatMemoryList(w io.Writer, resp *MemoryListResponse) error {
	if resp == nil {
		return nil
	}
	var err error
	status := "disabled"
	if resp.Enabled {
		status = "enabled"
	}
	err = errors.Join(err, fprintf(w, "Operational Memory: %s  Entries: %d\n", status, len(resp.Entries)))
	if len(resp.Entries) == 0 {
		err = errors.Join(err, fprintf(w, "No operational memory entries found.\n"))
		return err
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	err = errors.Join(err, fprintf(tw, "ID\tNAMESPACE\tTIER\tSOURCE\tCOUNT\tAUTOMATION\tSUMMARY\n"))
	for i := range resp.Entries {
		e := &resp.Entries[i]
		summary := e.Summary
		if len(summary) > 72 {
			summary = summary[:72]
		}
		err = errors.Join(err, fprintf(tw, "%s\t%s\t%s\t%s\t%d\t%s\t%s\n",
			shortLearningID(e.ID),
			emptyDash(e.TenantNamespace),
			emptyDash(e.Tier),
			emptyDash(e.Source),
			e.ReinforcementCount,
			emptyDash(e.AutomationName),
			emptyDash(summary),
		))
	}
	err = errors.Join(err, tw.Flush())
	return err
}

func formatMemoryDelete(w io.Writer, resp *MemoryDeleteResponse) error {
	if resp == nil {
		return nil
	}
	return fprintf(w, "Forgotten memory entry %s (%s)\n", resp.ID, resp.Status)
}

func formatLearning(w io.Writer, resp *LearningResponse) error {
	if resp == nil {
		return nil
	}
	var err error
	status := "disabled"
	if resp.Enabled {
		status = "enabled"
	}
	err = errors.Join(err, fprintf(w, "Active Learning: %s  Signals: %d  Proposals: %d\n",
		status, len(resp.Signals), len(resp.Proposals)))

	if len(resp.Signals) > 0 {
		err = errors.Join(err, fprintf(w, "\nSignals:\n"))
		tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
		err = errors.Join(err, fprintf(tw, "ID\tREPO\tSOURCE\tPOLICY\tACTOR\tSTATUS\tRULE CANDIDATE\n"))
		for i := range resp.Signals {
			sig := &resp.Signals[i]
			repoRef := sig.RepoNamespace + "/" + sig.RepoName
			sigStatus := "unconsumed"
			if sig.ConsumedByProposalID != "" {
				sigStatus = "consumed"
			}
			candidate := sig.RuleCandidate
			if len(candidate) > 72 {
				candidate = candidate[:72]
			}
			err = errors.Join(err, fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
				shortLearningID(sig.ID),
				repoRef,
				emptyDash(sig.Source),
				emptyDash(sig.PolicyName),
				emptyDash(sig.Actor),
				sigStatus,
				emptyDash(candidate),
			))
		}
		err = errors.Join(err, tw.Flush())
	} else {
		err = errors.Join(err, fprintf(w, "\nNo learning signals found.\n"))
	}

	if len(resp.Proposals) > 0 {
		err = errors.Join(err, fprintf(w, "\nProposals:\n"))
		tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
		err = errors.Join(err, fprintf(tw, "ID\tREPO\tRULES FILE\tSTATUS\tSIGNALS\tPR\tCREATED\n"))
		for i := range resp.Proposals {
			prop := &resp.Proposals[i]
			repoRef := prop.RepoNamespace + "/" + prop.RepoName
			prRef := "-"
			if prop.PRURL != "" {
				prRef = prop.PRURL
			} else if prop.PRNumber > 0 {
				prRef = fmt.Sprintf("#%d", prop.PRNumber)
			}
			err = errors.Join(err, fprintf(tw, "%s\t%s\t%s\t%s\t%d\t%s\t%s\n",
				shortLearningID(prop.ID),
				repoRef,
				emptyDash(prop.RulesFile),
				emptyDash(prop.Status),
				len(prop.SignalIDs),
				prRef,
				formatTime(prop.CreatedAt),
			))
		}
		err = errors.Join(err, tw.Flush())
	}
	return err
}

func formatLearningProposal(w io.Writer, resp *LearningProposeResponse) error {
	if resp == nil {
		return nil
	}
	if resp.Status == "noop" {
		return fprintf(w, "No learning proposal opened: %s\n", emptyDash(resp.Reason))
	}
	var err error
	err = errors.Join(err, fprintf(w, "Learning Proposal: %s\n", emptyDash(resp.ID)))
	err = errors.Join(err, fprintf(w, "Repository: %s/%s\n", emptyDash(resp.RepoNamespace), emptyDash(resp.RepoName)))
	err = errors.Join(err, fprintf(w, "Rules File: %s\n", emptyDash(resp.RulesFile)))
	err = errors.Join(err, fprintf(w, "Status: %s\n", emptyDash(resp.Status)))
	err = errors.Join(err, fprintf(w, "Signals Consumed: %d\n", len(resp.SignalIDs)))
	if resp.PRURL != "" {
		err = errors.Join(err, fprintf(w, "Pull Request: %s\n", resp.PRURL))
	} else if resp.PRNumber > 0 {
		err = errors.Join(err, fprintf(w, "Pull Request: #%d\n", resp.PRNumber))
	}
	return err
}

func formatClustersList(w io.Writer, clusters []ClusterView) error {
	if len(clusters) == 0 {
		return fprintf(w, "No target clusters found.\n")
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	err := fprintf(tw, "NAMESPACE\tNAME\tMODE\tREADY\tVERSION\tREAD-ONLY\tENDPOINT\tLAST CHECKED\n")
	for _, c := range clusters {
		checked := "-"
		if c.LastCheckedAt != nil && !c.LastCheckedAt.IsZero() {
			checked = formatTime(*c.LastCheckedAt)
		}
		err = errors.Join(err, fprintf(tw, "%s\t%s\t%s\t%t\t%s\t%t\t%s\t%s\n",
			emptyDash(c.Namespace),
			emptyDash(c.Name),
			emptyDash(c.Mode),
			c.Ready,
			emptyDash(c.KubernetesVersion),
			c.ReadOnly,
			emptyDash(c.Endpoint),
			checked,
		))
	}
	return errors.Join(err, tw.Flush())
}

func formatFleetClustersList(w io.Writer, clusters []FleetCluster) error {
	if len(clusters) == 0 {
		return fprintf(w, "No fleet clusters registered.\n")
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	err := fprintf(tw, "CLUSTER ID\tDISPLAY NAME\tREGION\tSTATUS\tVERSION\tLAST HEARTBEAT\n")
	for _, c := range clusters {
		err = errors.Join(err, fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n",
			emptyDash(c.ClusterID),
			emptyDash(c.DisplayName),
			emptyDash(c.Region),
			emptyDash(c.Status),
			emptyDash(c.Version),
			formatTime(c.LastHeartbeatAt),
		))
	}
	return errors.Join(err, tw.Flush())
}

func formatFleetRunsList(w io.Writer, runs []FleetRunSummary) error {
	if len(runs) == 0 {
		return fprintf(w, "No fleet runs found.\n")
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	err := fprintf(tw, "CLUSTER\tRUN ID\tNAMESPACE\tPOLICY\tPHASE\tAPPROVAL\tTIER\tCOST USD\tSTARTED\n")
	for _, r := range runs {
		err = errors.Join(err, fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%d\t$%.4f\t%s\n",
			emptyDash(r.ClusterID),
			emptyDash(r.RunID),
			emptyDash(r.Namespace),
			emptyDash(r.PolicyName),
			emptyDash(r.Phase),
			emptyDash(r.ApprovalState),
			r.Tier,
			r.CostUSD,
			formatTime(r.StartedAt),
		))
	}
	return errors.Join(err, tw.Flush())
}

func formatFleetCommand(w io.Writer, cmd *FleetCommand) error {
	if cmd == nil {
		return nil
	}
	var err error
	err = errors.Join(err, fprintf(w, "Command ID: %s\n", emptyDash(cmd.ID)))
	err = errors.Join(err, fprintf(w, "Cluster: %s\n", emptyDash(cmd.ClusterID)))
	err = errors.Join(err, fprintf(w, "Run ID: %s\n", emptyDash(cmd.RunID)))
	err = errors.Join(err, fprintf(w, "Action: %s\n", emptyDash(cmd.Action)))
	err = errors.Join(err, fprintf(w, "Status: %s\n", emptyDash(cmd.Status)))
	err = errors.Join(err, fprintf(w, "Actor: %s\n", emptyDash(cmd.Actor)))
	if strings.TrimSpace(cmd.Reason) != "" {
		err = errors.Join(err, fprintf(w, "Reason: %s\n", cmd.Reason))
	}
	return err
}

func shortLearningID(id string) string {
	trimmed := strings.TrimSpace(id)
	if len(trimmed) > 12 {
		return trimmed[:12]
	}
	return emptyDash(trimmed)
}

func formatTime(t time.Time) string {
	if t.IsZero() {
		return "-"
	}
	return t.UTC().Format(time.RFC3339)
}

func emptyDash(s string) string {
	if strings.TrimSpace(s) == "" {
		return "-"
	}
	return s
}

func fprintf(w io.Writer, format string, args ...any) error {
	_, err := fmt.Fprintf(w, format, args...)
	return err
}
