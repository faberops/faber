package effective

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/operator/trust"
)

const v1beta1SourceAPIVersion = "faberops.dev/v1beta1"

// V1Beta1BuildInput bundles the v1beta1 resources required to resolve a single
// Automation into the version-agnostic EffectiveAutomation runtime seam.
type V1Beta1BuildInput struct {
	Now               time.Time
	Automation        *faberv1beta1.Automation
	Playbook          *faberv1beta1.Playbook
	Connectors        []faberv1beta1.Connector
	Repositories      []faberv1beta1.Repository
	TrustPolicy       *faberv1beta1.TrustPolicy
	TargetClusters    []faberv1beta1.TargetCluster
	GlobalKillSwitch  bool
	ActionsInLastHour int32
	ActionsInLastDay  int32
	CostUSDLastDay    float64
}

// BuildFromV1Beta1 constructs a validated EffectiveAutomation from v1beta1 CRDs
// and evaluates the canonical trust formula through internal/operator/trust.
func BuildFromV1Beta1(in V1Beta1BuildInput) (*EffectiveAutomation, error) {
	if in.Automation == nil {
		return nil, errors.New("effective: v1beta1 automation is required")
	}
	if in.Playbook == nil {
		return nil, errors.New("effective: v1beta1 playbook is required")
	}

	now := in.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}

	auto := in.Automation
	pb := in.Playbook
	playbookVerified := pb.Status.VerificationState.IsVerified()

	connectors, llmConnector, err := resolveV1Beta1Connectors(auto, pb, in.Connectors)
	if err != nil {
		return nil, err
	}

	repos, err := resolveV1Beta1Repositories(auto, in.Repositories)
	if err != nil {
		return nil, err
	}

	targets, err := resolveV1Beta1Targets(auto, pb, in.TargetClusters)
	if err != nil {
		return nil, err
	}

	earnedByAction := make(map[string]faberv1beta1.TrustLevel, len(auto.Status.Trust))
	for _, st := range auto.Status.Trust {
		if name := strings.TrimSpace(st.Action); name != "" && st.Earned.IsValid() {
			earnedByAction[name] = st.Earned
		}
	}

	actions := resolveV1Beta1Actions(in, now, pb, playbookVerified, earnedByAction)
	effTrust := resolveV1Beta1Trust(in, now, pb, playbookVerified, earnedByAction)
	limits := resolveV1Beta1Limits(pb, auto)
	corr := resolveV1Beta1Correlation(auto)

	var outputSchema []byte
	if pb.Spec.OutputSchema != nil && len(pb.Spec.OutputSchema.Raw) > 0 {
		outputSchema = append([]byte(nil), pb.Spec.OutputSchema.Raw...)
	}

	dedupeExpr := ""
	closeStalePRs := false
	if auto.Spec.Overrides != nil {
		dedupeExpr = strings.TrimSpace(auto.Spec.Overrides.DedupeKey)
		if auto.Spec.Overrides.CloseStalePRs != nil {
			closeStalePRs = *auto.Spec.Overrides.CloseStalePRs
		}
	}

	protected := collectV1Beta1ProtectedWorkloads(in.TrustPolicy, repos, in.Repositories)

	res := &EffectiveAutomation{
		SourceAPIVersion:   v1beta1SourceAPIVersion,
		Name:               auto.Name,
		Namespace:          auto.Namespace,
		PlaybookName:       pb.Name,
		PlaybookVerified:   playbookVerified,
		Model:              resolveV1Beta1Model(llmConnector, auto.Spec.Overrides),
		Connectors:         connectors,
		Repositories:       repos,
		Actions:            actions,
		Trust:              effTrust,
		Targets:            targets,
		Limits:             limits,
		Correlation:        corr,
		OutputSchema:       outputSchema,
		DedupeKeyExpr:      dedupeExpr,
		CloseStalePRs:      closeStalePRs,
		ProtectedWorkloads: protected,
	}

	if err := res.Validate(); err != nil {
		return nil, fmt.Errorf("effective: validate v1beta1 automation %s/%s: %w", auto.Namespace, auto.Name, err)
	}
	return res, nil
}

func resolveV1Beta1Connectors(
	auto *faberv1beta1.Automation,
	pb *faberv1beta1.Playbook,
	available []faberv1beta1.Connector,
) ([]EffectiveConnector, *faberv1beta1.Connector, error) {
	byName := make(map[string]faberv1beta1.Connector, len(available))
	defaultsByType := make(map[faberv1beta1.ConnectorType]faberv1beta1.Connector)
	for _, c := range available {
		byName[c.Name] = c
		if c.Spec.Default {
			if _, exists := defaultsByType[c.Spec.Type]; !exists {
				defaultsByType[c.Spec.Type] = c
			}
		}
	}

	seen := make(map[string]bool)
	var selected []faberv1beta1.Connector
	addConnector := func(c faberv1beta1.Connector) {
		if seen[c.Name] {
			return
		}
		seen[c.Name] = true
		selected = append(selected, c)
	}

	var llmConn *faberv1beta1.Connector

	// 1. Resolve LLM connector: explicit override, else namespace default llm connector.
	if auto.Spec.Overrides != nil && auto.Spec.Overrides.ModelConnectorRef != nil {
		name := strings.TrimSpace(auto.Spec.Overrides.ModelConnectorRef.Name)
		c, ok := byName[name]
		if !ok {
			return nil, nil, fmt.Errorf("effective: modelConnectorRef %q not found", name)
		}
		if c.Spec.Type != faberv1beta1.ConnectorTypeLLM {
			return nil, nil, fmt.Errorf("effective: modelConnectorRef %q has type %q, want llm", name, c.Spec.Type)
		}
		cp := c
		llmConn = &cp
		addConnector(c)
	} else if defLLM, ok := defaultsByType[faberv1beta1.ConnectorTypeLLM]; ok {
		cp := defLLM
		llmConn = &cp
		addConnector(defLLM)
	}

	// 2. Resolve explicit ConnectorRefs on Automation.
	for _, ref := range auto.Spec.ConnectorRefs {
		name := strings.TrimSpace(ref.Name)
		c, ok := byName[name]
		if !ok {
			return nil, nil, fmt.Errorf("effective: connectorRef %q not found", name)
		}
		addConnector(c)
		if c.Spec.Type == faberv1beta1.ConnectorTypeLLM && llmConn == nil {
			cp := c
			llmConn = &cp
		}
	}

	// 3. Resolve 2-layer notifications: explicit auto.Spec.Notify, else namespace default notify connector.
	if len(auto.Spec.Notify) > 0 {
		for _, ref := range auto.Spec.Notify {
			name := strings.TrimSpace(ref.Name)
			c, ok := byName[name]
			if !ok {
				return nil, nil, fmt.Errorf("effective: notify connector %q not found", name)
			}
			addConnector(c)
		}
	} else {
		for _, c := range available {
			if !c.Spec.Default {
				continue
			}
			if slices.Contains(c.Spec.EffectiveCapabilities(), faberv1beta1.ConnectorCapabilityNotify) {
				addConnector(c)
			}
		}
	}

	// 4. Satisfy Playbook.spec.requires.connectors using already selected connectors or namespace defaults.
	if pb.Spec.Requires != nil {
		for _, reqType := range pb.Spec.Requires.Connectors {
			// The model binding was resolved above. Its absence is only an
			// error if execution reaches a step that needs the model.
			if reqType == faberv1beta1.ConnectorTypeLLM {
				continue
			}
			hasType := false
			for _, sel := range selected {
				if sel.Spec.Type == reqType {
					hasType = true
					break
				}
			}
			if hasType {
				continue
			}
			defConn, ok := defaultsByType[reqType]
			if !ok {
				return nil, nil, fmt.Errorf("effective: playbook %q requires connector type %q, none bound or defaulted", pb.Name, reqType)
			}
			addConnector(defConn)
		}
	}

	out := make([]EffectiveConnector, 0, len(selected))
	for _, c := range selected {
		caps := c.Spec.EffectiveCapabilities()
		effCaps := make([]ConnectorCapability, 0, len(caps))
		for _, capVal := range caps {
			effCaps = append(effCaps, ConnectorCapability(capVal))
		}
		var meta map[string]string
		if len(c.Spec.Config) > 0 {
			meta = maps.Clone(c.Spec.Config)
		}
		protocol := ""
		roomID := ""
		if meta != nil {
			protocol = strings.TrimSpace(meta["protocol"])
			roomID = strings.TrimSpace(meta["roomId"])
		}
		out = append(out, EffectiveConnector{
			Name:         c.Name,
			Namespace:    c.Namespace,
			Type:         ConnectorType(c.Spec.Type),
			Protocol:     protocol,
			URL:          strings.TrimSpace(c.Spec.URL),
			SecretRef:    adaptV1Beta1SecretRef(c.Spec.SecretRef),
			Capabilities: effCaps,
			Default:      c.Spec.Default,
			AllowedTools: append([]string(nil), c.Spec.AllowedTools...),
			RoomID:       roomID,
			Metadata:     meta,
		})
	}

	return out, llmConn, nil
}

func resolveV1Beta1Model(llmConn *faberv1beta1.Connector, overrides *faberv1beta1.AutomationOverrides) Model {
	var m Model
	if llmConn != nil {
		m.ConnectorName = llmConn.Name
		if llmConn.Spec.Config != nil {
			m.Primary = strings.TrimSpace(llmConn.Spec.Config["model"])
			m.Fallback = strings.TrimSpace(llmConn.Spec.Config["fallbackModel"])
			m.Verifier = strings.TrimSpace(llmConn.Spec.Config["verifierModel"])
			m.ReasoningEffort = strings.TrimSpace(llmConn.Spec.Config["reasoningEffort"])
		}
	}
	if overrides != nil {
		if v := strings.TrimSpace(overrides.Model); v != "" {
			m.Primary = v
		}
		if v := strings.TrimSpace(overrides.FallbackModel); v != "" {
			m.Fallback = v
		}
		if v := strings.TrimSpace(overrides.VerifierModel); v != "" {
			m.Verifier = v
		}
		if v := strings.TrimSpace(overrides.ReasoningEffort); v != "" {
			m.ReasoningEffort = v
		}
		if overrides.MaxOutputTokens > 0 {
			m.MaxOutputTokens = overrides.MaxOutputTokens
		}
	}
	return m
}

func resolveV1Beta1Repositories(
	auto *faberv1beta1.Automation,
	available []faberv1beta1.Repository,
) ([]EffectiveRepository, error) {
	if len(auto.Spec.RepositoryRefs) == 0 {
		return nil, nil
	}
	byName := make(map[string]faberv1beta1.Repository, len(available))
	for _, r := range available {
		byName[r.Name] = r
	}

	out := make([]EffectiveRepository, 0, len(auto.Spec.RepositoryRefs))
	for _, ref := range auto.Spec.RepositoryRefs {
		name := strings.TrimSpace(ref.Name)
		repo, ok := byName[name]
		if !ok {
			return nil, fmt.Errorf("effective: repositoryRef %q not found", name)
		}

		kind := string(repo.Spec.Kind)
		if kind == "" {
			kind = string(faberv1beta1.RepositoryKindGitOps)
		}
		defaultBranch := strings.TrimSpace(repo.Spec.Forge.DefaultBranch)
		if defaultBranch == "" {
			defaultBranch = "main"
		}
		branchPrefix := strings.TrimSpace(repo.Spec.Forge.BranchPrefix)
		if branchPrefix == "" {
			branchPrefix = "faber/"
		}

		authMode := "none"
		var secRef *SecretRef
		switch {
		case repo.Spec.Forge.GitHubApp != nil:
			authMode = "github_app"
			secRef = adaptV1Beta1SecretRef(&repo.Spec.Forge.GitHubApp.SecretRef)
		case repo.Spec.Forge.TokenSecretRef != nil:
			authMode = "token"
			secRef = adaptV1Beta1SecretRef(repo.Spec.Forge.TokenSecretRef)
		}

		requireVal := true
		if repo.Spec.Guardrails.RequireValidation != nil {
			requireVal = *repo.Spec.Guardrails.RequireValidation
		}
		maxFiles := repo.Spec.Guardrails.MaxChangedFiles
		if maxFiles <= 0 {
			maxFiles = 20
		}
		maxLines := repo.Spec.Guardrails.MaxChangedLines
		if maxLines <= 0 {
			maxLines = 500
		}

		sandboxEnabled := repo.Spec.Validator != nil
		sandboxVariant := ""
		tplNS := ""
		tplName := ""
		var profiles []string
		if repo.Spec.Validator != nil {
			sandboxVariant = string(repo.Spec.Validator.Mode)
			if sandboxVariant == "" {
				sandboxVariant = string(faberv1beta1.ValidatorModeImage)
			}
			if repo.Spec.Validator.SandboxTemplateRef != nil {
				tplName = strings.TrimSpace(repo.Spec.Validator.SandboxTemplateRef.Name)
				tplNS = strings.TrimSpace(repo.Spec.Validator.SandboxTemplateRef.Namespace)
				if tplNS == "" {
					tplNS = repo.Namespace
				}
			}
			for _, p := range repo.Spec.Validator.Profiles {
				profiles = append(profiles, string(p))
			}
		}

		out = append(out, EffectiveRepository{
			Name:                     repo.Name,
			Namespace:                repo.Namespace,
			Kind:                     kind,
			Provider:                 string(repo.Spec.Forge.Provider),
			URL:                      strings.TrimSpace(repo.Spec.URL),
			APIBaseURL:               strings.TrimSpace(repo.Spec.Forge.BaseURL),
			Owner:                    strings.TrimSpace(repo.Spec.Forge.Owner),
			Repo:                     strings.TrimSpace(repo.Spec.Forge.Repo),
			DefaultBranch:            defaultBranch,
			BranchPrefix:             branchPrefix,
			AuthMode:                 authMode,
			SecretRef:                secRef,
			AllowPaths:               append([]string(nil), repo.Spec.Guardrails.AllowPaths...),
			DenyPaths:                repo.Spec.Guardrails.EffectiveDenyPaths(),
			MaxChangedFiles:          maxFiles,
			MaxChangedLines:          maxLines,
			RequireValidation:        requireVal,
			SandboxEnabled:           sandboxEnabled,
			SandboxVariant:           sandboxVariant,
			SandboxTemplateNamespace: tplNS,
			SandboxTemplateName:      tplName,
			ValidationProfiles:       profiles,
		})
	}
	return out, nil
}

func resolveV1Beta1Targets(
	auto *faberv1beta1.Automation,
	pb *faberv1beta1.Playbook,
	available []faberv1beta1.TargetCluster,
) ([]EffectiveTarget, error) {
	var overrideNamespaces []string
	if auto.Spec.Overrides != nil && len(auto.Spec.Overrides.Namespaces) > 0 {
		overrideNamespaces = append([]string(nil), auto.Spec.Overrides.Namespaces...)
	}

	var scopes []faberv1beta1.K8sReadScope
	if pb.Spec.Requires != nil && len(pb.Spec.Requires.K8sReadScopes) > 0 {
		scopes = pb.Spec.Requires.K8sReadScopes
	} else {
		scopes = []faberv1beta1.K8sReadScope{{}}
	}

	if len(auto.Spec.TargetClusters) == 0 {
		out := make([]EffectiveTarget, 0, len(scopes))
		for _, sc := range scopes {
			out = append(out, EffectiveTarget{
				Cluster:    "local",
				Namespaces: append([]string(nil), overrideNamespaces...),
				APIGroups:  append([]string(nil), sc.APIGroups...),
				Resources:  append([]string(nil), sc.Resources...),
				Verbs:      defaultReadVerbs(sc.Verbs),
			})
		}
		return out, nil
	}

	byName := make(map[string]faberv1beta1.TargetCluster, len(available))
	for _, tc := range available {
		byName[tc.Name] = tc
	}

	var out []EffectiveTarget
	for _, ref := range auto.Spec.TargetClusters {
		name := strings.TrimSpace(ref.Name)
		tc, ok := byName[name]
		if !ok {
			return nil, fmt.Errorf("effective: targetCluster %q not found", name)
		}
		namespaces := overrideNamespaces
		if len(tc.Spec.AllowedNamespaces) > 0 {
			if len(namespaces) == 0 {
				namespaces = append([]string(nil), tc.Spec.AllowedNamespaces...)
			} else {
				var filtered []string
				for _, ns := range namespaces {
					if slices.Contains(tc.Spec.AllowedNamespaces, ns) {
						filtered = append(filtered, ns)
					}
				}
				namespaces = filtered
			}
		}
		for _, sc := range scopes {
			out = append(out, EffectiveTarget{
				Cluster:          tc.Name,
				ClusterNamespace: tc.Namespace,
				Namespaces:       append([]string(nil), namespaces...),
				APIGroups:        append([]string(nil), sc.APIGroups...),
				Resources:        append([]string(nil), sc.Resources...),
				Verbs:            defaultReadVerbs(sc.Verbs),
			})
		}
	}
	return out, nil
}

func defaultReadVerbs(verbs []string) []string {
	if len(verbs) > 0 {
		return append([]string(nil), verbs...)
	}
	return []string{"get", "list"}
}

func resolveV1Beta1Actions(
	in V1Beta1BuildInput,
	now time.Time,
	pb *faberv1beta1.Playbook,
	playbookVerified bool,
	earnedByAction map[string]faberv1beta1.TrustLevel,
) []EffectiveAction {
	if len(pb.Spec.Actions) == 0 {
		return nil
	}

	routeByAction := make(map[string]faberv1beta1.PlaybookRoute, len(pb.Spec.Routes))
	for _, r := range pb.Spec.Routes {
		if _, exists := routeByAction[r.Action]; !exists {
			routeByAction[r.Action] = r
		}
	}

	out := make([]EffectiveAction, 0, len(pb.Spec.Actions))
	for _, act := range pb.Spec.Actions {
		var targetKinds []string
		var br BlastRadius
		if act.BlastRadius != nil {
			targetKinds = act.BlastRadius.Kinds
			br = BlastRadius{
				Kinds:           append([]string(nil), act.BlastRadius.Kinds...),
				Verbs:           append([]string(nil), act.BlastRadius.Verbs...),
				Namespaces:      append([]string(nil), act.BlastRadius.Namespaces...),
				MaxObjects:      act.BlastRadius.MaxObjects,
				MinReplicas:     act.BlastRadius.MinReplicas,
				MaxReplicas:     act.BlastRadius.MaxReplicas,
				MaxReplicaDelta: act.BlastRadius.MaxReplicaDelta,
				Paths:           append([]string(nil), act.BlastRadius.Paths...),
				MaxFiles:        act.BlastRadius.MaxFiles,
				MaxLines:        act.BlastRadius.MaxLines,
			}
		}

		var rb RollbackContract
		if act.Rollback != nil {
			rb.Required = true
			rb.SnapshotRequired = act.Rollback.Snapshot == nil || *act.Rollback.Snapshot
			rb.PostCheckEnabled = true
			if act.Rollback.PostCheckDelay != nil {
				rb.PostCheckDelay = act.Rollback.PostCheckDelay.Duration
			}
			if act.Rollback.PostCheckTimeout != nil {
				rb.PostCheckTimeout = act.Rollback.PostCheckTimeout.Duration
			}
			rb.OnFailure = string(act.Rollback.OnFailure)
		}

		decision := trust.Evaluate(trust.Input{
			Now:               now,
			Requested:         in.Automation.Spec.Trust,
			PlaybookCeiling:   act.Ceiling,
			PlaybookVerified:  playbookVerified,
			ActionKind:        act.Kind,
			K8sOperations:     act.K8sOperations,
			TargetKinds:       targetKinds,
			TrustPolicy:       in.TrustPolicy,
			EarnedLevel:       earnedByAction[act.Name],
			GlobalKillSwitch:  in.GlobalKillSwitch,
			ActionsInLastHour: in.ActionsInLastHour,
			ActionsInLastDay:  in.ActionsInLastDay,
			CostUSDLastDay:    in.CostUSDLastDay,
		})

		route := routeByAction[act.Name]
		out = append(out, EffectiveAction{
			Name:           act.Name,
			Kind:           string(act.Kind),
			When:           route.When,
			Target:         route.Target,
			RequestedTrust: TrustLevel(decision.Requested),
			Ceiling:        TrustLevel(decision.Effective),
			BlastRadius:    br,
			Rollback:       rb,
			Draft:          act.Draft,
			AutoMerge:      act.AutoMerge,
			Labels:         append([]string(nil), act.Labels...),
			AllowedAuthors: append([]string(nil), act.AllowedAuthors...),
			DedupeByTitle:  act.DedupeByTitle,
		})
	}
	return out
}

func resolveV1Beta1Trust(
	in V1Beta1BuildInput,
	now time.Time,
	pb *faberv1beta1.Playbook,
	playbookVerified bool,
	earnedByAction map[string]faberv1beta1.TrustLevel,
) EffectiveTrust {
	// Derive the automation-wide playbook ceiling as the highest declared action ceiling
	// (or HITL when the playbook declares no actions).
	pbCeiling := faberv1beta1.TrustLevelHITL
	if len(pb.Spec.Actions) > 0 {
		pbCeiling = faberv1beta1.TrustLevelObserve
		for _, act := range pb.Spec.Actions {
			if act.Ceiling.IsValid() && act.Ceiling.Rank() > pbCeiling.Rank() {
				pbCeiling = act.Ceiling
			}
		}
	}

	// Derive automation-wide earned level conservatively as the lowest recorded earned level
	// across actions, or HITL when none is recorded yet.
	earned := faberv1beta1.TrustLevelHITL
	if len(earnedByAction) > 0 {
		first := true
		for _, lvl := range earnedByAction {
			if first || lvl.Rank() < earned.Rank() {
				earned = lvl
				first = false
			}
		}
	}

	decision := trust.Evaluate(trust.Input{
		Now:               now,
		Requested:         in.Automation.Spec.Trust,
		PlaybookCeiling:   pbCeiling,
		PlaybookVerified:  playbookVerified,
		TrustPolicy:       in.TrustPolicy,
		EarnedLevel:       earned,
		GlobalKillSwitch:  in.GlobalKillSwitch,
		ActionsInLastHour: in.ActionsInLastHour,
		ActionsInLastDay:  in.ActionsInLastDay,
		CostUSDLastDay:    in.CostUSDLastDay,
	})

	policyCeiling := TrustLevelHITL
	var freezes []FreezeWindow
	var approvers ApproverPolicy
	if in.TrustPolicy != nil {
		if in.TrustPolicy.Spec.DefaultCeiling.IsValid() {
			policyCeiling = TrustLevel(in.TrustPolicy.Spec.DefaultCeiling)
		}
		for _, w := range in.TrustPolicy.Spec.ChangeFreeze {
			freezes = append(freezes, FreezeWindow{
				Name:       w.Name,
				DaysOfWeek: append([]string(nil), w.DaysOfWeek...),
				StartHour:  w.StartHour,
				EndHour:    w.EndHour,
				Timezone:   w.Timezone,
				Mode:       "observe_only",
			})
		}
		if ap := in.TrustPolicy.Spec.Approvers; ap != nil {
			approvers = ApproverPolicy{
				Configured:              len(ap.AllowedActors) > 0 || len(ap.AllowedGroups) > 0 || ap.RequireDistinctApprover || ap.MinVotes > 1,
				Users:                   append([]string(nil), ap.AllowedActors...),
				Groups:                  append([]string(nil), ap.AllowedGroups...),
				RequireDistinctApprover: ap.RequireDistinctApprover,
				MinApprovals:            ap.EffectiveMinVotes(),
			}
		}
	}

	effCeiling := TrustLevel(pbCeiling)
	if !playbookVerified && effCeiling.Rank() > TrustLevelHITL.Rank() {
		effCeiling = TrustLevelHITL
	}

	return EffectiveTrust{
		Requested:        TrustLevel(decision.Requested),
		Ceiling:          effCeiling,
		PolicyCeiling:    policyCeiling,
		Earned:           TrustLevel(earned),
		Effective:        TrustLevel(decision.Effective),
		PlaybookVerified: playbookVerified,
		FreezeWindows:    freezes,
		Approvers:        approvers,
		DecisionSummary:  decision.Reason,
	}
}

func resolveV1Beta1Limits(pb *faberv1beta1.Playbook, auto *faberv1beta1.Automation) EffectiveLimits {
	var out EffectiveLimits
	apply := func(l *faberv1beta1.RunLimits) {
		if l == nil {
			return
		}
		if l.MaxSteps > 0 {
			out.MaxSteps = l.MaxSteps
		}
		if l.MaxInputTokens > 0 {
			out.MaxInputTokens = l.MaxInputTokens
		}
		if l.MaxOutputTokens > 0 {
			out.MaxOutputTokens = l.MaxOutputTokens
		}
		if s := strings.TrimSpace(l.MaxCostUSD); s != "" {
			out.MaxCostUSD = s
		}
		if l.Timeout != nil {
			out.Timeout = l.Timeout.Duration
		}
		if l.ToolOutputBytes > 0 {
			out.ToolOutputBytes = l.ToolOutputBytes
		}
		if l.MaxConcurrent > 0 {
			out.MaxConcurrent = l.MaxConcurrent
		}
		if l.Cooldown != nil {
			out.Cooldown = l.Cooldown.Duration
		}
		if l.SettleWindow != nil {
			out.SettleWindow = l.SettleWindow.Duration
		}
		if l.MaxQueuedRuns > 0 {
			out.MaxQueuedRuns = l.MaxQueuedRuns
		}
	}
	apply(pb.Spec.Limits)
	if auto.Spec.Overrides != nil {
		apply(auto.Spec.Overrides.Limits)
	}
	return out
}

func resolveV1Beta1Correlation(auto *faberv1beta1.Automation) Correlation {
	if auto.Spec.Overrides == nil || auto.Spec.Overrides.Correlation == nil {
		return Correlation{}
	}
	c := auto.Spec.Overrides.Correlation
	out := Correlation{
		Enabled:      c.Enabled,
		GroupBy:      c.GroupBy,
		MaxGroupSize: c.MaxGroupSize,
	}
	if c.Window != nil {
		out.Window = c.Window.Duration
	}
	return out
}

func collectV1Beta1ProtectedWorkloads(
	tp *faberv1beta1.TrustPolicy,
	selectedRepos []EffectiveRepository,
	availableRepos []faberv1beta1.Repository,
) []string {
	var out []string
	add := func(name string) {
		n := strings.TrimSpace(name)
		if n != "" && !slices.Contains(out, n) {
			out = append(out, n)
		}
	}
	if tp != nil {
		for _, pw := range tp.Spec.ProtectedWorkloads {
			add(pw.Name)
		}
	}
	selectedNames := make(map[string]bool, len(selectedRepos))
	for _, r := range selectedRepos {
		selectedNames[r.Name] = true
	}
	for _, r := range availableRepos {
		if !selectedNames[r.Name] {
			continue
		}
		for _, pw := range r.Spec.Guardrails.ProtectedWorkloads {
			add(pw.Name)
		}
	}
	return out
}

func adaptV1Beta1SecretRef(ref *faberv1beta1.SecretKeyRef) *SecretRef {
	if ref == nil {
		return nil
	}
	return &SecretRef{
		Name: strings.TrimSpace(ref.Name),
		Key:  strings.TrimSpace(ref.Key),
	}
}
