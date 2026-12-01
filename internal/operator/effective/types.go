package effective

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// TrustLevel enumerates the ordered progressive autonomy levels enforced by
// Faber before executing a write action.
type TrustLevel string

const (
	// TrustLevelObserve records proposed plans and diffs without executing mutations.
	TrustLevelObserve TrustLevel = "Observe"
	// TrustLevelHITL pauses execution in WaitingApproval for verified human sign-off.
	TrustLevelHITL TrustLevel = "HITL"
	// TrustLevelAITL requires an independent verifier and deterministic safety gates before executing.
	TrustLevelAITL TrustLevel = "AITL"
	// TrustLevelAuto executes automatically after deterministic policy and evidence gates pass.
	TrustLevelAuto TrustLevel = "Auto"
)

// IsValid reports whether l is a recognized TrustLevel.
func (l TrustLevel) IsValid() bool {
	switch l {
	case TrustLevelObserve, TrustLevelHITL, TrustLevelAITL, TrustLevelAuto:
		return true
	default:
		return false
	}
}

// Rank returns the monotonic autonomy rank (Observe=0, HITL=1, AITL=2, Auto=3).
// Invalid values return -1.
func (l TrustLevel) Rank() int {
	switch l {
	case TrustLevelObserve:
		return 0
	case TrustLevelHITL:
		return 1
	case TrustLevelAITL:
		return 2
	case TrustLevelAuto:
		return 3
	default:
		return -1
	}
}

// ParseTrustLevel normalizes a trust level string. Unrecognized values return empty string.
func ParseTrustLevel(raw string) TrustLevel {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "observe":
		return TrustLevelObserve
	case "hitl":
		return TrustLevelHITL
	case "aitl":
		return TrustLevelAITL
	case "auto":
		return TrustLevelAuto
	default:
		return ""
	}
}

// MinTrust returns the lowest-autonomy valid TrustLevel among levels.
// When no valid level is supplied, it fails closed to TrustLevelHITL.
func MinTrust(levels ...TrustLevel) TrustLevel {
	var (
		best    TrustLevel
		hasBest bool
	)
	for _, lvl := range levels {
		if !lvl.IsValid() {
			continue
		}
		if !hasBest || lvl.Rank() < best.Rank() {
			best = lvl
			hasBest = true
		}
	}
	if !hasBest {
		return TrustLevelHITL
	}
	return best
}

// SecretRef identifies a key inside a Kubernetes Secret in the owning namespace.
type SecretRef struct {
	Name string
	Key  string
}

// IsEmpty reports whether either Secret Name or Key is unset.
func (s SecretRef) IsEmpty() bool {
	return strings.TrimSpace(s.Name) == "" || strings.TrimSpace(s.Key) == ""
}

// ConnectorType classifies external endpoints used by an automation.
type ConnectorType string

// Supported external ConnectorType values.
const (
	ConnectorTypeLLM          ConnectorType = "llm"
	ConnectorTypeMCP          ConnectorType = "mcp"
	ConnectorTypeWebhook      ConnectorType = "webhook"
	ConnectorTypeMatrix       ConnectorType = "matrix"
	ConnectorTypeSlack        ConnectorType = "slack"
	ConnectorTypeDiscord      ConnectorType = "discord"
	ConnectorTypeApprise      ConnectorType = "apprise"
	ConnectorTypeAlertmanager ConnectorType = "alertmanager"
	ConnectorTypeGrafana      ConnectorType = "grafana"
	ConnectorTypePagerDuty    ConnectorType = "pagerduty"
	ConnectorTypePrometheus   ConnectorType = "prometheus"
	ConnectorTypeLoki         ConnectorType = "loki"
	ConnectorTypeVictoriaLogs ConnectorType = "victorialogs"
	ConnectorTypeHubble       ConnectorType = "hubble"
	ConnectorTypeTetragon     ConnectorType = "tetragon"
	ConnectorTypeOCI          ConnectorType = "oci"
)

// ConnectorCapability describes what an automation may do over a connector.
type ConnectorCapability string

// Supported ConnectorCapability values.
const (
	ConnectorCapabilityRead    ConnectorCapability = "read"
	ConnectorCapabilityNotify  ConnectorCapability = "notify"
	ConnectorCapabilityWrite   ConnectorCapability = "write"
	ConnectorCapabilityTrigger ConnectorCapability = "trigger"
)

// EffectiveConnector represents a single resolved external endpoint and its
// credential reference, capabilities, and protocol metadata.
type EffectiveConnector struct { //nolint:revive // Intentional Effective* domain seam type name.
	Name         string
	Namespace    string
	Type         ConnectorType
	Protocol     string
	URL          string
	SecretRef    *SecretRef
	Capabilities []ConnectorCapability
	Default      bool
	AllowedTools []string
	RoomID       string
	Events       []string
	Metadata     map[string]string
}

// HasCapability reports whether the connector grants cap.
func (c EffectiveConnector) HasCapability(cap ConnectorCapability) bool {
	return slices.Contains(c.Capabilities, cap)
}

// Model holds the resolved primary, fallback, and verifier models bound
// to an LLM connector.
type Model struct {
	ConnectorName   string
	Primary         string
	Fallback        string
	Verifier        string
	ReasoningEffort string
	MaxOutputTokens int32
}

// EffectiveRepository represents a resolved Git repository binding, forge
// coordinates, hard diff guardrails, and sandbox validation profile.
type EffectiveRepository struct { //nolint:revive // Intentional Effective* domain seam type name.
	Name                     string
	Namespace                string
	Kind                     string
	Provider                 string
	URL                      string
	APIBaseURL               string
	Owner                    string
	Repo                     string
	DefaultBranch            string
	BranchPrefix             string
	AuthMode                 string
	SecretRef                *SecretRef
	AllowPaths               []string
	DenyPaths                []string
	MaxChangedFiles          int32
	MaxChangedLines          int32
	RequireValidation        bool
	SandboxEnabled           bool
	SandboxVariant           string
	SandboxTemplateNamespace string
	SandboxTemplateName      string
	ValidationProfiles       []string
}

// BlastRadius defines deterministic mutation caps for one action.
type BlastRadius struct {
	Kinds           []string
	Verbs           []string
	Namespaces      []string
	MaxObjects      int32
	MinReplicas     *int32
	MaxReplicas     *int32
	MaxReplicaDelta int32
	Paths           []string
	MaxFiles        int32
	MaxLines        int32
}

// RollbackContract defines post-action verification and rollback requirements
// for one action.
type RollbackContract struct {
	Required         bool
	SnapshotRequired bool
	PostCheckEnabled bool
	PostCheckDelay   time.Duration
	PostCheckTimeout time.Duration
	OnFailure        string
}

// EffectiveAction describes one resolved post-run action route with its
// requested trust, autonomy ceiling, blast radius, and rollback contract.
type EffectiveAction struct { //nolint:revive // Intentional Effective* domain seam type name.
	Name           string
	Kind           string
	When           string
	Target         string
	RequestedTrust TrustLevel
	Ceiling        TrustLevel
	BlastRadius    BlastRadius
	Rollback       RollbackContract
	Draft          bool
	AutoMerge      bool
	Labels         []string
	AllowedAuthors []string
	DedupeByTitle  bool
	MaxDepth       int32
}

// IsMutating reports whether the action mutates external or cluster state.
func (a EffectiveAction) IsMutating() bool {
	switch strings.ToLower(strings.TrimSpace(a.Kind)) {
	case "openpr", "open_pr", "create_issue", "webhook", "k8s_action", "comment_on_pr", "push_to_pr":
		return true
	default:
		return false
	}
}

// FreezeWindow describes one recurring change freeze interval.
type FreezeWindow struct {
	Name       string
	DaysOfWeek []string
	StartHour  int32
	EndHour    int32
	Timezone   string
	Mode       string
}

// ApproverPolicy describes ownership ACL subjects and quorum rules for HITL approvals.
type ApproverPolicy struct {
	Configured              bool
	Users                   []string
	Groups                  []string
	RequireDistinctApprover bool
	MinApprovals            int32
}

// EffectiveMinApprovals returns MinApprovals when positive, otherwise 1.
func (a ApproverPolicy) EffectiveMinApprovals() int32 {
	if a.MinApprovals <= 0 {
		return 1
	}
	return a.MinApprovals
}

// EffectiveTrust captures the resolved trust inputs, autonomy ceilings, change
// freeze windows, and approver quorum rules for an automation.
type EffectiveTrust struct { //nolint:revive // Intentional Effective* domain seam type name.
	Requested        TrustLevel
	Ceiling          TrustLevel
	PolicyCeiling    TrustLevel
	Earned           TrustLevel
	Effective        TrustLevel
	PlaybookVerified bool
	ShadowMode       bool
	FreezeWindows    []FreezeWindow
	Approvers        ApproverPolicy
	DecisionSummary  string
}

// ComputeEffective evaluates the single deterministic trust formula:
//
//	effective = min(Requested, Ceiling, PolicyCeiling, Earned)
//
// ShadowMode overrides the result to TrustLevelObserve for v1alpha1 parity.
// Unset Requested defaults to TrustLevelHITL.
func (t EffectiveTrust) ComputeEffective() (TrustLevel, string) {
	if t.ShadowMode {
		return TrustLevelObserve, "Observe: shadowMode enabled"
	}

	req := t.Requested
	if !req.IsValid() {
		req = TrustLevelHITL
	}

	eff := req
	limiting := "requested"

	if t.Ceiling.IsValid() && t.Ceiling.Rank() < eff.Rank() {
		eff = t.Ceiling
		limiting = "action ceiling"
	}
	if t.PolicyCeiling.IsValid() && t.PolicyCeiling.Rank() < eff.Rank() {
		eff = t.PolicyCeiling
		limiting = "trust policy ceiling"
	}
	if t.Earned.IsValid() && t.Earned.Rank() < eff.Rank() {
		eff = t.Earned
		limiting = "earned trust"
	}

	return eff, fmt.Sprintf("%s: limited by %s", eff, limiting)
}

// EffectiveTarget describes one resolved Kubernetes inspection or target cluster scope.
type EffectiveTarget struct { //nolint:revive // Intentional Effective* domain seam type name.
	Cluster          string
	ClusterNamespace string
	Namespaces       []string
	APIGroups        []string
	Resources        []string
	Verbs            []string
}

// IsLocal reports whether this target refers to the local controller cluster.
func (t EffectiveTarget) IsLocal() bool {
	c := strings.TrimSpace(t.Cluster)
	return c == "" || strings.EqualFold(c, "local")
}

// EffectiveLimits holds resolved execution governor caps and rate-control windows.
type EffectiveLimits struct { //nolint:revive // Intentional Effective* domain seam type name.
	MaxSteps        int32
	MaxInputTokens  int64
	MaxOutputTokens int64
	MaxCostUSD      string
	Timeout         time.Duration
	ToolOutputBytes int32
	MaxConcurrent   int32
	Cooldown        time.Duration
	SettleWindow    time.Duration
	MaxRunsPerKey   int32
	MaxQueuedRuns   int32
}

// EffectiveMaxConcurrent returns MaxConcurrent when positive, otherwise 1.
func (l EffectiveLimits) EffectiveMaxConcurrent() int {
	if l.MaxConcurrent <= 0 {
		return 1
	}
	return int(l.MaxConcurrent)
}

// Correlation holds resolved cross-service incident correlation parameters.
type Correlation struct {
	Enabled      bool
	Window       time.Duration
	GroupBy      string
	MaxGroupSize int32
}

// EffectiveAutomation is the version-agnostic resolved automation specification
// consumed across the operator controller seam.
type EffectiveAutomation struct { //nolint:revive // Intentional Effective* domain seam type name.
	SourceAPIVersion   string
	Name               string
	Namespace          string
	PlaybookName       string
	PlaybookVerified   bool
	Model              Model
	Connectors         []EffectiveConnector
	Repositories       []EffectiveRepository
	Actions            []EffectiveAction
	Trust              EffectiveTrust
	Targets            []EffectiveTarget
	Limits             EffectiveLimits
	Correlation        Correlation
	OutputSchema       []byte
	DedupeKeyExpr      string
	CloseStalePRs      bool
	ProtectedWorkloads []string
}

// Validate checks structural invariants on the resolved EffectiveAutomation.
func (a *EffectiveAutomation) Validate() error {
	if a == nil {
		return errors.New("effective automation is nil")
	}
	if strings.TrimSpace(a.Name) == "" {
		return errors.New("effective automation name is required")
	}
	if strings.TrimSpace(a.Namespace) == "" {
		return errors.New("effective automation namespace is required")
	}
	if a.Trust.Requested != "" && !a.Trust.Requested.IsValid() {
		return fmt.Errorf("invalid requested trust level %q", a.Trust.Requested)
	}
	if a.Trust.Ceiling != "" && !a.Trust.Ceiling.IsValid() {
		return fmt.Errorf("invalid trust ceiling %q", a.Trust.Ceiling)
	}
	if a.Trust.PolicyCeiling != "" && !a.Trust.PolicyCeiling.IsValid() {
		return fmt.Errorf("invalid trust policy ceiling %q", a.Trust.PolicyCeiling)
	}
	if a.Trust.Earned != "" && !a.Trust.Earned.IsValid() {
		return fmt.Errorf("invalid earned trust level %q", a.Trust.Earned)
	}
	if a.Trust.Effective != "" && !a.Trust.Effective.IsValid() {
		return fmt.Errorf("invalid effective trust level %q", a.Trust.Effective)
	}
	if a.Limits.MaxSteps < 0 || a.Limits.MaxInputTokens < 0 || a.Limits.MaxOutputTokens < 0 || a.Limits.Timeout < 0 {
		return errors.New("effective limits must not be negative")
	}
	for i, act := range a.Actions {
		if strings.TrimSpace(act.Kind) == "" {
			return fmt.Errorf("action[%d]: kind is required", i)
		}
		if act.RequestedTrust != "" && !act.RequestedTrust.IsValid() {
			return fmt.Errorf("action[%d] (%s): invalid requested trust %q", i, act.Name, act.RequestedTrust)
		}
		if act.Ceiling != "" && !act.Ceiling.IsValid() {
			return fmt.Errorf("action[%d] (%s): invalid ceiling %q", i, act.Name, act.Ceiling)
		}
	}
	return nil
}

// ConnectorsByType returns all connectors matching the given ConnectorType.
func (a *EffectiveAutomation) ConnectorsByType(typ ConnectorType) []EffectiveConnector {
	if a == nil || len(a.Connectors) == 0 {
		return nil
	}
	var out []EffectiveConnector
	for _, c := range a.Connectors {
		if c.Type == typ {
			out = append(out, c)
		}
	}
	return out
}

// PrimaryRepository returns the first bound repository, or nil when none is bound.
func (a *EffectiveAutomation) PrimaryRepository() *EffectiveRepository {
	if a == nil || len(a.Repositories) == 0 {
		return nil
	}
	cp := a.Repositories[0]
	return &cp
}

// ActionByName returns the first resolved action matching name.
func (a *EffectiveAutomation) ActionByName(name string) (*EffectiveAction, bool) {
	if a == nil {
		return nil, false
	}
	needle := strings.TrimSpace(name)
	for i := range a.Actions {
		if a.Actions[i].Name == needle {
			cp := a.Actions[i]
			return &cp, true
		}
	}
	return nil, false
}

// EffectiveTrustForAction resolves the effective trust level for a named action
// by intersecting automation-level trust ceilings with the action's requested
// trust and ceiling.
func (a *EffectiveAutomation) EffectiveTrustForAction(actionName string) TrustLevel {
	if a == nil {
		return TrustLevelHITL
	}
	trust := a.Trust
	if act, ok := a.ActionByName(actionName); ok {
		if act.RequestedTrust.IsValid() {
			trust.Requested = act.RequestedTrust
		}
		if act.Ceiling.IsValid() {
			if !trust.Ceiling.IsValid() || act.Ceiling.Rank() < trust.Ceiling.Rank() {
				trust.Ceiling = act.Ceiling
			}
		}
	}
	eff, _ := trust.ComputeEffective()
	return eff
}

// HasMutatingAction reports whether any configured action can mutate state.
func (a *EffectiveAutomation) HasMutatingAction() bool {
	if a == nil {
		return false
	}
	for _, act := range a.Actions {
		if act.IsMutating() {
			return true
		}
	}
	return false
}
