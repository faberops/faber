package controller

import (
	"slices"
	"strings"

	faberv1alpha1 "github.com/faberops/faber/api/v1alpha1"
	"github.com/faberops/faber/internal/operator/action"
	"github.com/faberops/faber/internal/operator/effective"
)

const v1alpha1SourceAPIVersion = "faberops.dev/v1alpha1"

// AdaptV1Alpha1ToEffectiveAutomation translates a resolved v1alpha1
// EffectivePolicyConfig and optional GitOpsRepository into the version-agnostic
// EffectiveAutomation domain seam without altering v1alpha1 runtime semantics.
func AdaptV1Alpha1ToEffectiveAutomation(
	cfg *EffectivePolicyConfig,
	repo *faberv1alpha1.GitOpsRepository,
) *effective.EffectiveAutomation {
	if cfg == nil || cfg.Policy == nil {
		return nil
	}

	policy := cfg.Policy
	shadowMode := policy.Spec.ShadowMode || cfg.ActionProfile.ShadowMode

	playbookName := ""
	switch {
	case cfg.Template != nil && strings.TrimSpace(cfg.Template.Name) != "":
		playbookName = strings.TrimSpace(cfg.Template.Name)
	case policy.Spec.Preset != "":
		playbookName = string(policy.Spec.Preset)
	}

	llmConnectorName := strings.TrimSpace(cfg.Model.ProfileName)
	if llmConnectorName == "" {
		llmConnectorName = "inline-llm"
	}

	auto := &effective.EffectiveAutomation{
		SourceAPIVersion: v1alpha1SourceAPIVersion,
		Name:             policy.Name,
		Namespace:        policy.Namespace,
		PlaybookName:     playbookName,
		PlaybookVerified: false,
		Model: effective.Model{
			ConnectorName:   llmConnectorName,
			Primary:         cfg.Model.Primary,
			Fallback:        cfg.Model.Fallback,
			Verifier:        cfg.Model.Verifier,
			ReasoningEffort: cfg.Model.ReasoningEffort,
			MaxOutputTokens: cfg.Model.MaxOutputTokens,
		},
		Connectors:    adaptV1Alpha1Connectors(cfg, llmConnectorName),
		Repositories:  adaptV1Alpha1Repositories(cfg, repo),
		Actions:       adaptV1Alpha1Actions(cfg, repo, shadowMode),
		Trust:         adaptV1Alpha1Trust(cfg, shadowMode),
		Targets:       adaptV1Alpha1Targets(cfg),
		Limits:        adaptV1Alpha1Limits(cfg),
		Correlation:   adaptV1Alpha1Correlation(cfg.Correlation),
		OutputSchema:  append([]byte(nil), cfg.OutputSchema...),
		DedupeKeyExpr: strings.TrimSpace(policy.Spec.Policy.DedupeKey),
		CloseStalePRs: policy.Spec.Policy.CloseStalePRs,
	}

	if repo != nil && len(repo.Spec.Guardrails.ProtectedPodSelectors) > 0 {
		protected := make([]string, 0, len(repo.Spec.Guardrails.ProtectedPodSelectors))
		for _, sel := range repo.Spec.Guardrails.ProtectedPodSelectors {
			if name := strings.TrimSpace(sel.Name); name != "" {
				protected = append(protected, name)
			}
		}
		auto.ProtectedWorkloads = protected
	}

	return auto
}

func adaptV1Alpha1Connectors(cfg *EffectivePolicyConfig, llmConnectorName string) []effective.EffectiveConnector {
	ns := cfg.Policy.Namespace
	var connectors []effective.EffectiveConnector

	if baseURL := strings.TrimSpace(cfg.Model.Endpoint.BaseURL); baseURL != "" {
		connectors = append(connectors, effective.EffectiveConnector{
			Name:         llmConnectorName,
			Namespace:    ns,
			Type:         effective.ConnectorTypeLLM,
			Protocol:     string(cfg.Model.Endpoint.Protocol),
			URL:          baseURL,
			SecretRef:    adaptSecretRef(&cfg.Model.Endpoint.APIKeySecretRef),
			Capabilities: []effective.ConnectorCapability{effective.ConnectorCapabilityRead},
			Default:      cfg.ModelProfile != nil && cfg.ModelProfile.Spec.Default,
		})
	}

	for _, mcpSrv := range cfg.Tools.MCP {
		connectors = append(connectors, effective.EffectiveConnector{
			Name:         strings.TrimSpace(mcpSrv.Name),
			Namespace:    ns,
			Type:         effective.ConnectorTypeMCP,
			Protocol:     "streamable-http",
			URL:          strings.TrimSpace(mcpSrv.URL),
			SecretRef:    adaptSecretRef(mcpSrv.AuthSecretRef),
			Capabilities: []effective.ConnectorCapability{effective.ConnectorCapabilityRead},
			AllowedTools: append([]string(nil), mcpSrv.AllowTools...),
		})
	}

	for _, target := range cfg.Notifications.Targets {
		events := make([]string, 0, len(target.Events))
		for _, ev := range target.Events {
			events = append(events, string(ev))
		}
		connectors = append(connectors, effective.EffectiveConnector{
			Name:         strings.TrimSpace(target.Name),
			Namespace:    ns,
			Type:         adaptNotificationConnectorType(target.Type),
			Protocol:     string(target.AuthMode),
			URL:          strings.TrimSpace(target.URL),
			SecretRef:    adaptSecretRef(target.SecretRef),
			Capabilities: []effective.ConnectorCapability{effective.ConnectorCapabilityNotify},
			RoomID:       strings.TrimSpace(target.RoomID),
			Events:       events,
		})
	}

	if wh := cfg.ActionProfile.Webhook; wh != nil && wh.Enabled && strings.TrimSpace(wh.URL) != "" {
		method := strings.TrimSpace(wh.Method)
		if method == "" {
			method = "POST"
		}
		meta := map[string]string{}
		if hdr := strings.TrimSpace(wh.HMACHeader); hdr != "" {
			meta["hmacHeader"] = hdr
		}
		if ceType := strings.TrimSpace(wh.CloudEventType); ceType != "" {
			meta["cloudEventType"] = ceType
		}
		if len(meta) == 0 {
			meta = nil
		}
		connectors = append(connectors, effective.EffectiveConnector{
			Name:         "action-webhook",
			Namespace:    ns,
			Type:         effective.ConnectorTypeWebhook,
			Protocol:     method,
			URL:          strings.TrimSpace(wh.URL),
			SecretRef:    adaptSecretRef(wh.SecretRef),
			Capabilities: []effective.ConnectorCapability{effective.ConnectorCapabilityWrite},
			Metadata:     meta,
		})
	}

	return connectors
}

func adaptV1Alpha1Repositories(cfg *EffectivePolicyConfig, repo *faberv1alpha1.GitOpsRepository) []effective.EffectiveRepository {
	if repo == nil {
		return nil
	}

	ef := repo.Spec.EffectiveForge()
	authMode := "token"
	secretRef := adaptSecretRef(ef.TokenSecretRef)
	if ef.Provider == faberv1alpha1.ForgeProviderGitHub && repo.Spec.GitHub != nil && ef.TokenSecretRef == nil {
		authMode = "github_app"
		secretRef = adaptSecretRef(&repo.Spec.GitHub.PrivateKeySecretRef)
	}

	maxFiles, maxLines := effectiveDiffCaps(repo, cfg.Policy)
	allowPaths := []string(nil)
	denyPaths := repo.Spec.Guardrails.EffectiveDenyPaths()
	requireValidation := true
	if dp := cfg.Policy.Spec.DiffPolicy; dp != nil {
		if len(dp.AllowPaths) > 0 {
			allowPaths = append([]string(nil), dp.AllowPaths...)
		}
		for _, p := range dp.DenyPaths {
			if p != "" && !slices.Contains(denyPaths, p) {
				denyPaths = append(denyPaths, p)
			}
		}
		if dp.RequireValidation != nil {
			requireValidation = *dp.RequireValidation
		}
	}

	var validatorProfiles []string
	if repo.Spec.Validation != nil {
		for _, vp := range repo.Spec.Validation.ValidationProfiles {
			s := string(vp)
			if s != "" && !slices.Contains(validatorProfiles, s) {
				validatorProfiles = append(validatorProfiles, s)
			}
		}
	}
	if sb := cfg.Policy.Spec.Tools.Sandbox; sb != nil {
		for _, vp := range sb.ValidationProfiles {
			s := string(vp)
			if s != "" && !slices.Contains(validatorProfiles, s) {
				validatorProfiles = append(validatorProfiles, s)
			}
		}
	}

	tplNS := ""
	tplName := ""
	if cfg.Sandbox.TemplateRef != nil {
		tplNS = strings.TrimSpace(cfg.Sandbox.TemplateRef.Namespace)
		if tplNS == "" {
			tplNS = repo.Namespace
		}
		tplName = strings.TrimSpace(cfg.Sandbox.TemplateRef.Name)
	}

	repoURL := strings.TrimSpace(ef.WebURL)
	if repoURL == "" {
		repoURL = strings.TrimSpace(ef.BaseURL)
	}

	return []effective.EffectiveRepository{
		{
			Name:                     repo.Name,
			Namespace:                repo.Namespace,
			Kind:                     "gitops",
			Provider:                 string(ef.Provider),
			URL:                      repoURL,
			APIBaseURL:               strings.TrimSpace(ef.BaseURL),
			Owner:                    ef.Owner,
			Repo:                     ef.Repo,
			DefaultBranch:            ef.DefaultBranch,
			BranchPrefix:             ef.BranchPrefix,
			AuthMode:                 authMode,
			SecretRef:                secretRef,
			AllowPaths:               allowPaths,
			DenyPaths:                denyPaths,
			MaxChangedFiles:          maxFiles,
			MaxChangedLines:          maxLines,
			RequireValidation:        requireValidation,
			SandboxEnabled:           cfg.Sandbox.Enabled,
			SandboxVariant:           cfg.Sandbox.Variant,
			SandboxTemplateNamespace: tplNS,
			SandboxTemplateName:      tplName,
			ValidationProfiles:       validatorProfiles,
		},
	}
}

func adaptV1Alpha1Actions(
	cfg *EffectivePolicyConfig,
	repo *faberv1alpha1.GitOpsRepository,
	shadowMode bool,
) []effective.EffectiveAction {
	if len(cfg.Routes) == 0 {
		return nil
	}

	maxFiles, maxLines := effectiveDiffCaps(repo, cfg.Policy)
	var allowPaths []string
	if cfg.Policy.Spec.DiffPolicy != nil && len(cfg.Policy.Spec.DiffPolicy.AllowPaths) > 0 {
		allowPaths = append([]string(nil), cfg.Policy.Spec.DiffPolicy.AllowPaths...)
	}

	out := make([]effective.EffectiveAction, 0, len(cfg.Routes))
	for _, route := range cfg.Routes {
		isK8s := route.Action == faberv1alpha1.RouteActionK8sAction
		requestedMode := action.ResolveEffectiveTrustMode(
			cfg.Policy.Spec.TrustMode,
			route.TrustMode,
			cfg.ActionProfile.TrustMode,
			isK8s,
			shadowMode,
		)
		requested := effective.ParseTrustLevel(string(requestedMode))
		ceiling := resolveV1Alpha1ActionCeiling(route, cfg.ActionProfile, shadowMode)

		act := effective.EffectiveAction{
			Name:           route.Name,
			Kind:           string(route.Action),
			When:           route.When,
			Target:         route.Target,
			RequestedTrust: requested,
			Ceiling:        ceiling,
			Draft:          route.Draft,
			Labels:         append([]string(nil), route.Labels...),
			MaxDepth:       route.MaxDepth,
		}

		switch route.Action {
		case faberv1alpha1.RouteActionOpenPR:
			if cfg.ActionProfile.OpenPR != nil {
				if cfg.ActionProfile.OpenPR.Draft {
					act.Draft = true
				}
				act.AutoMerge = cfg.ActionProfile.OpenPR.AutoMerge
			}
			act.BlastRadius = effective.BlastRadius{
				Paths:    append([]string(nil), allowPaths...),
				MaxFiles: maxFiles,
				MaxLines: maxLines,
			}
		case faberv1alpha1.RouteActionPushToPR:
			if cfg.ActionProfile.OpenPR != nil && cfg.ActionProfile.OpenPR.PushToPR != nil {
				act.AllowedAuthors = append([]string(nil), cfg.ActionProfile.OpenPR.PushToPR.AllowedAuthors...)
			}
			act.BlastRadius = effective.BlastRadius{
				Paths:    append([]string(nil), allowPaths...),
				MaxFiles: maxFiles,
				MaxLines: maxLines,
			}
		case faberv1alpha1.RouteActionCreateIssue:
			if cfg.ActionProfile.CreateIssue != nil {
				act.DedupeByTitle = cfg.ActionProfile.CreateIssue.DedupeByTitle
				if len(act.Labels) == 0 && len(cfg.ActionProfile.CreateIssue.Labels) > 0 {
					act.Labels = append([]string(nil), cfg.ActionProfile.CreateIssue.Labels...)
				}
			}
		case faberv1alpha1.RouteActionK8sAction:
			if ka := cfg.ActionProfile.K8sAction; ka != nil {
				verbs := make([]string, 0, len(ka.AllowedOperations))
				for _, op := range ka.AllowedOperations {
					verbs = append(verbs, string(op))
				}
				maxTargets := ka.MaxTargets
				if maxTargets <= 0 {
					maxTargets = 1
				}
				act.BlastRadius = effective.BlastRadius{
					Kinds:       append([]string(nil), ka.AllowedKinds...),
					Verbs:       verbs,
					Namespaces:  append([]string(nil), ka.AllowedNamespaces...),
					MaxObjects:  maxTargets,
					MinReplicas: copyInt32Ptr(ka.MinReplicas),
					MaxReplicas: copyInt32Ptr(ka.MaxReplicas),
				}
			}
			act.Rollback.Required = true
			act.Rollback.SnapshotRequired = true
		}

		if pc := cfg.ActionProfile.PostCheck; pc != nil && pc.Enabled {
			act.Rollback.PostCheckEnabled = true
			if pc.Delay != nil {
				act.Rollback.PostCheckDelay = pc.Delay.Duration
			}
			if pc.Timeout != nil {
				act.Rollback.PostCheckTimeout = pc.Timeout.Duration
			}
			onFailure := string(pc.OnFailure)
			if onFailure == "" {
				onFailure = string(faberv1alpha1.PostCheckFailureRollbackAndDemote)
			}
			act.Rollback.OnFailure = onFailure
		}

		out = append(out, act)
	}
	return out
}

func resolveV1Alpha1ActionCeiling(
	route faberv1alpha1.RouteRule,
	ap faberv1alpha1.ResolvedActionProfile,
	shadowMode bool,
) effective.TrustLevel {
	if shadowMode {
		return effective.TrustLevelObserve
	}
	if route.RequireApproval {
		return effective.TrustLevelHITL
	}
	if route.Action == faberv1alpha1.RouteActionK8sAction && ap.K8sAction != nil {
		for _, op := range ap.K8sAction.AllowedOperations {
			if action.IsDestructiveK8sOperation(op) {
				return effective.TrustLevelAITL
			}
		}
	}
	return effective.TrustLevelAuto
}

func adaptV1Alpha1Trust(cfg *EffectivePolicyConfig, shadowMode bool) effective.EffectiveTrust {
	baseMode := action.ResolveEffectiveTrustMode(
		cfg.Policy.Spec.TrustMode,
		"",
		cfg.ActionProfile.TrustMode,
		false,
		shadowMode,
	)
	requested := effective.ParseTrustLevel(string(baseMode))

	ceiling := effective.TrustLevelAuto
	if shadowMode {
		ceiling = effective.TrustLevelObserve
	} else if cfg.ActionProfile.K8sAction != nil && cfg.ActionProfile.K8sAction.Enabled {
		for _, op := range cfg.ActionProfile.K8sAction.AllowedOperations {
			if action.IsDestructiveK8sOperation(op) {
				ceiling = effective.TrustLevelAITL
				break
			}
		}
	}

	var freezeWindows []effective.FreezeWindow
	if cfg.ActionProfile.ChangeFreeze != nil {
		freezeWindows = make([]effective.FreezeWindow, 0, len(cfg.ActionProfile.ChangeFreeze.Windows))
		for _, win := range cfg.ActionProfile.ChangeFreeze.Windows {
			tz := strings.TrimSpace(win.Timezone)
			if tz == "" {
				tz = "UTC"
			}
			mode := string(win.Mode)
			if mode == "" {
				mode = string(faberv1alpha1.ChangeFreezeModeDowngradeToHITL)
			}
			freezeWindows = append(freezeWindows, effective.FreezeWindow{
				Name:       win.Name,
				DaysOfWeek: append([]string(nil), win.DaysOfWeek...),
				StartHour:  win.StartHour,
				EndHour:    win.EndHour,
				Timezone:   tz,
				Mode:       mode,
			})
		}
	}

	trust := effective.EffectiveTrust{
		Requested:        requested,
		Ceiling:          ceiling,
		PlaybookVerified: false,
		ShadowMode:       shadowMode,
		FreezeWindows:    freezeWindows,
		Approvers: effective.ApproverPolicy{
			Configured:              cfg.OwnerACL.Configured,
			Users:                   append([]string(nil), cfg.OwnerACL.Users...),
			Groups:                  append([]string(nil), cfg.OwnerACL.Groups...),
			RequireDistinctApprover: cfg.OwnerACL.RequireDistinctApprover,
			MinApprovals:            cfg.OwnerACL.MinApprovals,
		},
	}
	effLevel, summary := trust.ComputeEffective()
	trust.Effective = effLevel
	trust.DecisionSummary = summary
	return trust
}

func adaptV1Alpha1Targets(cfg *EffectivePolicyConfig) []effective.EffectiveTarget {
	clusterNS := make(map[string]string, len(cfg.TargetClusterRefs))
	for _, ref := range cfg.TargetClusterRefs {
		name := strings.TrimSpace(ref.Name)
		if name == "" {
			continue
		}
		ns := strings.TrimSpace(ref.Namespace)
		if ns == "" {
			ns = cfg.Policy.Namespace
		}
		clusterNS[name] = ns
	}

	var targets []effective.EffectiveTarget
	representedClusters := make(map[string]struct{}, len(cfg.TargetClusterRefs))

	for _, sc := range cfg.Tools.Kubernetes {
		cluster := strings.TrimSpace(sc.Cluster)
		ns := ""
		if cluster == "" || strings.EqualFold(cluster, "local") {
			cluster = "local"
		} else {
			representedClusters[cluster] = struct{}{}
			ns = clusterNS[cluster]
			if ns == "" {
				ns = cfg.Policy.Namespace
			}
		}
		targets = append(targets, effective.EffectiveTarget{
			Cluster:          cluster,
			ClusterNamespace: ns,
			Namespaces:       append([]string(nil), sc.Namespaces...),
			APIGroups:        append([]string(nil), sc.APIGroups...),
			Resources:        append([]string(nil), sc.Resources...),
			Verbs:            []string{"get", "list", "watch"},
		})
	}

	for _, ref := range cfg.TargetClusterRefs {
		name := strings.TrimSpace(ref.Name)
		if name == "" {
			continue
		}
		if _, seen := representedClusters[name]; seen {
			continue
		}
		ns := strings.TrimSpace(ref.Namespace)
		if ns == "" {
			ns = cfg.Policy.Namespace
		}
		targets = append(targets, effective.EffectiveTarget{
			Cluster:          name,
			ClusterNamespace: ns,
		})
	}

	return targets
}

func adaptV1Alpha1Limits(cfg *EffectivePolicyConfig) effective.EffectiveLimits {
	limits := effective.EffectiveLimits{
		MaxSteps:        cfg.Limits.MaxSteps,
		MaxInputTokens:  cfg.Limits.MaxInputTokens,
		MaxOutputTokens: cfg.Limits.MaxOutputTokens,
		MaxCostUSD:      strings.TrimSpace(cfg.Limits.MaxCostUSD),
		ToolOutputBytes: cfg.Limits.ToolOutputBytes,
		MaxConcurrent:   cfg.Policy.Spec.Policy.MaxConcurrent,
		MaxRunsPerKey:   cfg.Policy.Spec.Policy.MaxRunsPerKey,
		MaxQueuedRuns:   cfg.Policy.Spec.Policy.MaxQueuedRuns,
	}
	if cfg.Limits.Timeout != nil {
		limits.Timeout = cfg.Limits.Timeout.Duration
	}
	if cfg.Policy.Spec.Policy.Cooldown != nil {
		limits.Cooldown = cfg.Policy.Spec.Policy.Cooldown.Duration
	}
	if cfg.Policy.Spec.Policy.SettleWindow != nil {
		limits.SettleWindow = cfg.Policy.Spec.Policy.SettleWindow.Duration
	}
	return limits
}

func adaptV1Alpha1Correlation(corr faberv1alpha1.ResolvedCorrelation) effective.Correlation {
	return effective.Correlation{
		Enabled:      corr.Enabled,
		Window:       corr.Window,
		GroupBy:      corr.GroupBy,
		MaxGroupSize: corr.MaxGroupSize,
	}
}

func adaptSecretRef(ref *faberv1alpha1.SecretKeyRef) *effective.SecretRef {
	if ref == nil {
		return nil
	}
	name := strings.TrimSpace(ref.Name)
	key := strings.TrimSpace(ref.Key)
	if name == "" && key == "" {
		return nil
	}
	return &effective.SecretRef{Name: name, Key: key}
}

func adaptNotificationConnectorType(t faberv1alpha1.NotificationTargetType) effective.ConnectorType {
	switch t {
	case faberv1alpha1.NotificationTargetMatrix:
		return effective.ConnectorTypeMatrix
	case faberv1alpha1.NotificationTargetSlack:
		return effective.ConnectorTypeSlack
	case faberv1alpha1.NotificationTargetDiscord:
		return effective.ConnectorTypeDiscord
	case faberv1alpha1.NotificationTargetApprise:
		return effective.ConnectorTypeApprise
	default:
		return effective.ConnectorTypeWebhook
	}
}

func effectiveDiffCaps(repo *faberv1alpha1.GitOpsRepository, policy *faberv1alpha1.MaintenancePolicy) (maxFiles, maxLines int32) {
	if repo != nil {
		maxFiles = repo.Spec.Guardrails.MaxChangedFiles
		maxLines = repo.Spec.Guardrails.MaxChangedLines
	}
	if policy != nil && policy.Spec.DiffPolicy != nil {
		dp := policy.Spec.DiffPolicy
		if dp.MaxChangedFiles != nil && *dp.MaxChangedFiles > 0 {
			if maxFiles == 0 || *dp.MaxChangedFiles < maxFiles {
				maxFiles = *dp.MaxChangedFiles
			}
		}
		if dp.MaxChangedLines != nil && *dp.MaxChangedLines > 0 {
			if maxLines == 0 || *dp.MaxChangedLines < maxLines {
				maxLines = *dp.MaxChangedLines
			}
		}
	}
	return maxFiles, maxLines
}

func copyInt32Ptr(v *int32) *int32 {
	if v == nil {
		return nil
	}
	cp := *v
	return &cp
}
