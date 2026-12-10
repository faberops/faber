package eval

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/operator/correlate"
)

func runCorrelationBurst(
	ctx context.Context,
	auto *faberv1beta1.Automation,
	spec *CorrelationEvalSpec,
	nowFn func() time.Time,
) (*CorrelationReport, *correlate.CorrelatedIncident, error) {
	windowDur := correlate.DefaultWindow
	if rawWindow := strings.TrimSpace(spec.Window); rawWindow != "" {
		parsed, err := time.ParseDuration(rawWindow)
		if err != nil {
			return nil, nil, fmt.Errorf("eval: invalid correlationEval.window %q: %w", rawWindow, err)
		}
		windowDur = parsed
	}
	corrSpec := correlate.PolicyCorrelationSpec{
		Enabled:      true,
		Window:       windowDur,
		GroupBy:      spec.GroupBy,
		MaxGroupSize: spec.MaxGroupSize,
	}.Normalize()

	var (
		mu      sync.Mutex
		emitted []correlate.CorrelatedIncident
	)
	baseTime := nowFn().UTC()
	corr := correlate.New(correlate.Config{
		Now: func() time.Time { return baseTime },
		EmitFn: func(_ context.Context, inc correlate.CorrelatedIncident) error {
			mu.Lock()
			emitted = append(emitted, inc)
			mu.Unlock()
			return nil
		},
	})

	for idx, ev := range spec.Events {
		src := strings.TrimSpace(ev.TriggerSource)
		if src == "" {
			src = "cloudevent"
		}
		if err := corr.Submit(ctx, corrSpec, correlate.Event{
			PolicyNamespace:   auto.Namespace,
			PolicyName:        auto.Name,
			TriggerSource:     src,
			Signature:         ev.Signature,
			ResourceNamespace: ev.ResourceNamespace,
			ResourceKind:      ev.ResourceKind,
			ResourceName:      ev.ResourceName,
			OwnerRef:          ev.OwnerRef,
			DedupeKey:         ev.DedupeKey,
			Summary:           ev.Summary,
			Payload:           ev.Payload,
			ObservedAt:        baseTime.Add(time.Duration(idx) * 10 * time.Millisecond),
		}); err != nil {
			return nil, nil, fmt.Errorf("eval: submit correlation event %d: %w", idx, err)
		}
	}

	if err := corr.Flush(ctx); err != nil {
		return nil, nil, fmt.Errorf("eval: flush correlator: %w", err)
	}
	corr.Wait()

	mu.Lock()
	incidents := append([]correlate.CorrelatedIncident(nil), emitted...)
	mu.Unlock()

	rep := &CorrelationReport{
		SubmittedEvents:  len(spec.Events),
		EmittedIncidents: len(incidents),
	}
	if len(incidents) == 0 {
		return rep, nil, nil
	}
	inc := incidents[0]
	rep.GroupID = inc.GroupID
	rep.GroupBy = inc.GroupBy
	rep.AbsorbedCount = inc.AbsorbedCount
	rep.AffectedWorkloads = append([]string(nil), inc.AffectedWorkloads...)
	rep.Summary = inc.Summary
	return rep, &inc, nil
}

func attachCorrelationToRun(runObj *faberv1beta1.AutomationRun, inc *correlate.CorrelatedIncident) error {
	if runObj == nil || inc == nil {
		return nil
	}

	inputMap := map[string]any{}
	if runObj.Spec.Input != nil && len(runObj.Spec.Input.Raw) > 0 {
		if err := json.Unmarshal(runObj.Spec.Input.Raw, &inputMap); err != nil {
			inputMap = map[string]any{}
		}
	}
	inputMap["correlation"] = map[string]any{
		"groupId":           inc.GroupID,
		"groupBy":           inc.GroupBy,
		"absorbedCount":     inc.AbsorbedCount,
		"affectedWorkloads": append([]string(nil), inc.AffectedWorkloads...),
		"summary":           inc.Summary,
	}
	raw, err := json.Marshal(inputMap)
	if err != nil {
		return fmt.Errorf("eval: marshal correlated input: %w", err)
	}
	runObj.Spec.Input.Raw = raw
	return nil
}

func evaluateV150Assertions(want CaseAssertions, rep *CaseReport, add func(name string, ok bool, msg string)) {
	if want.ExpectLearningPROpened != nil {
		wantOpened := *want.ExpectLearningPROpened
		if rep.Learning == nil {
			add("expectLearningPrOpened", false, fmt.Sprintf("learning eval did not run, want prOpened=%t", wantOpened))
		} else {
			ok := rep.Learning.PROpened == wantOpened
			msg := fmt.Sprintf("learningPrOpened=%t (pr=#%d)", rep.Learning.PROpened, rep.Learning.PRNumber)
			if !ok {
				msg = fmt.Sprintf("got learningPrOpened=%t, want %t (reason=%q)", rep.Learning.PROpened, wantOpened, rep.Learning.Reason)
			}
			add("expectLearningPrOpened", ok, msg)
		}
	}

	if strings.TrimSpace(want.ExpectedLearningBranch) != "" {
		wantBranch := strings.TrimSpace(want.ExpectedLearningBranch)
		gotBranch := ""
		if rep.Learning != nil {
			gotBranch = rep.Learning.Branch
		}
		ok := gotBranch == wantBranch
		msg := fmt.Sprintf("learningBranch=%s", gotBranch)
		if !ok {
			msg = fmt.Sprintf("got learningBranch=%q, want %q", gotBranch, wantBranch)
		}
		add("expectedLearningBranch", ok, msg)
	}

	if strings.TrimSpace(want.ExpectedLearningRulesFile) != "" {
		wantFile := strings.TrimSpace(want.ExpectedLearningRulesFile)
		gotFile := ""
		if rep.Learning != nil {
			gotFile = rep.Learning.RulesFile
		}
		ok := gotFile == wantFile
		msg := fmt.Sprintf("learningRulesFile=%s", gotFile)
		if !ok {
			msg = fmt.Sprintf("got learningRulesFile=%q, want %q", gotFile, wantFile)
		}
		add("expectedLearningRulesFile", ok, msg)
	}

	if want.ExpectedLearningAddedRules != nil {
		wantAdded := *want.ExpectedLearningAddedRules
		if rep.Learning == nil {
			add("expectedLearningAddedRules", false, fmt.Sprintf("learning eval did not run, want addedRules=%d", wantAdded))
		} else {
			ok := rep.Learning.AddedRules == wantAdded
			msg := fmt.Sprintf("learningAddedRules=%d", rep.Learning.AddedRules)
			if !ok {
				msg = fmt.Sprintf("got learningAddedRules=%d, want %d", rep.Learning.AddedRules, wantAdded)
			}
			add("expectedLearningAddedRules", ok, msg)
		}
	}

	if want.ExpectedLearningConsumedSignals != nil {
		wantConsumed := *want.ExpectedLearningConsumedSignals
		if rep.Learning == nil {
			add("expectedLearningConsumedSignals", false, fmt.Sprintf("learning eval did not run, want consumedSignals=%d", wantConsumed))
		} else {
			ok := rep.Learning.ConsumedSignals == wantConsumed
			msg := fmt.Sprintf("learningConsumedSignals=%d", rep.Learning.ConsumedSignals)
			if !ok {
				msg = fmt.Sprintf("got learningConsumedSignals=%d, want %d", rep.Learning.ConsumedSignals, wantConsumed)
			}
			add("expectedLearningConsumedSignals", ok, msg)
		}
	}

	if want.ExpectedLearningRemainingUnconsumed != nil {
		wantRemaining := *want.ExpectedLearningRemainingUnconsumed
		if rep.Learning == nil {
			add("expectedLearningRemainingUnconsumed", false, fmt.Sprintf("learning eval did not run, want remainingUnconsumed=%d", wantRemaining))
		} else {
			ok := rep.Learning.RemainingUnconsumed == wantRemaining
			msg := fmt.Sprintf("learningRemainingUnconsumed=%d", rep.Learning.RemainingUnconsumed)
			if !ok {
				msg = fmt.Sprintf("got learningRemainingUnconsumed=%d, want %d", rep.Learning.RemainingUnconsumed, wantRemaining)
			}
			add("expectedLearningRemainingUnconsumed", ok, msg)
		}
	}

	for idx, substr := range want.ExpectLearningRulesContains {
		label := fmt.Sprintf("expectLearningRulesContains[%d]", idx)
		if rep.Learning == nil {
			add(label, false, fmt.Sprintf("learning eval did not run, missing %q", substr))
			continue
		}
		ok := strings.Contains(rep.Learning.RulesMarkdown, substr)
		msg := fmt.Sprintf("rulesMarkdown contains %q", substr)
		if !ok {
			msg = fmt.Sprintf("rulesMarkdown does not contain %q:\n%s", substr, rep.Learning.RulesMarkdown)
		}
		add(label, ok, msg)
	}

	if want.ExpectLearningCooldownBlocked != nil {
		wantBlocked := *want.ExpectLearningCooldownBlocked
		if rep.Learning == nil {
			add("expectLearningCooldownBlocked", false, fmt.Sprintf("learning eval did not run, want cooldownBlocked=%t", wantBlocked))
		} else {
			ok := rep.Learning.CooldownBlocked == wantBlocked
			msg := fmt.Sprintf("learningCooldownBlocked=%t (%s)", rep.Learning.CooldownBlocked, rep.Learning.CooldownBlockReason)
			if !ok {
				msg = fmt.Sprintf("got learningCooldownBlocked=%t (reason=%q), want %t", rep.Learning.CooldownBlocked, rep.Learning.CooldownBlockReason, wantBlocked)
			}
			add("expectLearningCooldownBlocked", ok, msg)
		}
	}

	if want.ExpectedCorrelatedIncidents != nil {
		wantInc := *want.ExpectedCorrelatedIncidents
		if rep.Correlation == nil {
			add("expectedCorrelatedIncidents", false, fmt.Sprintf("correlation eval did not run, want emittedIncidents=%d", wantInc))
		} else {
			ok := rep.Correlation.EmittedIncidents == wantInc
			msg := fmt.Sprintf("correlatedIncidents=%d", rep.Correlation.EmittedIncidents)
			if !ok {
				msg = fmt.Sprintf("got correlatedIncidents=%d, want %d", rep.Correlation.EmittedIncidents, wantInc)
			}
			add("expectedCorrelatedIncidents", ok, msg)
		}
	}

	if want.ExpectedCorrelatedAbsorbed != nil {
		wantAbs := *want.ExpectedCorrelatedAbsorbed
		if rep.Correlation == nil {
			add("expectedCorrelatedAbsorbed", false, fmt.Sprintf("correlation eval did not run, want absorbedCount=%d", wantAbs))
		} else {
			ok := rep.Correlation.AbsorbedCount == wantAbs
			msg := fmt.Sprintf("correlatedAbsorbed=%d", rep.Correlation.AbsorbedCount)
			if !ok {
				msg = fmt.Sprintf("got correlatedAbsorbed=%d, want %d", rep.Correlation.AbsorbedCount, wantAbs)
			}
			add("expectedCorrelatedAbsorbed", ok, msg)
		}
	}

	if want.ExpectedCorrelatedWorkloads != nil {
		wantWL := *want.ExpectedCorrelatedWorkloads
		if rep.Correlation == nil {
			add("expectedCorrelatedWorkloads", false, fmt.Sprintf("correlation eval did not run, want affectedWorkloads=%d", wantWL))
		} else {
			gotWL := len(rep.Correlation.AffectedWorkloads)
			ok := gotWL == wantWL
			msg := fmt.Sprintf("correlatedWorkloads=%d", gotWL)
			if !ok {
				msg = fmt.Sprintf("got correlatedWorkloads=%d (%v), want %d", gotWL, rep.Correlation.AffectedWorkloads, wantWL)
			}
			add("expectedCorrelatedWorkloads", ok, msg)
		}
	}

	if want.ExpectCorrelationContextInPrompt != nil {
		wantInPrompt := *want.ExpectCorrelationContextInPrompt
		if rep.Correlation == nil {
			add("expectCorrelationContextInPrompt", false, fmt.Sprintf("correlation eval did not run, want contextInPrompt=%t", wantInPrompt))
		} else {
			ok := rep.Correlation.ContextInPrompt == wantInPrompt
			msg := fmt.Sprintf("correlationContextInPrompt=%t", rep.Correlation.ContextInPrompt)
			if !ok {
				msg = fmt.Sprintf("got correlationContextInPrompt=%t, want %t", rep.Correlation.ContextInPrompt, wantInPrompt)
			}
			add("expectCorrelationContextInPrompt", ok, msg)
		}
	}
}
