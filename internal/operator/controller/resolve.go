package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/engine/governor"
	"github.com/faberops/faber/internal/operator/action"
	"github.com/faberops/faber/internal/operator/effective"
	"github.com/faberops/faber/internal/operator/trust"
)

const (
	reasonCrossNamespaceRefDenied = "CrossNamespaceRefDenied"
	reasonNamespaceNotWatched     = "NamespaceNotWatched"
)

type crossNamespaceRefError struct {
	msg string
}

func (e *crossNamespaceRefError) Error() string {
	return e.msg
}

type targetClusterNotFoundError struct {
	msg string
}

func (e *targetClusterNotFoundError) Error() string {
	return e.msg
}

type targetClusterNotReadyError struct {
	msg string
}

func (e *targetClusterNotReadyError) Error() string {
	return e.msg
}

// ResolveOptions carries dynamic runtime inputs for resolving an Automation
// into its version-agnostic EffectiveAutomation representation.
type ResolveOptions struct {
	Now                       time.Time
	GlobalKillSwitch          bool
	ActionsInLastHour         int32
	ActionsInLastDay          int32
	CostUSDLastDay            float64
	RequireTargetClusterReady bool
}

// ResolvedAutomation bundles the v1beta1 resources loaded for an Automation
// together with the validated EffectiveAutomation runtime seam.
type ResolvedAutomation struct {
	Automation     *faberv1beta1.Automation
	Playbook       *faberv1beta1.Playbook
	Connectors     []faberv1beta1.Connector
	LLMConnector   *faberv1beta1.Connector
	Repositories   []faberv1beta1.Repository
	PrimaryRepo    *faberv1beta1.Repository
	TargetClusters []faberv1beta1.TargetCluster
	TrustPolicy    *faberv1beta1.TrustPolicy
	Effective      *effective.EffectiveAutomation
}

// ResolveAutomation loads the Playbook, Connectors, Repositories, TargetClusters,
// and governing TrustPolicy for auto in auto.Namespace and builds the canonical
// EffectiveAutomation via effective.BuildFromV1Beta1.
func ResolveAutomation(
	ctx context.Context,
	reader client.Reader,
	auto *faberv1beta1.Automation,
	opts ResolveOptions,
) (*ResolvedAutomation, error) {
	if auto == nil {
		return nil, errors.New("controller: automation is required")
	}
	if reader == nil {
		return nil, errors.New("controller: kubernetes reader is required")
	}

	now := opts.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}

	pb, err := loadAutomationPlaybook(ctx, reader, auto)
	if err != nil {
		return nil, err
	}

	var connList faberv1beta1.ConnectorList
	if err := reader.List(ctx, &connList, client.InNamespace(auto.Namespace)); err != nil {
		return nil, fmt.Errorf("list Connectors in %s: %w", auto.Namespace, err)
	}
	connectors := connList.Items
	slices.SortFunc(connectors, func(a, b faberv1beta1.Connector) int {
		return strings.Compare(a.Name, b.Name)
	})

	repos := make([]faberv1beta1.Repository, 0, len(auto.Spec.RepositoryRefs))
	for _, ref := range auto.Spec.RepositoryRefs {
		name := strings.TrimSpace(ref.Name)
		if name == "" {
			continue
		}
		var repo faberv1beta1.Repository
		if err := reader.Get(ctx, types.NamespacedName{Namespace: auto.Namespace, Name: name}, &repo); err != nil {
			return nil, fmt.Errorf("load Repository %s/%s: %w", auto.Namespace, name, err)
		}
		repos = append(repos, repo)
	}

	targetClusters := make([]faberv1beta1.TargetCluster, 0, len(auto.Spec.TargetClusters))
	for _, ref := range auto.Spec.TargetClusters {
		name := strings.TrimSpace(ref.Name)
		if name == "" {
			continue
		}
		var tc faberv1beta1.TargetCluster
		if err := reader.Get(ctx, types.NamespacedName{Namespace: auto.Namespace, Name: name}, &tc); err != nil {
			if apierrors.IsNotFound(err) {
				return nil, &targetClusterNotFoundError{
					msg: fmt.Sprintf("referenced TargetCluster %s/%s not found", auto.Namespace, name),
				}
			}
			return nil, fmt.Errorf("load TargetCluster %s/%s: %w", auto.Namespace, name, err)
		}
		if opts.RequireTargetClusterReady && !tc.Status.Ready {
			return nil, &targetClusterNotReadyError{
				msg: fmt.Sprintf("referenced TargetCluster %s/%s is not ready", auto.Namespace, name),
			}
		}
		targetClusters = append(targetClusters, tc)
	}

	tp, err := trust.SelectMatchingPolicyForAutomation(ctx, reader, auto)
	if err != nil {
		return nil, err
	}

	eff, err := effective.BuildFromV1Beta1(effective.V1Beta1BuildInput{
		Now:               now,
		Automation:        auto,
		Playbook:          pb,
		Connectors:        connectors,
		Repositories:      repos,
		TrustPolicy:       tp,
		TargetClusters:    targetClusters,
		GlobalKillSwitch:  opts.GlobalKillSwitch,
		ActionsInLastHour: opts.ActionsInLastHour,
		ActionsInLastDay:  opts.ActionsInLastDay,
		CostUSDLastDay:    opts.CostUSDLastDay,
	})
	if err != nil {
		return nil, err
	}

	var llmConn *faberv1beta1.Connector
	if eff.Model.ConnectorName != "" {
		for i := range connectors {
			if connectors[i].Name == eff.Model.ConnectorName {
				cp := connectors[i]
				llmConn = &cp
				break
			}
		}
	}
	if llmConn != nil && eff.Model.Primary == "" && llmConn.Spec.Config != nil {
		if dm := strings.TrimSpace(llmConn.Spec.Config["defaultModel"]); dm != "" {
			eff.Model.Primary = dm
		}
	}

	var primaryRepo *faberv1beta1.Repository
	if len(repos) > 0 {
		cp := repos[0]
		primaryRepo = &cp
	}

	return &ResolvedAutomation{
		Automation:     auto,
		Playbook:       pb,
		Connectors:     connectors,
		LLMConnector:   llmConn,
		Repositories:   repos,
		PrimaryRepo:    primaryRepo,
		TargetClusters: targetClusters,
		TrustPolicy:    tp,
		Effective:      eff,
	}, nil
}

func loadAutomationPlaybook(
	ctx context.Context,
	reader client.Reader,
	auto *faberv1beta1.Automation,
) (*faberv1beta1.Playbook, error) {
	hasRef := auto.Spec.PlaybookRef != nil && strings.TrimSpace(auto.Spec.PlaybookRef.Name) != ""
	hasOCI := auto.Spec.Playbook != nil && strings.TrimSpace(auto.Spec.Playbook.OCI) != ""
	if hasRef == hasOCI {
		return nil, errors.New("exactly one of spec.playbookRef or spec.playbook.oci must be configured")
	}

	if hasRef {
		name := strings.TrimSpace(auto.Spec.PlaybookRef.Name)
		var pb faberv1beta1.Playbook
		if err := reader.Get(ctx, types.NamespacedName{Namespace: auto.Namespace, Name: name}, &pb); err != nil {
			return nil, fmt.Errorf("load Playbook %s/%s: %w", auto.Namespace, name, err)
		}
		return &pb, nil
	}

	// Look up a synced same-namespace Playbook matching spec.playbook.oci.
	targetOCI := strings.TrimSpace(auto.Spec.Playbook.OCI)
	var list faberv1beta1.PlaybookList
	if err := reader.List(ctx, &list, client.InNamespace(auto.Namespace)); err != nil {
		return nil, fmt.Errorf("list Playbooks in %s for OCI %q: %w", auto.Namespace, targetOCI, err)
	}
	for i := range list.Items {
		pb := &list.Items[i]
		if pb.Spec.Source != nil && strings.TrimSpace(pb.Spec.Source.OCI) == targetOCI {
			return pb.DeepCopy(), nil
		}
	}
	return nil, fmt.Errorf("no synced Playbook CR found in namespace %s matching spec.playbook.oci %q", auto.Namespace, targetOCI)
}

func limitsSpecFromV1Beta1(limits *faberv1beta1.RunLimits) governor.LimitsSpec {
	if limits == nil {
		return governor.LimitsSpec{}
	}
	spec := governor.LimitsSpec{
		MaxSteps:        limits.MaxSteps,
		MaxInputTokens:  limits.MaxInputTokens,
		MaxOutputTokens: limits.MaxOutputTokens,
		MaxCostUSD:      limits.MaxCostUSD,
		ToolOutputBytes: limits.ToolOutputBytes,
	}
	if limits.Timeout != nil {
		spec.Timeout = limits.Timeout.Duration
	}
	return spec
}

func limitsSpecFromEffective(limits effective.EffectiveLimits) governor.LimitsSpec {
	return governor.LimitsSpec{
		MaxSteps:        limits.MaxSteps,
		MaxInputTokens:  limits.MaxInputTokens,
		MaxOutputTokens: limits.MaxOutputTokens,
		MaxCostUSD:      limits.MaxCostUSD,
		Timeout:         limits.Timeout,
		ToolOutputBytes: limits.ToolOutputBytes,
	}
}

func validateRepositorySandboxNamespace(
	autoNamespace string,
	allowCrossNamespace bool,
	repo *faberv1beta1.Repository,
) error {
	if allowCrossNamespace || repo == nil || repo.Spec.Validator == nil || repo.Spec.Validator.SandboxTemplateRef == nil {
		return nil
	}
	if refNS := strings.TrimSpace(repo.Spec.Validator.SandboxTemplateRef.Namespace); refNS != "" && refNS != autoNamespace {
		return &crossNamespaceRefError{
			msg: fmt.Sprintf("cross-namespace validator.sandboxTemplateRef namespace %q denied for namespace %q", refNS, autoNamespace),
		}
	}
	return nil
}

func hasOpenPRPlaybookAction(pb *faberv1beta1.Playbook) bool {
	if pb == nil {
		return false
	}
	for _, act := range pb.Spec.Actions {
		switch act.Kind {
		case faberv1beta1.ActionKindOpenPR, faberv1beta1.ActionKindPushToPR, faberv1beta1.ActionKindCommentOnPR, faberv1beta1.ActionKindCreateIssue:
			return true
		}
	}
	return false
}

func resolveActionEarnedTrust(auto *faberv1beta1.Automation, actionName string) faberv1beta1.TrustLevel {
	if auto == nil {
		return faberv1beta1.TrustLevelHITL
	}
	needle := strings.TrimSpace(actionName)
	for _, st := range auto.Status.Trust {
		if strings.TrimSpace(st.Action) == needle && st.Earned.IsValid() {
			return st.Earned
		}
	}
	return faberv1beta1.TrustLevelHITL
}

func collectEgressHosts(connectors []faberv1beta1.Connector, repo *faberv1beta1.Repository) []string {
	var hosts []string
	addHost := func(raw string) {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			return
		}
		host := trimmed
		if parsed, err := url.Parse(trimmed); err == nil && strings.TrimSpace(parsed.Host) != "" {
			host = strings.TrimSpace(parsed.Host)
		}
		host = strings.ToLower(host)
		if host != "" && !slices.Contains(hosts, host) {
			hosts = append(hosts, host)
		}
	}

	if repo != nil && repo.Spec.Validator != nil && repo.Spec.Validator.Mode == faberv1beta1.ValidatorModeMirror {
		if ref := repo.Spec.Validator.MirrorConnectorRef; ref != nil {
			for _, c := range connectors {
				if c.Name == strings.TrimSpace(ref.Name) {
					addHost(c.Spec.URL)
					break
				}
			}
		}
	}
	slices.Sort(hosts)
	return hosts
}

func computeSHA256Digest(raw []byte) string {
	sum := sha256.Sum256(raw)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func resolveWebhookActionConfig(
	connectors []faberv1beta1.Connector,
	target string,
) (*action.WebhookActionConfig, *faberv1beta1.Connector) {
	trimmed := strings.TrimSpace(target)
	var chosen *faberv1beta1.Connector
	for i := range connectors {
		c := &connectors[i]
		if c.Spec.Type != faberv1beta1.ConnectorTypeWebhook {
			continue
		}
		if trimmed != "" && c.Name == trimmed {
			cp := *c
			chosen = &cp
			break
		}
		if trimmed == "" && c.Spec.Default && chosen == nil {
			cp := *c
			chosen = &cp
		}
	}
	if chosen == nil && trimmed != "" {
		for i := range connectors {
			c := &connectors[i]
			if c.Name == trimmed {
				cp := *c
				chosen = &cp
				break
			}
		}
	}
	if chosen != nil {
		cfg := &action.WebhookActionConfig{
			Enabled: true,
			URL:     strings.TrimSpace(chosen.Spec.URL),
		}
		if chosen.Spec.Config != nil {
			cfg.Method = strings.TrimSpace(chosen.Spec.Config["method"])
			cfg.CloudEventType = strings.TrimSpace(chosen.Spec.Config["cloudEventType"])
			cfg.HMACHeader = strings.TrimSpace(chosen.Spec.Config["hmacHeader"])
		}
		return cfg, chosen
	}
	if strings.HasPrefix(trimmed, "http://") || strings.HasPrefix(trimmed, "https://") {
		return &action.WebhookActionConfig{
			Enabled: true,
			URL:     trimmed,
		}, nil
	}
	return nil, nil
}

func resolvePostCheckConfig(
	pb *faberv1beta1.Playbook,
	act *faberv1beta1.PlaybookAction,
	connectors []faberv1beta1.Connector,
) (*action.PostCheckConfig, *faberv1beta1.SecretKeyRef, *faberv1beta1.SecretKeyRef) {
	if act == nil || act.Rollback == nil {
		return nil, nil, nil
	}
	rb := act.Rollback
	check := rb.PostCheck
	if check == nil && pb != nil && len(pb.Spec.PreChecks) > 0 {
		cp := pb.Spec.PreChecks[0]
		check = &cp
	}
	if check == nil {
		return nil, nil, nil
	}

	cfg := &action.PostCheckConfig{
		Enabled:   true,
		OnFailure: rb.OnFailure,
	}
	if rb.PostCheckDelay != nil && rb.PostCheckDelay.Duration > 0 {
		cfg.Delay = rb.PostCheckDelay.Duration
	}
	if rb.PostCheckTimeout != nil && rb.PostCheckTimeout.Duration > 0 {
		cfg.Timeout = rb.PostCheckTimeout.Duration
	}
	if check.Kubernetes != nil {
		cp := *check.Kubernetes
		cfg.Kubernetes = &cp
		return cfg, nil, nil
	}
	if check.Connector != nil {
		conn := findConnectorForPreCheck(connectors, check.Connector)
		if conn == nil {
			return nil, nil, nil
		}
		switch conn.Spec.Type {
		case faberv1beta1.ConnectorTypePrometheus:
			cfg.Prometheus = &action.PostCheckPrometheusProbe{
				URL:      strings.TrimSpace(conn.Spec.URL),
				Query:    strings.TrimSpace(check.Connector.Query),
				PassWhen: strings.TrimSpace(check.Connector.PassWhen),
			}
			return cfg, nil, conn.Spec.SecretRef
		default:
			method := "GET"
			if conn.Spec.Config != nil && strings.TrimSpace(conn.Spec.Config["method"]) != "" {
				method = strings.TrimSpace(conn.Spec.Config["method"])
			}
			probeURL := strings.TrimSpace(conn.Spec.URL)
			if pathSuffix := strings.TrimSpace(check.Connector.Query); pathSuffix != "" {
				if strings.HasPrefix(pathSuffix, "http://") || strings.HasPrefix(pathSuffix, "https://") {
					probeURL = pathSuffix
				} else {
					probeURL = strings.TrimRight(probeURL, "/") + "/" + strings.TrimLeft(pathSuffix, "/")
				}
			}
			cfg.HTTP = &action.PostCheckHTTPProbe{
				URL:      probeURL,
				Method:   method,
				PassWhen: strings.TrimSpace(check.Connector.PassWhen),
			}
			return cfg, conn.Spec.SecretRef, nil
		}
	}
	return nil, nil, nil
}

func findConnectorForPreCheck(
	connectors []faberv1beta1.Connector,
	pc *faberv1beta1.ConnectorPreCheck,
) *faberv1beta1.Connector {
	if pc == nil {
		return nil
	}
	if pc.ConnectorRef != nil && strings.TrimSpace(pc.ConnectorRef.Name) != "" {
		name := strings.TrimSpace(pc.ConnectorRef.Name)
		for i := range connectors {
			if connectors[i].Name == name {
				return &connectors[i]
			}
		}
	}
	for i := range connectors {
		if connectors[i].Spec.Type == pc.ConnectorType && connectors[i].Spec.Default {
			return &connectors[i]
		}
	}
	for i := range connectors {
		if connectors[i].Spec.Type == pc.ConnectorType {
			return &connectors[i]
		}
	}
	return nil
}

// DemoteAutomationTrustOnPRRevert immediately demotes earned trust on
// Automation.status.trust[] when a merged pull request is detected as reverted.
// It is wired to forge.PRFeedbackSyncerConfig.OnPRRevert.
func DemoteAutomationTrustOnPRRevert(
	ctx context.Context,
	k8sClient client.Client,
	nowFn func() time.Time,
	namespace, automationName string,
	prNumber int,
	detail string,
) error {
	if k8sClient == nil || strings.TrimSpace(namespace) == "" || strings.TrimSpace(automationName) == "" {
		return nil
	}
	msg := strings.TrimSpace(detail)
	if msg == "" {
		msg = fmt.Sprintf("PR #%d was reverted", prNumber)
	}
	return applyAutomationTrustDemotion(
		ctx,
		k8sClient,
		nowFn,
		namespace,
		automationName,
		nil,
		trust.DemotionTriggerRevert,
		msg,
	)
}

func applyAutomationTrustDemotion(
	ctx context.Context,
	k8sClient client.Client,
	nowFn func() time.Time,
	namespace, automationName string,
	actionNames []string,
	triggerKind trust.DemotionTrigger,
	detail string,
) error {
	if k8sClient == nil {
		return nil
	}
	if nowFn == nil {
		nowFn = time.Now
	}
	now := nowFn().UTC()

	for attempt := range 3 {
		var auto faberv1beta1.Automation
		if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: automationName}, &auto); err != nil {
			if apierrors.IsNotFound(err) {
				return nil
			}
			return fmt.Errorf("controller: load Automation %s/%s for trust demotion: %w", namespace, automationName, err)
		}

		tp, err := trust.SelectMatchingPolicyForAutomation(ctx, k8sClient, &auto)
		if err != nil {
			return err
		}
		var demotionPol *faberv1beta1.DemotionPolicy
		if tp != nil {
			demotionPol = tp.Spec.Demotion
		}

		targetNames := normalizeTargetActionNames(ctx, k8sClient, &auto, actionNames, triggerKind)
		if len(targetNames) == 0 {
			return nil
		}

		existingByName := make(map[string]int, len(auto.Status.Trust))
		for i := range auto.Status.Trust {
			existingByName[strings.TrimSpace(auto.Status.Trust[i].Action)] = i
		}

		changed := false
		var lastReason string
		for _, actName := range targetNames {
			idx, exists := existingByName[actName]
			curEarned := faberv1beta1.TrustLevelHITL
			if exists && auto.Status.Trust[idx].Earned.IsValid() {
				curEarned = auto.Status.Trust[idx].Earned
			}

			res := trust.EvaluateDemotion(trust.DemotionInput{
				CurrentEarned: curEarned,
				Trigger:       triggerKind,
				Policy:        demotionPol,
				Now:           now,
				Detail:        detail,
			})
			ts := metav1.NewTime(res.TransitionAt.UTC())

			if !exists {
				st := faberv1beta1.ActionTrustStatus{
					Action:            actName,
					Earned:            res.NewLevel,
					Effective:         res.NewLevel,
					RevertedCount:     1,
					PromotionEligible: false,
					Reason:            truncateTo(res.Reason, 512),
				}
				if res.Demoted {
					st.LastTransitionAt = &ts
				}
				auto.Status.Trust = append(auto.Status.Trust, st)
				existingByName[actName] = len(auto.Status.Trust) - 1
				changed = true
				lastReason = res.Reason
				continue
			}

			st := &auto.Status.Trust[idx]
			st.RevertedCount++
			st.PromotionEligible = false
			st.Reason = truncateTo(res.Reason, 512)
			if res.Demoted {
				st.Earned = res.NewLevel
				st.Effective = res.NewLevel
				st.LastTransitionAt = &ts
			}
			changed = true
			lastReason = res.Reason
		}

		if !changed {
			return nil
		}
		if lastReason != "" {
			auto.Status.TrustDecision = truncateTo(lastReason, 512)
		}

		if err := k8sClient.Status().Update(ctx, &auto); err != nil {
			if apierrors.IsConflict(err) && attempt < 2 {
				continue
			}
			return fmt.Errorf("controller: update Automation %s/%s demoted trust status: %w", namespace, automationName, err)
		}
		return nil
	}
	return nil
}

func normalizeTargetActionNames(
	ctx context.Context,
	reader client.Reader,
	auto *faberv1beta1.Automation,
	explicit []string,
	triggerKind trust.DemotionTrigger,
) []string {
	var out []string
	add := func(name string) {
		n := strings.TrimSpace(name)
		if n != "" && !slices.Contains(out, n) {
			out = append(out, n)
		}
	}
	for _, n := range explicit {
		add(n)
	}
	if len(out) > 0 {
		return out
	}

	if pb, err := loadAutomationPlaybook(ctx, reader, auto); err == nil && pb != nil {
		for _, act := range pb.Spec.Actions {
			if triggerKind == trust.DemotionTriggerRevert {
				if act.Kind == faberv1beta1.ActionKindOpenPR || act.Kind == faberv1beta1.ActionKindPushToPR {
					add(act.Name)
				}
			} else if act.Kind != faberv1beta1.ActionKindNotify {
				add(act.Name)
			}
		}
	}
	for _, st := range auto.Status.Trust {
		add(st.Action)
	}
	return out
}

// evaluateAutomationTrustStatuses computes per-action promotion metrics from
// verified AutomationRun.status.verification outcomes (never from memory) and
// computes the canonical trust decision summary for Automation.status.
func evaluateAutomationTrustStatuses(
	auto *faberv1beta1.Automation,
	pb *faberv1beta1.Playbook,
	tp *faberv1beta1.TrustPolicy,
	runs []faberv1beta1.AutomationRun,
	globalKillSwitch bool,
	now time.Time,
) ([]faberv1beta1.ActionTrustStatus, string) {
	if auto == nil || pb == nil {
		return nil, ""
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}

	existing := make(map[string]faberv1beta1.ActionTrustStatus, len(auto.Status.Trust))
	for _, st := range auto.Status.Trust {
		if name := strings.TrimSpace(st.Action); name != "" {
			existing[name] = st
		}
	}

	// Collect verification outcomes per action from AutomationRun.status.verification.
	// Promotion reads strictly from AutomationRun.status.verification and never from memory.
	outcomesByAction := make(map[string][]trust.VerificationOutcome)
	for i := range runs {
		run := &runs[i]
		if run.Spec.AutomationRef.Name != auto.Name || run.Status.Verification == nil {
			continue
		}
		checkedAt := now
		if run.Status.Verification.CheckedAt != nil && !run.Status.Verification.CheckedAt.IsZero() {
			checkedAt = run.Status.Verification.CheckedAt.UTC()
		} else if run.Status.FinishedAt != nil && !run.Status.FinishedAt.IsZero() {
			checkedAt = run.Status.FinishedAt.UTC()
		}
		vo := trust.VerificationOutcome{
			State:     run.Status.Verification.State,
			CheckedAt: checkedAt,
		}
		matchedAny := false
		for _, ar := range run.Status.ActionResults {
			if name := strings.TrimSpace(ar.ActionName); name != "" {
				outcomesByAction[name] = append(outcomesByAction[name], vo)
				matchedAny = true
			}
		}
		if !matchedAny && len(pb.Spec.Actions) == 1 {
			outcomesByAction[strings.TrimSpace(pb.Spec.Actions[0].Name)] = append(outcomesByAction[strings.TrimSpace(pb.Spec.Actions[0].Name)], vo)
		}
	}

	var criteria *faberv1beta1.PromotionCriteria
	if tp != nil {
		criteria = tp.Spec.Promotion
	}

	pbVerified := pb.Status.VerificationState.IsVerified()
	statuses := make([]faberv1beta1.ActionTrustStatus, 0, len(pb.Spec.Actions))
	var summaryDecision string
	var lowestEffRank = 99

	for _, act := range pb.Spec.Actions {
		name := strings.TrimSpace(act.Name)
		if name == "" {
			continue
		}
		prev, hasPrev := existing[name]
		curEarned := faberv1beta1.TrustLevelHITL
		if hasPrev && prev.Earned.IsValid() {
			curEarned = prev.Earned
		}

		ceiling := act.Ceiling
		if !pbVerified && ceiling.Rank() > faberv1beta1.TrustLevelHITL.Rank() {
			ceiling = faberv1beta1.TrustLevelHITL
		}

		promo := trust.EvaluatePromotion(trust.PromotionInput{
			Now:           now,
			CurrentEarned: curEarned,
			Ceiling:       ceiling,
			Criteria:      criteria,
			Outcomes:      outcomesByAction[name],
		})

		newEarned := curEarned
		var lastTransition *metav1.Time
		if hasPrev && prev.LastTransitionAt != nil {
			cp := *prev.LastTransitionAt
			lastTransition = &cp
		}
		reason := promo.Reason
		if promo.AutoPromote && promo.PromotedLevel != curEarned {
			newEarned = promo.PromotedLevel
			ts := metav1.NewTime(now.UTC())
			lastTransition = &ts
		} else if hasPrev && prev.Reason != "" && len(outcomesByAction[name]) == 0 {
			reason = prev.Reason
		}

		var targetKinds []string
		if act.BlastRadius != nil {
			targetKinds = act.BlastRadius.Kinds
		}
		dec := trust.Evaluate(trust.Input{
			Now:              now,
			Requested:        auto.Spec.Trust,
			PlaybookCeiling:  act.Ceiling,
			PlaybookVerified: pbVerified,
			ActionKind:       act.Kind,
			K8sOperations:    act.K8sOperations,
			TargetKinds:      targetKinds,
			TrustPolicy:      tp,
			EarnedLevel:      newEarned,
			GlobalKillSwitch: globalKillSwitch,
		})

		revertedCount := promo.RevertedCount + promo.FailedCount
		if hasPrev && len(outcomesByAction[name]) == 0 && prev.RevertedCount > revertedCount {
			revertedCount = prev.RevertedCount
		}

		statuses = append(statuses, faberv1beta1.ActionTrustStatus{
			Action:            name,
			Earned:            newEarned,
			Effective:         dec.Effective,
			VerifiedCount:     promo.VerifiedCount,
			RevertedCount:     revertedCount,
			Precision:         promo.PrecisionString,
			PromotionEligible: promo.Eligible && !promo.AutoPromote,
			LastTransitionAt:  lastTransition,
			Reason:            truncateTo(reason, 512),
		})

		if dec.Effective.Rank() < lowestEffRank {
			lowestEffRank = dec.Effective.Rank()
			summaryDecision = dec.Reason
		}
	}

	if summaryDecision == "" {
		dec := trust.Evaluate(trust.Input{
			Now:              now,
			Requested:        auto.Spec.Trust,
			PlaybookCeiling:  faberv1beta1.TrustLevelHITL,
			PlaybookVerified: pbVerified,
			TrustPolicy:      tp,
			EarnedLevel:      faberv1beta1.TrustLevelHITL,
			GlobalKillSwitch: globalKillSwitch,
		})
		summaryDecision = dec.Reason
	}

	return statuses, truncateTo(summaryDecision, 512)
}
