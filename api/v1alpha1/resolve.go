package v1alpha1

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// DefaultMaxOutputTokens is the fallback per-turn output token ceiling when
// neither the policy nor its resolved ModelProfile specifies maxOutputTokens.
const DefaultMaxOutputTokens int32 = 4096

// ResolvedModel holds the effective model and endpoint configuration after
// applying inline MaintenancePolicy overrides over a ModelProfile.
type ResolvedModel struct {
	ProfileName     string              `json:"profileName,omitempty"`
	Endpoint        ModelEndpointConfig `json:"endpoint"`
	Primary         string              `json:"primary"`
	Fallback        string              `json:"fallback,omitempty"`
	Verifier        string              `json:"verifier,omitempty"`
	ReasoningEffort string              `json:"reasoningEffort,omitempty"`
	MaxOutputTokens int32               `json:"maxOutputTokens,omitempty"`
}

// ResolvedTools holds the effective composed MCP servers and Kubernetes scopes
// after merging repository defaults, policy profileRefs and inline tools.
type ResolvedTools struct {
	ProfileNames []string          `json:"profileNames,omitempty"`
	MCP          []MCPServerConfig `json:"mcp,omitempty"`
	Kubernetes   []K8sToolScope    `json:"kubernetes,omitempty"`
}

// ResolvedNotifications holds the effective composed outbound notification
// targets after merging repository default NotificationProfiles, PolicyTemplate
// profiles and inline targets, and MaintenancePolicy profiles and inline targets.
type ResolvedNotifications struct {
	ProfileNames []string             `json:"profileNames,omitempty"`
	Targets      []NotificationTarget `json:"targets,omitempty"`
}

// EffectiveModelProfileName returns the ModelProfile name to apply for policy
// and repo, following precedence: policy.spec.model.profileRef over
// repo.spec.defaultModelProfileRef.
func EffectiveModelProfileName(repo *GitOpsRepository, policy *MaintenancePolicy) string {
	if policy != nil && policy.Spec.Model.ProfileRef != nil {
		if name := strings.TrimSpace(policy.Spec.Model.ProfileRef.Name); name != "" {
			return name
		}
	}
	if repo != nil && repo.Spec.DefaultModelProfileRef != nil {
		if name := strings.TrimSpace(repo.Spec.DefaultModelProfileRef.Name); name != "" {
			return name
		}
	}
	return ""
}

// EffectiveToolProfileNames returns the ordered ToolProfile names to apply for
// repo and policy, with repository defaults first and policy profileRefs second
// so policy profiles override repository defaults.
func EffectiveToolProfileNames(repo *GitOpsRepository, policy *MaintenancePolicy) []string {
	var raw []string
	if repo != nil {
		for _, ref := range repo.Spec.DefaultToolProfileRefs {
			if name := strings.TrimSpace(ref.Name); name != "" {
				raw = append(raw, name)
			}
		}
	}
	if policy != nil {
		for _, ref := range policy.Spec.Tools.ProfileRefs {
			if name := strings.TrimSpace(ref.Name); name != "" {
				raw = append(raw, name)
			}
		}
	}
	if len(raw) == 0 {
		return nil
	}
	// Keep the last occurrence of any repeated profile name so later refs keep precedence.
	out := make([]string, 0, len(raw))
	for i, name := range raw {
		if slices.Contains(raw[i+1:], name) {
			continue
		}
		out = append(out, name)
	}
	return out
}

// ResolveModel merges an optional ModelProfile with inline MaintenancePolicy.spec.model
// overrides and validates that the effective endpoint, API key Secret reference
// and primary model are all populated.
func ResolveModel(policy *MaintenancePolicy, profile *ModelProfile) (ResolvedModel, error) {
	if policy == nil {
		return ResolvedModel{}, errors.New("policy is required")
	}

	var res ResolvedModel
	if profile != nil {
		res.ProfileName = profile.Name
		res.Endpoint = ModelEndpointConfig{
			BaseURL:  strings.TrimSpace(profile.Spec.Endpoint.BaseURL),
			Protocol: profile.Spec.Endpoint.Protocol,
			APIKeySecretRef: SecretKeyRef{
				Name: strings.TrimSpace(profile.Spec.Endpoint.APIKeySecretRef.Name),
				Key:  strings.TrimSpace(profile.Spec.Endpoint.APIKeySecretRef.Key),
			},
		}
		res.Primary = strings.TrimSpace(profile.Spec.Primary)
		res.Fallback = strings.TrimSpace(profile.Spec.Fallback)
		res.Verifier = strings.TrimSpace(profile.Spec.Verifier)
		res.ReasoningEffort = strings.TrimSpace(profile.Spec.ReasoningEffort)
		res.MaxOutputTokens = profile.Spec.MaxOutputTokens
	}

	m := policy.Spec.Model
	if m.EndpointRef != nil {
		if base := strings.TrimSpace(m.EndpointRef.BaseURL); base != "" {
			res.Endpoint.BaseURL = base
		}
		if m.EndpointRef.Protocol != "" {
			res.Endpoint.Protocol = m.EndpointRef.Protocol
		}
		if name := strings.TrimSpace(m.EndpointRef.APIKeySecretRef.Name); name != "" {
			res.Endpoint.APIKeySecretRef.Name = name
		}
		if key := strings.TrimSpace(m.EndpointRef.APIKeySecretRef.Key); key != "" {
			res.Endpoint.APIKeySecretRef.Key = key
		}
	}
	if res.Endpoint.Protocol == "" {
		res.Endpoint.Protocol = ModelProtocolOpenAI
	}
	if primary := strings.TrimSpace(m.Primary); primary != "" {
		res.Primary = primary
	}
	if fallback := strings.TrimSpace(m.Fallback); fallback != "" {
		res.Fallback = fallback
	}
	if verifier := strings.TrimSpace(m.Verifier); verifier != "" {
		res.Verifier = verifier
	}
	isTier1 := policy.Spec.Tools.Sandbox != nil && policy.Spec.Tools.Sandbox.Enabled
	if m.DisableVerifier || !isTier1 {
		res.Verifier = ""
	}
	if effort := strings.TrimSpace(m.ReasoningEffort); effort != "" {
		res.ReasoningEffort = effort
	}
	if m.MaxOutputTokens > 0 {
		res.MaxOutputTokens = m.MaxOutputTokens
	}
	if res.MaxOutputTokens <= 0 {
		res.MaxOutputTokens = DefaultMaxOutputTokens
	}

	if res.Endpoint.BaseURL == "" {
		return ResolvedModel{}, errors.New("model endpoint baseUrl is required (configure inline spec.model.endpointRef, spec.model.profileRef, or repository defaultModelProfileRef)")
	}
	if res.Endpoint.APIKeySecretRef.Name == "" || res.Endpoint.APIKeySecretRef.Key == "" {
		return ResolvedModel{}, errors.New("model endpoint apiKeySecretRef name and key are required")
	}
	if res.Primary == "" {
		return ResolvedModel{}, errors.New("model primary is required (configure inline spec.model.primary, spec.model.profileRef, or repository defaultModelProfileRef)")
	}
	return res, nil
}

// ResolveLimits merges non-zero governor limits from MaintenancePolicy.spec.limits
// over non-zero defaults from ModelProfile.spec.defaultLimits.
func ResolveLimits(policy *MaintenancePolicy, profile *ModelProfile) RunLimits {
	var out RunLimits
	if profile != nil && profile.Spec.DefaultLimits != nil {
		dl := profile.Spec.DefaultLimits
		if dl.MaxSteps > 0 {
			out.MaxSteps = dl.MaxSteps
		}
		if dl.MaxInputTokens > 0 {
			out.MaxInputTokens = dl.MaxInputTokens
		}
		if dl.MaxOutputTokens > 0 {
			out.MaxOutputTokens = dl.MaxOutputTokens
		}
		if v := strings.TrimSpace(dl.MaxCostUSD); v != "" {
			out.MaxCostUSD = v
		}
		if dl.Timeout != nil && dl.Timeout.Duration > 0 {
			cp := *dl.Timeout
			out.Timeout = &cp
		}
		if dl.ToolOutputBytes > 0 {
			out.ToolOutputBytes = dl.ToolOutputBytes
		}
	}
	if policy != nil {
		pl := policy.Spec.Limits
		if pl.MaxSteps > 0 {
			out.MaxSteps = pl.MaxSteps
		}
		if pl.MaxInputTokens > 0 {
			out.MaxInputTokens = pl.MaxInputTokens
		}
		if pl.MaxOutputTokens > 0 {
			out.MaxOutputTokens = pl.MaxOutputTokens
		}
		if v := strings.TrimSpace(pl.MaxCostUSD); v != "" {
			out.MaxCostUSD = v
		}
		if pl.Timeout != nil && pl.Timeout.Duration > 0 {
			cp := *pl.Timeout
			out.Timeout = &cp
		}
		if pl.ToolOutputBytes > 0 {
			out.ToolOutputBytes = pl.ToolOutputBytes
		}
	}
	return out
}

// ValidateK8sToolScopes verifies that no Kubernetes tool scope grants access
// to core v1 Secret resources.
func ValidateK8sToolScopes(scopes []K8sToolScope) error {
	for i, s := range scopes {
		if len(s.Resources) == 0 {
			return fmt.Errorf("kubernetes[%d]: resources must not be empty", i)
		}
		hasCoreGroup := len(s.APIGroups) == 0
		for _, g := range s.APIGroups {
			norm := strings.TrimSpace(g)
			if norm == "" || norm == "*" || strings.EqualFold(norm, "v1") {
				hasCoreGroup = true
				break
			}
		}
		if !hasCoreGroup {
			continue
		}
		for _, r := range s.Resources {
			norm := strings.ToLower(strings.TrimSpace(r))
			if norm == "*" || norm == "secret" || norm == "secrets" || strings.HasPrefix(norm, "secret/") || strings.HasPrefix(norm, "secrets/") {
				return fmt.Errorf("kubernetes[%d]: core v1 Secret access is unconditionally forbidden (resource %q)", i, r)
			}
		}
	}
	return nil
}

// DeduplicateK8sToolScopes removes equivalent Kubernetes tool scopes while
// preserving first-seen deterministic order. Comparison is order-insensitive
// across apiGroups, resources, namespaces and verbs (with omitted verbs treated
// as the default read-only set get and list, and omitted apiGroups treated as
// the core group).
func DeduplicateK8sToolScopes(scopes []K8sToolScope) []K8sToolScope {
	if len(scopes) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(scopes))
	out := make([]K8sToolScope, 0, len(scopes))
	for _, sc := range scopes {
		key := k8sToolScopeDedupeKey(sc)
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, *sc.DeepCopy())
	}
	return out
}

func k8sToolScopeDedupeKey(sc K8sToolScope) string {
	groups := make([]string, 0, len(sc.APIGroups))
	if len(sc.APIGroups) == 0 {
		groups = append(groups, "")
	} else {
		for _, g := range sc.APIGroups {
			groups = append(groups, strings.TrimSpace(g))
		}
		slices.Sort(groups)
		groups = slices.Compact(groups)
	}

	resources := make([]string, 0, len(sc.Resources))
	for _, r := range sc.Resources {
		if norm := strings.ToLower(strings.TrimSpace(r)); norm != "" {
			resources = append(resources, norm)
		}
	}
	slices.Sort(resources)
	resources = slices.Compact(resources)

	namespaces := make([]string, 0, len(sc.Namespaces))
	for _, ns := range sc.Namespaces {
		if norm := strings.TrimSpace(ns); norm != "" {
			namespaces = append(namespaces, norm)
		}
	}
	slices.Sort(namespaces)
	namespaces = slices.Compact(namespaces)

	verbs := make([]string, 0, len(sc.Verbs))
	for _, v := range sc.Verbs {
		if norm := strings.ToLower(strings.TrimSpace(string(v))); norm != "" {
			verbs = append(verbs, norm)
		}
	}
	if len(verbs) == 0 {
		verbs = []string{string(K8sReadVerbGet), string(K8sReadVerbList)}
	} else {
		slices.Sort(verbs)
		verbs = slices.Compact(verbs)
	}

	return strings.Join(groups, "\x1f") + "\x1e" +
		strings.Join(resources, "\x1f") + "\x1e" +
		strings.Join(namespaces, "\x1f") + "\x1e" +
		strings.Join(verbs, "\x1f")
}

// ResolveTools composes ordered ToolProfiles with inline MaintenancePolicy tools.
// MCP servers are deduplicated by name with later definitions winning.
// Kubernetes scopes are unioned, deduplicated in first-seen deterministic order
// and unconditionally checked against core v1 Secret access.
func ResolveTools(profiles []*ToolProfile, inline ToolsConfig) (ResolvedTools, error) {
	var res ResolvedTools
	mcpByName := make(map[string]int)
	seenK8s := make(map[string]struct{})

	appendMCP := func(servers []MCPServerConfig) error {
		for _, srv := range servers {
			name := strings.TrimSpace(srv.Name)
			if name == "" {
				return errors.New("mcp server name is required")
			}
			cp := *srv.DeepCopy()
			cp.Name = name
			cp.URL = strings.TrimSpace(cp.URL)
			if idx, exists := mcpByName[name]; exists {
				res.MCP[idx] = cp
			} else {
				mcpByName[name] = len(res.MCP)
				res.MCP = append(res.MCP, cp)
			}
		}
		return nil
	}

	appendK8s := func(source string, scopes []K8sToolScope) error {
		if err := ValidateK8sToolScopes(scopes); err != nil {
			return fmt.Errorf("%s: %w", source, err)
		}
		for _, sc := range scopes {
			key := k8sToolScopeDedupeKey(sc)
			if _, dup := seenK8s[key]; dup {
				continue
			}
			seenK8s[key] = struct{}{}
			res.Kubernetes = append(res.Kubernetes, *sc.DeepCopy())
		}
		return nil
	}

	for _, prof := range profiles {
		if prof == nil {
			continue
		}
		res.ProfileNames = append(res.ProfileNames, prof.Name)
		if err := appendMCP(prof.Spec.MCP); err != nil {
			return ResolvedTools{}, fmt.Errorf("toolProfile %q: %w", prof.Name, err)
		}
		if err := appendK8s(fmt.Sprintf("toolProfile %q", prof.Name), prof.Spec.Kubernetes); err != nil {
			return ResolvedTools{}, err
		}
	}

	if err := appendMCP(inline.MCP); err != nil {
		return ResolvedTools{}, fmt.Errorf("policy tools: %w", err)
	}
	if err := appendK8s("policy tools", inline.Kubernetes); err != nil {
		return ResolvedTools{}, err
	}

	return res, nil
}

var defaultTier1OutputSchemaJSON = []byte(`{
  "type": "object",
  "required": ["action", "summary"],
  "properties": {
    "action": {
      "type": "string",
      "enum": ["noop", "notify", "open_pr"]
    },
    "prTitle": {
      "type": "string"
    },
    "summary": {
      "type": "string"
    },
    "rootCause": {
      "type": "string"
    },
    "targetPath": {
      "type": "string"
    },
    "lesson": {
      "type": "string"
    },
    "suggestedRule": {
      "type": "string"
    }
  }
}`)

var defaultTier0OutputSchemaJSON = []byte(`{
  "type": "object",
  "required": ["action", "summary"],
  "properties": {
    "action": {
      "type": "string",
      "enum": ["noop", "notify"]
    },
    "summary": {
      "type": "string"
    },
    "findings": {
      "type": "array",
      "items": {
        "type": "string"
      }
    },
    "recommendedAction": {
      "type": "string"
    }
  }
}`)

// DefaultTier1OutputSchema returns a fresh copy of the built-in PR JSON Schema
// used when a Tier 1 MaintenancePolicy omits spec.outputSchema.
func DefaultTier1OutputSchema() []byte {
	return append([]byte(nil), defaultTier1OutputSchemaJSON...)
}

// DefaultTier0OutputSchema returns a fresh copy of the built-in audit JSON Schema
// used when a Tier 0 MaintenancePolicy omits spec.outputSchema.
func DefaultTier0OutputSchema() []byte {
	return append([]byte(nil), defaultTier0OutputSchemaJSON...)
}

// ResolveEffectiveOutputSchemaAndRoutes returns the effective output JSON Schema
// and post-run CEL route rules for policy.
//
// When policy.Spec.OutputSchema is omitted, a built-in Tier 1 PR schema or Tier 0
// audit schema is selected based on whether sandbox execution is enabled.
// When both policy.Spec.OutputSchema and policy.Spec.Routes are omitted, a
// matching default OpenPR or Notify route is attached automatically.
// Policies specifying an explicit outputSchema or explicit routes remain unchanged.
func ResolveEffectiveOutputSchemaAndRoutes(policy *MaintenancePolicy) ([]byte, []RouteRule) {
	if policy == nil {
		return nil, nil
	}

	isTier1 := policy.Spec.Tools.Sandbox != nil && policy.Spec.Tools.Sandbox.Enabled
	hasExplicitSchema := policy.Spec.OutputSchema != nil && len(bytes.TrimSpace(policy.Spec.OutputSchema.Raw)) > 0

	var outputSchema []byte
	switch {
	case hasExplicitSchema:
		outputSchema = append([]byte(nil), policy.Spec.OutputSchema.Raw...)
	case isTier1:
		outputSchema = DefaultTier1OutputSchema()
	default:
		outputSchema = DefaultTier0OutputSchema()
	}

	if len(policy.Spec.Routes) > 0 {
		routes := make([]RouteRule, len(policy.Spec.Routes))
		for i := range policy.Spec.Routes {
			routes[i] = *policy.Spec.Routes[i].DeepCopy()
		}
		return outputSchema, routes
	}

	if hasExplicitSchema {
		return outputSchema, nil
	}

	if isTier1 {
		return outputSchema, []RouteRule{
			{
				Name:   "default-open-pr",
				When:   `output.action == "open_pr"`,
				Action: RouteActionOpenPR,
			},
		}
	}

	return outputSchema, []RouteRule{
		{
			Name:   "default-notify",
			When:   `output.action == "notify"`,
			Action: RouteActionNotify,
		},
	}
}

// ResolveNotifications merges outbound notification targets across all five
// precedence layers, with later layers overriding earlier targets with the same
// target.Name:
//  1. GitOpsRepository.spec.defaultNotificationProfileRefs
//  2. PolicyTemplate.spec.notificationProfileRefs
//  3. PolicyTemplate.spec.notifications
//  4. MaintenancePolicy.spec.notificationProfileRefs
//  5. MaintenancePolicy.spec.notifications
func ResolveNotifications(
	repoProfiles []*NotificationProfile,
	templateProfiles []*NotificationProfile,
	templateInline []NotificationTarget,
	policyProfiles []*NotificationProfile,
	policyInline []NotificationTarget,
) (ResolvedNotifications, error) {
	var res ResolvedNotifications
	byName := make(map[string]int)

	recordProfile := func(name string) {
		if name == "" || slices.Contains(res.ProfileNames, name) {
			return
		}
		res.ProfileNames = append(res.ProfileNames, name)
	}

	applyTargets := func(source string, targets []NotificationTarget) error {
		for _, target := range targets {
			name := strings.TrimSpace(target.Name)
			if name == "" {
				return fmt.Errorf("%s: notification target name is required", source)
			}
			cp := *target.DeepCopy()
			cp.Name = name
			cp.URL = strings.TrimSpace(cp.URL)
			cp.RoomID = strings.TrimSpace(cp.RoomID)
			if idx, exists := byName[name]; exists {
				res.Targets[idx] = cp
			} else {
				byName[name] = len(res.Targets)
				res.Targets = append(res.Targets, cp)
			}
		}
		return nil
	}

	applyProfiles := func(profiles []*NotificationProfile) error {
		for _, prof := range profiles {
			if prof == nil {
				continue
			}
			recordProfile(prof.Name)
			if err := applyTargets(fmt.Sprintf("notificationProfile %q", prof.Name), prof.Spec.Targets); err != nil {
				return err
			}
		}
		return nil
	}

	if err := applyProfiles(repoProfiles); err != nil {
		return ResolvedNotifications{}, err
	}
	if err := applyProfiles(templateProfiles); err != nil {
		return ResolvedNotifications{}, err
	}
	if err := applyTargets("policyTemplate notifications", templateInline); err != nil {
		return ResolvedNotifications{}, err
	}
	if err := applyProfiles(policyProfiles); err != nil {
		return ResolvedNotifications{}, err
	}
	if err := applyTargets("policy notifications", policyInline); err != nil {
		return ResolvedNotifications{}, err
	}

	return res, nil
}
