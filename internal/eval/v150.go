package eval

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	faberv1alpha1 "github.com/faberops/faber/api/v1alpha1"
	"github.com/faberops/faber/internal/engine/sandbox"
	"github.com/faberops/faber/internal/observability"
	"github.com/faberops/faber/internal/operator/correlate"
	"github.com/faberops/faber/internal/operator/forge"
	"github.com/faberops/faber/internal/operator/learning"
	"github.com/faberops/faber/internal/store"
)

type evalLearningForge struct {
	mu       sync.Mutex
	files    map[string][]byte
	prInfo   map[int]forge.PRInfo
	reviews  map[int][]forge.PRReviewFeedback
	comments map[int][]forge.PRReviewFeedback
	syncReqs []forge.SyncPRRequest
	nextPR   int32
}

var (
	_ forge.Forge      = (*evalLearningForge)(nil)
	_ forge.FileReader = (*evalLearningForge)(nil)
)

func (f *evalLearningForge) Provider() faberv1alpha1.ForgeProvider {
	return faberv1alpha1.ForgeProviderGitHub
}

func (f *evalLearningForge) FetchFile(_ context.Context, _ string, path string) ([]byte, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	raw, ok := f.files[path]
	if !ok {
		return nil, false, nil
	}
	return append([]byte(nil), raw...), true, nil
}

func (f *evalLearningForge) FetchRepoBundle(_ context.Context, _ string, _ []string) (*sandbox.RepoBundle, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	files := make(map[string][]byte, len(f.files))
	for k, v := range f.files {
		files[k] = append([]byte(nil), v...)
	}
	return &sandbox.RepoBundle{Files: files}, nil
}

func (f *evalLearningForge) SyncPullRequest(_ context.Context, req forge.SyncPRRequest) (*forge.SyncPRResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.syncReqs = append(f.syncReqs, req)
	if f.nextPR == 0 {
		f.nextPR = 101
	} else {
		f.nextPR++
	}
	prNum := f.nextPR
	if req.Diff != nil {
		for _, add := range req.Diff.Additions {
			f.files[add.Path] = append([]byte(nil), add.Content...)
		}
	}
	branch := req.BranchPrefix + req.PolicyName + "/" + req.DedupeKey
	return &forge.SyncPRResult{
		Status: &faberv1alpha1.PullRequestStatus{
			Number: prNum,
			URL:    fmt.Sprintf("https://github.com/%s/%s/pull/%d", req.Owner, req.Repo, prNum),
			Branch: branch,
			State:  faberv1alpha1.PullRequestStateOpen,
		},
		Action: observability.PRActionOpened,
	}, nil
}

func (f *evalLearningForge) GetPullRequestInfo(_ context.Context, prNumber int) (*forge.PRInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	info, ok := f.prInfo[prNumber]
	if !ok {
		return &forge.PRInfo{State: faberv1alpha1.PullRequestStateOpen}, nil
	}
	return &info, nil
}

func (f *evalLearningForge) ListPullRequestReviews(_ context.Context, prNumber int) ([]forge.PRReviewFeedback, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]forge.PRReviewFeedback(nil), f.reviews[prNumber]...), nil
}

func (f *evalLearningForge) ListPullRequestReviewComments(_ context.Context, prNumber int) ([]forge.PRReviewFeedback, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]forge.PRReviewFeedback(nil), f.comments[prNumber]...), nil
}

func (f *evalLearningForge) ClosePullRequestWithComment(context.Context, int, string) error {
	return nil
}

func runLearningEvalCase(ctx context.Context, c Case, opts RunOptions, nowFn func() time.Time, start time.Time) (rep *CaseReport, err error) {
	spec := c.LearningEval

	repo, err := resolveCaseRepository(c, opts)
	if err != nil {
		return nil, err
	}
	if repo == nil {
		ns := strings.TrimSpace(spec.RepoNamespace)
		if ns == "" {
			ns = "faber"
		}
		name := strings.TrimSpace(spec.RepoName)
		if name == "" {
			name = "home-ops"
		}
		repo = &faberv1alpha1.GitOpsRepository{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: ns,
			},
			Spec: faberv1alpha1.GitOpsRepositorySpec{
				Forge: &faberv1alpha1.ForgeConfig{
					Provider:      faberv1alpha1.ForgeProviderGitHub,
					Owner:         "faberops",
					Repo:          name,
					DefaultBranch: "main",
					BranchPrefix:  "agent/",
				},
			},
		}
	}
	if ns := strings.TrimSpace(spec.RepoNamespace); ns != "" {
		repo.Namespace = ns
	}
	if repo.Namespace == "" {
		repo.Namespace = "faber"
	}
	if name := strings.TrimSpace(spec.RepoName); name != "" {
		repo.Name = name
	}

	learningEnabled := true
	rulesFile := strings.TrimSpace(spec.RulesFile)
	if rulesFile == "" {
		rulesFile = faberv1alpha1.DefaultLearningRulesFile
	}
	cooldownDur := faberv1alpha1.DefaultLearningCooldown
	if rawCooldown := strings.TrimSpace(spec.Cooldown); rawCooldown != "" {
		parsed, parseErr := time.ParseDuration(rawCooldown)
		if parseErr != nil {
			return nil, fmt.Errorf("eval: case %q invalid learningEval.cooldown %q: %w", c.Name, rawCooldown, parseErr)
		}
		cooldownDur = parsed
	}
	draftVal := true
	if spec.Draft != nil {
		draftVal = *spec.Draft
	}
	repo.Spec.Learning = &faberv1alpha1.LearningConfig{
		Enabled:    &learningEnabled,
		RulesFile:  rulesFile,
		Cooldown:   &metav1.Duration{Duration: cooldownDur},
		MinSignals: spec.MinSignals,
		MaxRules:   spec.MaxRules,
		Draft:      &draftVal,
		PRLabels:   append([]string(nil), spec.PRLabels...),
	}

	tmpDir, err := os.MkdirTemp("", "faber-eval-learning-*")
	if err != nil {
		return nil, fmt.Errorf("eval: create temp sqlite dir: %w", err)
	}
	defer func() {
		if rmErr := os.RemoveAll(tmpDir); rmErr != nil && err == nil {
			err = fmt.Errorf("eval: remove temp sqlite dir: %w", rmErr)
		}
	}()

	st, err := store.OpenSQLite(ctx, store.SQLiteOptions{Path: filepath.Join(tmpDir, "eval-learning.db")})
	if err != nil {
		return nil, fmt.Errorf("eval: open sqlite store: %w", err)
	}
	defer func() {
		if closeErr := st.Close(); closeErr != nil && err == nil {
			err = fmt.Errorf("eval: close sqlite store: %w", closeErr)
		}
	}()

	baseTime := nowFn().UTC()
	if baseTime.IsZero() {
		baseTime = time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	}
	currentTime := baseTime
	evalNow := func() time.Time { return currentTime }

	mockForge := &evalLearningForge{
		files:    make(map[string][]byte),
		prInfo:   make(map[int]forge.PRInfo),
		reviews:  make(map[int][]forge.PRReviewFeedback),
		comments: make(map[int][]forge.PRReviewFeedback),
	}
	if spec.ExistingRules != "" {
		mockForge.files[rulesFile] = []byte(spec.ExistingRules)
	}

	scheme := runtime.NewScheme()
	if err := faberv1alpha1.AddToScheme(scheme); err != nil {
		return nil, fmt.Errorf("eval: register faber scheme: %w", err)
	}
	objs := []client.Object{repo}
	seenPolicies := make(map[string]struct{})
	seenPRRuns := make(map[int]struct{})

	for idx, rev := range spec.PRReviews {
		prNum := rev.PRNumber
		if prNum <= 0 {
			prNum = idx + 1
		}
		polName := strings.TrimSpace(rev.PolicyName)
		if polName == "" {
			polName = "ops-hygiene"
		}
		if _, exists := seenPolicies[polName]; !exists {
			seenPolicies[polName] = struct{}{}
			objs = append(objs, &faberv1alpha1.MaintenancePolicy{
				ObjectMeta: metav1.ObjectMeta{
					Name:      polName,
					Namespace: repo.Namespace,
				},
				Spec: faberv1alpha1.MaintenancePolicySpec{
					RepositoryRef: faberv1alpha1.LocalObjectRef{Name: repo.Name},
					SystemPrompt:  "Eval policy for active learning PR review replay.",
				},
			})
		}

		headSHA := strings.TrimSpace(rev.HeadCommitSHA)
		if headSHA == "" {
			headSHA = fmt.Sprintf("evalsha%04d", prNum)
		}
		branch := strings.TrimSpace(rev.Branch)
		if branch == "" {
			branch = fmt.Sprintf("agent/%s/pr-%d", polName, prNum)
		}
		if _, exists := seenPRRuns[prNum]; !exists {
			seenPRRuns[prNum] = struct{}{}
			runID := strings.TrimSpace(rev.RunID)
			if runID == "" {
				runID = fmt.Sprintf("eval-pr-run-%d", prNum)
			}
			if createErr := st.CreateRun(ctx, &store.Run{
				ID:          runID,
				Namespace:   repo.Namespace,
				Name:        runID,
				PolicyName:  polName,
				RepoName:    repo.Name,
				Phase:       string(faberv1alpha1.RunPhaseSucceeded),
				PRNumber:    prNum,
				PRState:     string(faberv1alpha1.PullRequestStateOpen),
				PRBranch:    branch,
				PRCommitSHA: headSHA,
				StartedAt:   baseTime.Add(-time.Hour),
			}); createErr != nil {
				return nil, fmt.Errorf("eval: seed PR #%d run: %w", prNum, createErr)
			}
			mockForge.prInfo[prNum] = forge.PRInfo{
				State:   faberv1alpha1.PullRequestStateOpen,
				HeadRef: branch,
				HeadSHA: headSHA,
			}
		}

		state := strings.TrimSpace(rev.State)
		if state == "" {
			state = "CHANGES_REQUESTED"
		}
		reviewID := rev.ReviewID
		if reviewID <= 0 {
			reviewID = int64(500 + idx)
		}
		author := strings.TrimSpace(rev.Author)
		if author == "" {
			author = "reviewer"
		}
		fb := forge.PRReviewFeedback{
			ReviewID:      reviewID,
			Author:        author,
			State:         state,
			Body:          rev.Body,
			Path:          rev.Path,
			HeadCommitSHA: headSHA,
			SubmittedAt:   baseTime.Add(-30*time.Minute + time.Duration(idx)*time.Second),
		}
		mockForge.reviews[prNum] = append(mockForge.reviews[prNum], fb)
	}

	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build()
	discardLogger := slog.New(slog.NewTextHandler(io.Discard, nil))
	forgeFactory := func(context.Context, *faberv1alpha1.GitOpsRepository) (forge.Forge, error) {
		return mockForge, nil
	}

	if len(spec.PRReviews) > 0 {
		syncer, syncErr := forge.NewPRFeedbackSyncer(forge.PRFeedbackSyncerConfig{
			Store:           st,
			K8sClient:       k8sClient,
			ForgeFactory:    forgeFactory,
			LearningEnabled: true,
			Logger:          discardLogger,
			Now:             evalNow,
		})
		if syncErr != nil {
			return nil, fmt.Errorf("eval: init PRFeedbackSyncer: %w", syncErr)
		}
		if err := syncer.SyncOnce(ctx); err != nil {
			return nil, fmt.Errorf("eval: replay PR review feedback: %w", err)
		}
	}

	for idx, rej := range spec.HITLRejections {
		polName := strings.TrimSpace(rej.PolicyName)
		if polName == "" {
			polName = "ops-hygiene"
		}
		runID := strings.TrimSpace(rej.RunID)
		if runID == "" {
			runID = fmt.Sprintf("eval-hitl-run-%d", idx+1)
		}
		actor := strings.TrimSpace(rej.Actor)
		if actor == "" {
			actor = "operator"
		}
		comment := strings.TrimSpace(rej.Comment)
		sig := &store.LearningSignal{
			ID:            fmt.Sprintf("eval-hitl-sig-%d", idx+1),
			RepoNamespace: repo.Namespace,
			RepoName:      repo.Name,
			PolicyName:    polName,
			RunID:         runID,
			Source:        store.LearningSignalSourceHITLRejection,
			Actor:         actor,
			Summary:       fmt.Sprintf("HITL approval rejected for policy %s", polName),
			RuleCandidate: comment,
			Fingerprint:   evalLearningFingerprint(store.LearningSignalSourceHITLRejection, repo.Namespace, repo.Name, runID, comment, strconv.Itoa(idx)),
			CreatedAt:     baseTime.Add(time.Duration(idx+1) * time.Second),
		}
		if _, recErr := st.RecordLearningSignal(ctx, sig); recErr != nil {
			return nil, fmt.Errorf("eval: record HITL rejection signal %d: %w", idx, recErr)
		}
	}

	svc, err := learning.NewService(learning.ServiceConfig{
		Store:           st,
		K8sReader:       k8sClient,
		ForgeFactory:    forgeFactory,
		LearningEnabled: true,
		Logger:          discardLogger,
		Now:             evalNow,
	})
	if err != nil {
		return nil, fmt.Errorf("eval: init learning service: %w", err)
	}

	res, err := svc.ProposeForRepository(ctx, learning.ProposeRequest{
		RepoNamespace: repo.Namespace,
		RepoName:      repo.Name,
		Force:         false,
	})
	if err != nil {
		return nil, fmt.Errorf("eval: propose learning rules: %w", err)
	}

	allSignals, err := st.ListLearningSignals(ctx, store.LearningSignalFilter{
		RepoNamespace: repo.Namespace,
		RepoName:      repo.Name,
		Limit:         500,
	})
	if err != nil {
		return nil, fmt.Errorf("eval: list learning signals: %w", err)
	}
	unconsumedAfter, err := st.ListLearningSignals(ctx, store.LearningSignalFilter{
		RepoNamespace:  repo.Namespace,
		RepoName:       repo.Name,
		UnconsumedOnly: true,
		Limit:          500,
	})
	if err != nil {
		return nil, fmt.Errorf("eval: list unconsumed learning signals: %w", err)
	}

	lrep := &LearningReport{
		Status:              res.Status,
		Reason:              res.Reason,
		RulesFile:           rulesFile,
		TotalSignals:        len(allSignals),
		ConsumedSignals:     len(allSignals) - len(unconsumedAfter),
		RemainingUnconsumed: len(unconsumedAfter),
	}

	mockForge.mu.Lock()
	syncCountAfterFirst := len(mockForge.syncReqs)
	if syncCountAfterFirst > 0 {
		lastReq := mockForge.syncReqs[syncCountAfterFirst-1]
		lrep.PROpened = true
		lrep.Branch = lastReq.BranchPrefix + lastReq.PolicyName + "/" + lastReq.DedupeKey
		if lastReq.Diff != nil {
			lrep.AddedRules = lastReq.Diff.ChangedLines
			if len(lastReq.Diff.Additions) > 0 {
				lrep.RulesFile = lastReq.Diff.Additions[0].Path
				lrep.RulesMarkdown = string(lastReq.Diff.Additions[0].Content)
			}
		}
	}
	mockForge.mu.Unlock()

	if res.Proposal != nil {
		lrep.PRNumber = res.Proposal.PRNumber
		if lrep.RulesMarkdown == "" {
			lrep.RulesMarkdown = res.Proposal.RulesMarkdown
		}
	}

	if spec.CheckCooldownBlock {
		lrep.CooldownChecked = true
		if spec.PostCooldownSignal != nil {
			polName := strings.TrimSpace(spec.PostCooldownSignal.PolicyName)
			if polName == "" {
				polName = "ops-hygiene"
			}
			runID := strings.TrimSpace(spec.PostCooldownSignal.RunID)
			if runID == "" {
				runID = "eval-post-cooldown-run"
			}
			actor := strings.TrimSpace(spec.PostCooldownSignal.Actor)
			if actor == "" {
				actor = "operator"
			}
			comment := strings.TrimSpace(spec.PostCooldownSignal.Comment)
			if _, recErr := st.RecordLearningSignal(ctx, &store.LearningSignal{
				ID:            "eval-post-cooldown-sig",
				RepoNamespace: repo.Namespace,
				RepoName:      repo.Name,
				PolicyName:    polName,
				RunID:         runID,
				Source:        store.LearningSignalSourceHITLRejection,
				Actor:         actor,
				Summary:       "Post-proposal HITL rejection to verify cooldown",
				RuleCandidate: comment,
				Fingerprint:   evalLearningFingerprint("post_cooldown", repo.Namespace, repo.Name, runID, comment),
				CreatedAt:     baseTime.Add(30 * time.Second),
			}); recErr != nil {
				return nil, fmt.Errorf("eval: record post-cooldown signal: %w", recErr)
			}
		}
		currentTime = baseTime.Add(time.Minute)
		res2, err2 := svc.ProposeForRepository(ctx, learning.ProposeRequest{
			RepoNamespace: repo.Namespace,
			RepoName:      repo.Name,
			Force:         false,
		})
		if err2 != nil {
			return nil, fmt.Errorf("eval: second learning proposal cooldown check: %w", err2)
		}
		mockForge.mu.Lock()
		syncCountAfterSecond := len(mockForge.syncReqs)
		mockForge.mu.Unlock()
		lrep.CooldownBlockReason = res2.Reason
		lrep.CooldownBlocked = res2.Status == "noop" &&
			strings.Contains(strings.ToLower(res2.Reason), "cooldown") &&
			syncCountAfterSecond == syncCountAfterFirst
	}

	mockForge.mu.Lock()
	lrep.SyncPRCalls = len(mockForge.syncReqs)
	mockForge.mu.Unlock()

	model := strings.TrimSpace(opts.Model)
	if model == "" {
		model = "offline-learning"
	}
	actionName := "noop"
	if lrep.PROpened {
		actionName = "open_pr"
	}
	outBytes, marshalErr := json.Marshal(map[string]any{
		"action":          actionName,
		"status":          lrep.Status,
		"branch":          lrep.Branch,
		"rulesFile":       lrep.RulesFile,
		"addedRules":      lrep.AddedRules,
		"consumedSignals": lrep.ConsumedSignals,
		"cooldownBlocked": lrep.CooldownBlocked,
	})
	if marshalErr != nil {
		outBytes = []byte(`{"action":"open_pr"}`)
	}

	policyName := "active-learning"
	if c.Policy != nil && strings.TrimSpace(c.Policy.Name) != "" {
		policyName = c.Policy.Name
	}

	rep = &CaseReport{
		Name:        c.Name,
		Description: c.Description,
		PolicyName:  policyName,
		Model:       model,
		LiveMode:    strings.TrimSpace(opts.LiveEndpoint) != "",
		Phase:       faberv1alpha1.RunPhaseSucceeded,
		Action:      actionName,
		Steps:       0,
		CostUSD:     0,
		DurationMs:  nowFn().Sub(start).Milliseconds(),
		Learning:    lrep,
		Output:      outBytes,
	}
	evaluateAssertions(c.Assertions, rep, nil)
	return rep, nil
}

func runCorrelationBurst(
	ctx context.Context,
	pol *faberv1alpha1.MaintenancePolicy,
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
			PolicyNamespace:   pol.Namespace,
			PolicyName:        pol.Name,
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

func attachCorrelationToRun(runObj *faberv1alpha1.RemediationRun, inc *correlate.CorrelatedIncident) error {
	if runObj == nil || inc == nil {
		return nil
	}
	status := &faberv1alpha1.CorrelationStatus{
		GroupID:           inc.GroupID,
		GroupBy:           inc.GroupBy,
		AbsorbedCount:     int32(max(0, inc.AbsorbedCount)), // #nosec G115 -- bounded by correlation eval burst size
		AffectedWorkloads: append([]string(nil), inc.AffectedWorkloads...),
		Summary:           inc.Summary,
	}
	if !inc.WindowStartedAt.IsZero() {
		started := metav1.NewTime(inc.WindowStartedAt.UTC())
		status.WindowStartedAt = &started
	}
	if !inc.WindowClosedAt.IsZero() {
		closed := metav1.NewTime(inc.WindowClosedAt.UTC())
		status.WindowClosedAt = &closed
	}
	runObj.Status.Correlation = status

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
			add("expectedCorrelatedWorkloads", false, fmt.Sprintf("correlation eval did not run, want workloads=%d", wantWL))
		} else {
			gotWL := len(rep.Correlation.AffectedWorkloads)
			ok := gotWL == wantWL
			msg := fmt.Sprintf("correlatedWorkloads=%d", gotWL)
			if !ok {
				msg = fmt.Sprintf("got correlatedWorkloads=%d, want %d", gotWL, wantWL)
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

func evalLearningFingerprint(parts ...string) string {
	sum := sha256.Sum256([]byte(strings.Join(parts, "|")))
	return hex.EncodeToString(sum[:16])
}
