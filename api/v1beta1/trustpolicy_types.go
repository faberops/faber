package v1beta1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// TrustPolicySelector selects which Automations in a namespace a TrustPolicy governs.
// An empty selector matches all Automations in the TrustPolicy namespace.
type TrustPolicySelector struct {
	// MatchLabels selects Automations carrying all specified labels.
	// +kubebuilder:validation:MaxProperties=32
	// +optional
	MatchLabels map[string]string `json:"matchLabels,omitempty"`

	// MatchAutomations selects Automations by exact metadata.name.
	// +kubebuilder:validation:MaxItems=64
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=253
	// +optional
	MatchAutomations []string `json:"matchAutomations,omitempty"`

	// MatchNamespaces restricts applicability to Automations targeting these namespaces.
	// +kubebuilder:validation:MaxItems=64
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=63
	// +optional
	MatchNamespaces []string `json:"matchNamespaces,omitempty"`
}

// ActionCeilingRule sets the maximum trust level allowed for a specific ActionKind
// and optional list of workload names or globs.
type ActionCeilingRule struct {
	// ActionKind selects the Playbook action kind governed by this ceiling rule.
	ActionKind ActionKind `json:"actionKind"`

	// Ceiling sets the maximum permitted TrustLevel for matching actions.
	Ceiling TrustLevel `json:"ceiling"`

	// Workloads optionally narrows this ceiling rule to matching workload names.
	// +kubebuilder:validation:MaxItems=64
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=253
	// +optional
	Workloads []string `json:"workloads,omitempty"`
}

// PromotionCriteria defines the evidence-gated verification thresholds required
// before an action earns higher autonomy (HITL to AITL, or AITL to Auto).
// Promotion reads exclusively from verified AutomationRun outcomes, never from memory.
type PromotionCriteria struct {
	// MinVerified sets the minimum count of Verified outcomes required within WindowDays.
	// +kubebuilder:default=10
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=1000
	// +optional
	MinVerified int32 `json:"minVerified,omitempty"`

	// MaxReverted sets the maximum Reverted or Failed outcomes allowed within WindowDays.
	// +kubebuilder:default=0
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=100
	// +optional
	MaxReverted int32 `json:"maxReverted,omitempty"`

	// MinPrecision sets the minimum verified precision ratio (0 to 1) as a decimal string.
	// +kubebuilder:default="0.95"
	// +kubebuilder:validation:Pattern=`^(0(\.[0-9]+)?|1(\.0+)?)$`
	// +kubebuilder:validation:MaxLength=16
	// +optional
	MinPrecision string `json:"minPrecision,omitempty"`

	// WindowDays sets the rolling evaluation window in days for verified outcomes.
	// +kubebuilder:default=30
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=365
	// +optional
	WindowDays int32 `json:"windowDays,omitempty"`

	// AutoPromote enables automatic promotion once criteria are satisfied.
	// Defaults to false so promotion requires explicit human approval.
	// +kubebuilder:default=false
	// +optional
	AutoPromote bool `json:"autoPromote,omitempty"`
}

// DemotionPolicy controls automatic earned trust demotion on post-check failure or PR revert.
// +kubebuilder:validation:XValidation:rule="!has(self.targetLevel) || self.targetLevel in ['Observe', 'HITL']",message="demotion targetLevel must be Observe or HITL"
type DemotionPolicy struct {
	// OnPostCheckFailure automatically demotes earned trust when post-action verification fails.
	// Defaults to true when omitted.
	// +kubebuilder:default=true
	// +optional
	OnPostCheckFailure *bool `json:"onPostCheckFailure,omitempty"`

	// OnRevert automatically demotes earned trust when a merged PR or action is reverted.
	// Defaults to true when omitted.
	// +kubebuilder:default=true
	// +optional
	OnRevert *bool `json:"onRevert,omitempty"`

	// TargetLevel sets the trust level applied upon demotion (Observe or HITL). Defaults to HITL.
	// +kubebuilder:default="HITL"
	// +kubebuilder:validation:Enum=Observe;HITL
	// +optional
	TargetLevel TrustLevel `json:"targetLevel,omitempty"`
}

// EffectiveOnPostCheckFailure reports whether post-check failure triggers automatic demotion.
func (d *DemotionPolicy) EffectiveOnPostCheckFailure() bool {
	if d == nil || d.OnPostCheckFailure == nil {
		return true
	}
	return *d.OnPostCheckFailure
}

// EffectiveOnRevert reports whether PR or action revert triggers automatic demotion.
func (d *DemotionPolicy) EffectiveOnRevert() bool {
	if d == nil || d.OnRevert == nil {
		return true
	}
	return *d.OnRevert
}

// EffectiveTargetLevel returns TargetLevel when set to Observe or HITL, otherwise HITL.
func (d *DemotionPolicy) EffectiveTargetLevel() TrustLevel {
	if d != nil && (d.TargetLevel == TrustLevelObserve || d.TargetLevel == TrustLevelHITL) {
		return d.TargetLevel
	}
	return TrustLevelHITL
}

// ActionBudgetConfig caps mutating action volume and daily spend under a TrustPolicy.
type ActionBudgetConfig struct {
	// MaxActionsPerHour caps mutating actions executed within a rolling 1-hour window.
	// +kubebuilder:validation:Minimum=1
	// +optional
	MaxActionsPerHour int32 `json:"maxActionsPerHour,omitempty"`

	// MaxActionsPerDay caps mutating actions executed within a rolling 24-hour window.
	// +kubebuilder:validation:Minimum=1
	// +optional
	MaxActionsPerDay int32 `json:"maxActionsPerDay,omitempty"`

	// MaxCostUSDPerDay caps daily USD spend across governed automations as a decimal string.
	// +kubebuilder:validation:Pattern=`^[0-9]+(\.[0-9]+)?$`
	// +kubebuilder:validation:MaxLength=32
	// +optional
	MaxCostUSDPerDay string `json:"maxCostUsdPerDay,omitempty"`
}

// TrustPolicyApprovers configures verified actors, groups, and quorum rules for HITL approvals.
type TrustPolicyApprovers struct {
	// MinVotes sets the minimum number of distinct verified approvals required (1 to 5).
	// +kubebuilder:default=1
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=5
	// +optional
	MinVotes int32 `json:"minVotes,omitempty"`

	// AllowedActors lists verified usernames or emails permitted to approve or reject runs.
	// +kubebuilder:validation:MaxItems=50
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=256
	// +optional
	AllowedActors []string `json:"allowedActors,omitempty"`

	// AllowedGroups lists verified OIDC or Kubernetes groups permitted to approve or reject runs.
	// +kubebuilder:validation:MaxItems=50
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=256
	// +optional
	AllowedGroups []string `json:"allowedGroups,omitempty"`

	// RequireDistinctApprover requires the approver to differ from the actor who triggered the run.
	// +optional
	RequireDistinctApprover bool `json:"requireDistinctApprover,omitempty"`
}

// EffectiveMinVotes returns MinVotes when positive, otherwise 1.
func (a *TrustPolicyApprovers) EffectiveMinVotes() int32 {
	if a == nil || a.MinVotes <= 0 {
		return 1
	}
	return a.MinVotes
}

// TrustPolicySpec defines RBAC-separated security governance for Automations in a namespace:
// autonomy ceilings, protected workloads, evidence-gated promotion and automatic demotion,
// action budgets, change freeze windows, approver quorum, and emergency kill switch.
type TrustPolicySpec struct {
	// Selector identifies which Automations this TrustPolicy governs. Empty selects all Automations in the namespace.
	// +optional
	Selector *TrustPolicySelector `json:"selector,omitempty"`

	// DefaultCeiling sets the default autonomy ceiling applied when no narrower actionCeiling matches.
	// Defaults to HITL.
	// +kubebuilder:default="HITL"
	// +optional
	DefaultCeiling TrustLevel `json:"defaultCeiling,omitempty"`

	// ActionCeilings sets explicit autonomy ceilings per action kind and optional workload list.
	// +kubebuilder:validation:MaxItems=32
	// +optional
	ActionCeilings []ActionCeilingRule `json:"actionCeilings,omitempty"`

	// ProtectedWorkloads declares sensitive workloads capped at HITL or Observe.
	// +kubebuilder:validation:MaxItems=64
	// +optional
	ProtectedWorkloads []ProtectedWorkloadSelector `json:"protectedWorkloads,omitempty"`

	// Promotion configures evidence-gated verification criteria for earning higher autonomy.
	// +optional
	Promotion *PromotionCriteria `json:"promotion,omitempty"`

	// Demotion configures automatic demotion on post-check failure or PR revert.
	// +optional
	Demotion *DemotionPolicy `json:"demotion,omitempty"`

	// Budgets caps mutating action volume and daily cost across governed automations.
	// +optional
	Budgets *ActionBudgetConfig `json:"budgets,omitempty"`

	// ChangeFreeze defines recurring windows during which effective autonomy is capped to Observe.
	// +kubebuilder:validation:MaxItems=32
	// +optional
	ChangeFreeze []ChangeFreezeWindow `json:"changeFreeze,omitempty"`

	// Approvers configures verified actors, groups, and quorum rules for HITL approvals.
	// +optional
	Approvers *TrustPolicyApprovers `json:"approvers,omitempty"`

	// KillSwitch immediately caps all governed automations to Observe with zero mutations when true.
	// +optional
	KillSwitch bool `json:"killSwitch,omitempty"`
}

// TrustPolicyStatus defines the observed status of a TrustPolicy.
type TrustPolicyStatus struct {
	// ObservedGeneration is the most recent generation observed by the controller.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// MatchedAutomations counts Automations currently governed by this TrustPolicy.
	// +kubebuilder:validation:Minimum=0
	// +optional
	MatchedAutomations int32 `json:"matchedAutomations,omitempty"`

	// FreezeActive reports whether any configured ChangeFreeze window is currently active.
	// +optional
	FreezeActive bool `json:"freezeActive,omitempty"`

	// Conditions represent the latest available observations of the trust policy state.
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:storageversion
// +kubebuilder:resource:shortName=ftp,categories=faber
// +kubebuilder:printcolumn:name="Ceiling",type="string",JSONPath=".spec.defaultCeiling"
// +kubebuilder:printcolumn:name="KillSwitch",type="boolean",JSONPath=".spec.killSwitch"
// +kubebuilder:printcolumn:name="Freeze",type="boolean",JSONPath=".status.freezeActive"
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp"

// TrustPolicy is an optional RBAC-separated security governance resource controlling
// autonomy ceilings, promotion and demotion criteria, budgets, change freezes,
// approver quorums, and emergency kill switches.
type TrustPolicy struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   TrustPolicySpec   `json:"spec,omitempty"`
	Status TrustPolicyStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// TrustPolicyList contains a list of TrustPolicy.
type TrustPolicyList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []TrustPolicy `json:"items"`
}
