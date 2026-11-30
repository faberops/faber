package v1alpha1

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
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

// ResolvedTools holds the effective composed MCP servers, Kubernetes scopes,
// Sandbox variant, CodeMode, OCI, and HTTPFetch configurations after merging
// repository defaults, policy profileRefs and inline tools.
type ResolvedTools struct {
	ProfileNames      []string              `json:"profileNames,omitempty"`
	MCP               []MCPServerConfig     `json:"mcp,omitempty"`
	Kubernetes        []K8sToolScope        `json:"kubernetes,omitempty"`
	TargetClusterRefs []ObjectRef           `json:"targetClusterRefs,omitempty"`
	Sandbox           *SandboxVariantConfig `json:"sandbox,omitempty"`
	CodeMode          *CodeModeToolConfig   `json:"codeMode,omitempty"`
	OCI               *OCIToolConfig        `json:"oci,omitempty"`
	HTTPFetch         *HTTPFetchToolConfig  `json:"httpFetch,omitempty"`
}

// ResolvedSandbox holds the effective sandbox template reference and variant resolved
// across MaintenancePolicy, ToolProfiles, and optional GitOpsRepository defaults.
type ResolvedSandbox struct {
	Enabled     bool       `json:"enabled"`
	Variant     string     `json:"variant,omitempty"`
	TemplateRef *ObjectRef `json:"templateRef,omitempty"`
}

// ResolvedCorrelation holds the effective cross-service incident correlation configuration
// after merging PolicyTemplate defaults beneath MaintenancePolicy overrides and applying defaults.
type ResolvedCorrelation struct {
	Enabled      bool          `json:"enabled"`
	Window       time.Duration `json:"window"`
	GroupBy      string        `json:"groupBy"`
	MaxGroupSize int32         `json:"maxGroupSize"`
}

// ResolvedActionProfile holds the effective merged action configuration and trust policy
// after combining ordered ActionProfiles with optional MaintenancePolicy and RouteRule overrides.
type ResolvedActionProfile struct {
	ProfileNames []string                 `json:"profileNames,omitempty"`
	TrustMode    TrustMode                `json:"trustMode,omitempty"`
	ShadowMode   bool                     `json:"shadowMode,omitempty"`
	ChangeFreeze *ChangeFreezeConfig      `json:"changeFreeze,omitempty"`
	OpenPR       *OpenPRActionConfig      `json:"openPR,omitempty"`
	CreateIssue  *CreateIssueActionConfig `json:"createIssue,omitempty"`
	Webhook      *WebhookActionConfig     `json:"webhook,omitempty"`
	K8sAction    *K8sActionConfig         `json:"k8sAction,omitempty"`
	PostCheck    *PostCheckConfig         `json:"postCheck,omitempty"`
	Approvers    *OwnerACLConfig          `json:"approvers,omitempty"`
}

// ResolvedOwnerACL holds the effective merged ownership-scoped ACL and multi-approval
// rules across PolicyTemplate.spec.owners, MaintenancePolicy.spec.owners, and
// ActionProfile.spec.approvers.
type ResolvedOwnerACL struct {
	Configured              bool     `json:"configured,omitempty"`
	Users                   []string `json:"users,omitempty"`
	Groups                  []string `json:"groups,omitempty"`
	RequireDistinctApprover bool     `json:"requireDistinctApprover,omitempty"`
	MinApprovals            int32    `json:"minApprovals"`
}

// HasSubjects reports whether this ACL restricts actions to specific users or groups.
func (r ResolvedOwnerACL) HasSubjects() bool {
	return len(r.Users) > 0 || len(r.Groups) > 0
}

// Allows reports whether a verified actor with the given username and groups satisfies
// this ACL's subject restrictions. When no users or groups are configured, Allows returns true.
func (r ResolvedOwnerACL) Allows(user string, groups []string) bool {
	if !r.HasSubjects() {
		return true
	}
	if u := strings.TrimSpace(user); u != "" && slices.Contains(r.Users, u) {
		return true
	}
	for _, g := range groups {
		if norm := strings.TrimSpace(g); norm != "" && slices.Contains(r.Groups, norm) {
			return true
		}
	}
	return false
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

	return strings.TrimSpace(sc.Cluster) + "\x1e" +
		strings.Join(groups, "\x1f") + "\x1e" +
		strings.Join(resources, "\x1f") + "\x1e" +
		strings.Join(namespaces, "\x1f") + "\x1e" +
		strings.Join(verbs, "\x1f")
}

// ValidateOCIToolConfig verifies that an OCIToolConfig does not contain empty
// or wildcard registry allowlist entries.
func ValidateOCIToolConfig(cfg *OCIToolConfig) error {
	if cfg == nil {
		return nil
	}
	for i, raw := range cfg.AllowedRegistries {
		entry := strings.TrimSpace(raw)
		if entry == "" {
			return fmt.Errorf("oci.allowedRegistries[%d]: registry host must not be empty", i)
		}
		if strings.Contains(entry, "*") {
			return fmt.Errorf("oci.allowedRegistries[%d]: wildcard entry %q is forbidden", i, raw)
		}
	}
	return nil
}

// ValidateHTTPFetchToolConfig verifies that an HTTPFetchToolConfig does not contain
// empty or wildcard destination host entries.
func ValidateHTTPFetchToolConfig(cfg *HTTPFetchToolConfig) error {
	if cfg == nil {
		return nil
	}
	for i, raw := range cfg.AllowedHosts {
		entry := strings.TrimSpace(raw)
		if entry == "" {
			return fmt.Errorf("httpFetch.allowedHosts[%d]: host must not be empty", i)
		}
		if strings.Contains(entry, "*") {
			return fmt.Errorf("httpFetch.allowedHosts[%d]: wildcard entry %q is forbidden", i, raw)
		}
	}
	return nil
}

func mergeCodeModeConfig(dst **CodeModeToolConfig, src *CodeModeToolConfig) {
	if src == nil {
		return
	}
	if *dst == nil {
		*dst = src.DeepCopy()
		return
	}
	cur := *dst
	cur.Enabled = src.Enabled
	if src.HideWrappedTools != nil {
		v := *src.HideWrappedTools
		cur.HideWrappedTools = &v
	}
	if src.MaxSteps > 0 {
		cur.MaxSteps = src.MaxSteps
	}
	if src.Timeout != nil && src.Timeout.Duration > 0 {
		cp := *src.Timeout
		cur.Timeout = &cp
	}
	if src.MaxToolCalls > 0 {
		cur.MaxToolCalls = src.MaxToolCalls
	}
	if src.MaxOutputBytes > 0 {
		cur.MaxOutputBytes = src.MaxOutputBytes
	}
	if src.MaxBatchConcurrency > 0 {
		cur.MaxBatchConcurrency = src.MaxBatchConcurrency
	}
}

func appendUniqueTrimmedStrings(base, extra []string) []string {
	if len(base) == 0 && len(extra) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(base)+len(extra))
	out := make([]string, 0, len(base)+len(extra))
	for _, list := range [][]string{base, extra} {
		for _, item := range list {
			trimmed := strings.TrimSpace(item)
			if trimmed == "" {
				continue
			}
			if _, ok := seen[trimmed]; ok {
				continue
			}
			seen[trimmed] = struct{}{}
			out = append(out, trimmed)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func mergeOCIToolConfig(dst **OCIToolConfig, source string, src *OCIToolConfig) error {
	if src == nil {
		return nil
	}
	if err := ValidateOCIToolConfig(src); err != nil {
		return fmt.Errorf("%s: %w", source, err)
	}
	if *dst == nil {
		cp := src.DeepCopy()
		cp.AllowedRegistries = appendUniqueTrimmedStrings(nil, cp.AllowedRegistries)
		*dst = cp
		return nil
	}
	cur := *dst
	cur.Enabled = src.Enabled
	cur.AllowedRegistries = appendUniqueTrimmedStrings(cur.AllowedRegistries, src.AllowedRegistries)
	if src.AuthSecretRef != nil {
		cur.AuthSecretRef = src.AuthSecretRef.DeepCopy()
	}
	return nil
}

func mergeHTTPFetchToolConfig(dst **HTTPFetchToolConfig, source string, src *HTTPFetchToolConfig) error {
	if src == nil {
		return nil
	}
	if err := ValidateHTTPFetchToolConfig(src); err != nil {
		return fmt.Errorf("%s: %w", source, err)
	}
	if *dst == nil {
		cp := src.DeepCopy()
		cp.AllowedHosts = appendUniqueTrimmedStrings(nil, cp.AllowedHosts)
		*dst = cp
		return nil
	}
	cur := *dst
	cur.Enabled = src.Enabled
	cur.AllowedHosts = appendUniqueTrimmedStrings(cur.AllowedHosts, src.AllowedHosts)
	if src.MaxBytes > 0 {
		cur.MaxBytes = src.MaxBytes
	}
	if src.Timeout != nil && src.Timeout.Duration > 0 {
		cp := *src.Timeout
		cur.Timeout = &cp
	}
	return nil
}

// ResolveTools composes ordered ToolProfiles with inline MaintenancePolicy tools.
// MCP servers are deduplicated by name with later definitions winning.
// Kubernetes scopes are unioned, deduplicated in first-seen deterministic order
// and unconditionally checked against core v1 Secret access.
// CodeMode, OCI, and HTTPFetch configurations compose in order with later entries
// overriding scalar settings and unioning host or registry allowlists.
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
		source := fmt.Sprintf("toolProfile %q", prof.Name)
		res.ProfileNames = append(res.ProfileNames, prof.Name)
		if err := appendMCP(prof.Spec.MCP); err != nil {
			return ResolvedTools{}, fmt.Errorf("%s: %w", source, err)
		}
		if err := appendK8s(source, prof.Spec.Kubernetes); err != nil {
			return ResolvedTools{}, err
		}
		mergeCodeModeConfig(&res.CodeMode, prof.Spec.CodeMode)
		if err := ValidateSandboxVariantConfig(prof.Spec.Sandbox); err != nil {
			return ResolvedTools{}, fmt.Errorf("%s: %w", source, err)
		}
		mergeSandboxVariantConfig(&res.Sandbox, prof.Spec.Sandbox)
		if err := mergeOCIToolConfig(&res.OCI, source, prof.Spec.OCI); err != nil {
			return ResolvedTools{}, err
		}
		if err := mergeHTTPFetchToolConfig(&res.HTTPFetch, source, prof.Spec.HTTPFetch); err != nil {
			return ResolvedTools{}, err
		}
	}

	if err := appendMCP(inline.MCP); err != nil {
		return ResolvedTools{}, fmt.Errorf("policy tools: %w", err)
	}
	if err := appendK8s("policy tools", inline.Kubernetes); err != nil {
		return ResolvedTools{}, err
	}
	mergeCodeModeConfig(&res.CodeMode, inline.CodeMode)
	if err := mergeOCIToolConfig(&res.OCI, "policy tools", inline.OCI); err != nil {
		return ResolvedTools{}, err
	}
	if err := mergeHTTPFetchToolConfig(&res.HTTPFetch, "policy tools", inline.HTTPFetch); err != nil {
		return ResolvedTools{}, err
	}

	res.TargetClusterRefs = EffectiveTargetClusters(nil, profiles)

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

// EffectiveActionProfileNames returns the ordered ActionProfile names to apply
// across PolicyTemplate, MaintenancePolicy, and an optional RouteRule, keeping
// the last occurrence of any repeated profile name so later refs keep precedence.
func EffectiveActionProfileNames(tmpl *PolicyTemplate, policy *MaintenancePolicy, route *RouteRule) []string {
	var raw []string
	if tmpl != nil {
		for _, ref := range tmpl.Spec.ActionProfileRefs {
			if name := strings.TrimSpace(ref.Name); name != "" {
				raw = append(raw, name)
			}
		}
	}
	if policy != nil {
		for _, ref := range policy.Spec.ActionProfileRefs {
			if name := strings.TrimSpace(ref.Name); name != "" {
				raw = append(raw, name)
			}
		}
	}
	if route != nil && route.ActionProfileRef != nil {
		if name := strings.TrimSpace(route.ActionProfileRef.Name); name != "" {
			raw = append(raw, name)
		}
	}
	if len(raw) == 0 {
		return nil
	}
	out := make([]string, 0, len(raw))
	for i, name := range raw {
		if slices.Contains(raw[i+1:], name) {
			continue
		}
		out = append(out, name)
	}
	return out
}

// IsForbiddenK8sActionKind reports whether kind is on the unconditional
// read-write Kubernetes action deny list (case-insensitive).
func IsForbiddenK8sActionKind(kind string) bool {
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case "secret", "secrets",
		"role", "roles",
		"clusterrole", "clusterroles",
		"customresourcedefinition", "customresourcedefinitions",
		"persistentvolumeclaim", "persistentvolumeclaims":
		return true
	default:
		return false
	}
}

// ValidateK8sActionConfig verifies runtime safety invariants on K8sActionConfig
// combined with its effective TrustMode.
func ValidateK8sActionConfig(cfg *K8sActionConfig, mode TrustMode) error {
	if cfg == nil {
		return nil
	}
	for i, k := range cfg.AllowedKinds {
		if IsForbiddenK8sActionKind(k) {
			return fmt.Errorf("k8sAction.allowedKinds[%d]: forbidden kind %q", i, k)
		}
	}
	if cfg.MinReplicas != nil && cfg.MaxReplicas != nil && *cfg.MinReplicas > *cfg.MaxReplicas {
		return fmt.Errorf("k8sAction: minReplicas (%d) must be <= maxReplicas (%d)", *cfg.MinReplicas, *cfg.MaxReplicas)
	}
	if !cfg.Enabled {
		return nil
	}
	if len(cfg.AllowedOperations) == 0 {
		return errors.New("k8sAction: at least one allowedOperations entry is required when enabled")
	}
	if len(cfg.AllowedNamespaces) == 0 {
		return errors.New("k8sAction: at least one allowedNamespaces entry is required when enabled")
	}
	if mode == TrustModeAuto {
		for _, op := range cfg.AllowedOperations {
			if op == K8sActionOperationDeletePod || op == K8sActionOperationCordon {
				return fmt.Errorf("k8sAction: trustMode Auto is forbidden when destructive operation %q is enabled", op)
			}
		}
	}
	return nil
}

func mergeChangeFreezeConfig(dst **ChangeFreezeConfig, src *ChangeFreezeConfig) {
	if src == nil {
		return
	}
	if *dst == nil {
		*dst = src.DeepCopy()
		return
	}
	cur := *dst
	byName := make(map[string]int, len(cur.Windows))
	for i, w := range cur.Windows {
		byName[strings.TrimSpace(w.Name)] = i
	}
	for _, w := range src.Windows {
		cp := *w.DeepCopy()
		key := strings.TrimSpace(cp.Name)
		if idx, exists := byName[key]; exists && key != "" {
			cur.Windows[idx] = cp
		} else {
			if key != "" {
				byName[key] = len(cur.Windows)
			}
			cur.Windows = append(cur.Windows, cp)
		}
	}
}

func mergeOpenPRActionConfig(dst **OpenPRActionConfig, src *OpenPRActionConfig) {
	if src == nil {
		return
	}
	if *dst == nil {
		*dst = src.DeepCopy()
		return
	}
	cur := *dst
	cur.Draft = src.Draft
	cur.AutoMerge = src.AutoMerge
	cur.CommentOnPR = src.CommentOnPR
	if src.PushToPR != nil {
		if cur.PushToPR == nil {
			cur.PushToPR = src.PushToPR.DeepCopy()
		} else {
			cur.PushToPR.Enabled = src.PushToPR.Enabled
			cur.PushToPR.AllowedAuthors = appendUniqueTrimmedStrings(cur.PushToPR.AllowedAuthors, src.PushToPR.AllowedAuthors)
		}
	}
}

func mergeCreateIssueActionConfig(dst **CreateIssueActionConfig, src *CreateIssueActionConfig) {
	if src == nil {
		return
	}
	if *dst == nil {
		*dst = src.DeepCopy()
		return
	}
	cur := *dst
	cur.Enabled = src.Enabled
	cur.Labels = appendUniqueTrimmedStrings(cur.Labels, src.Labels)
	cur.Assignees = appendUniqueTrimmedStrings(cur.Assignees, src.Assignees)
	cur.DedupeByTitle = src.DedupeByTitle
}

func mergeWebhookActionConfig(dst **WebhookActionConfig, src *WebhookActionConfig) {
	if src == nil {
		return
	}
	if *dst == nil {
		*dst = src.DeepCopy()
		return
	}
	cur := *dst
	cur.Enabled = src.Enabled
	if url := strings.TrimSpace(src.URL); url != "" {
		cur.URL = url
	}
	if method := strings.TrimSpace(src.Method); method != "" {
		cur.Method = method
	}
	if src.SecretRef != nil {
		cur.SecretRef = src.SecretRef.DeepCopy()
	}
	if hdr := strings.TrimSpace(src.HMACHeader); hdr != "" {
		cur.HMACHeader = hdr
	}
	if ceType := strings.TrimSpace(src.CloudEventType); ceType != "" {
		cur.CloudEventType = ceType
	}
	if len(src.Headers) > 0 {
		if cur.Headers == nil {
			cur.Headers = make(map[string]string, len(src.Headers))
		}
		for k, v := range src.Headers {
			cur.Headers[k] = v
		}
	}
}

func mergeK8sActionConfig(dst **K8sActionConfig, src *K8sActionConfig) {
	if src == nil {
		return
	}
	if *dst == nil {
		*dst = src.DeepCopy()
		return
	}
	cur := *dst
	cur.Enabled = src.Enabled
	if len(src.AllowedOperations) > 0 {
		for _, op := range src.AllowedOperations {
			if !slices.Contains(cur.AllowedOperations, op) {
				cur.AllowedOperations = append(cur.AllowedOperations, op)
			}
		}
	}
	cur.AllowedNamespaces = appendUniqueTrimmedStrings(cur.AllowedNamespaces, src.AllowedNamespaces)
	cur.AllowedKinds = appendUniqueTrimmedStrings(cur.AllowedKinds, src.AllowedKinds)
	if src.MaxTargets > 0 {
		cur.MaxTargets = src.MaxTargets
	}
	if src.Cooldown != nil {
		cp := *src.Cooldown
		cur.Cooldown = &cp
	}
	if src.MinReplicas != nil {
		v := *src.MinReplicas
		cur.MinReplicas = &v
	}
	if src.MaxReplicas != nil {
		v := *src.MaxReplicas
		cur.MaxReplicas = &v
	}
}

func mergePostCheckConfig(dst **PostCheckConfig, src *PostCheckConfig) {
	if src == nil {
		return
	}
	if *dst == nil {
		*dst = src.DeepCopy()
		return
	}
	cur := *dst
	cur.Enabled = src.Enabled
	if src.Delay != nil {
		cp := *src.Delay
		cur.Delay = &cp
	}
	if src.Timeout != nil {
		cp := *src.Timeout
		cur.Timeout = &cp
	}
	if src.Kubernetes != nil {
		cur.Kubernetes = src.Kubernetes.DeepCopy()
	}
	if src.HTTP != nil {
		cur.HTTP = src.HTTP.DeepCopy()
	}
	if src.Prometheus != nil {
		cur.Prometheus = src.Prometheus.DeepCopy()
	}
	if src.OnFailure != "" {
		cur.OnFailure = src.OnFailure
	}
}

// ResolveActionProfile merges ordered ActionProfiles with optional MaintenancePolicy
// and RouteRule overrides and validates resulting Kubernetes action safety invariants.
//
// Precedence for TrustMode (lowest to highest):
//  1. ActionProfiles in slice order
//  2. MaintenancePolicy.spec.trustMode
//  3. RouteRule.trustMode
//  4. Legacy RouteRule.requireApproval (downgrades Auto or AITL to HITL when true)
//  5. MaintenancePolicy.spec.shadowMode (forces Observe when true)
//
// When no TrustMode is configured anywhere, TrustMode defaults to HITL.
func ResolveActionProfile(profiles []*ActionProfile, policy *MaintenancePolicy, route *RouteRule) (ResolvedActionProfile, error) {
	var res ResolvedActionProfile

	for _, prof := range profiles {
		if prof == nil {
			continue
		}
		if prof.Name != "" && !slices.Contains(res.ProfileNames, prof.Name) {
			res.ProfileNames = append(res.ProfileNames, prof.Name)
		}
		if prof.Spec.TrustMode != "" {
			if !prof.Spec.TrustMode.IsValid() {
				return ResolvedActionProfile{}, fmt.Errorf("actionProfile %q: invalid trustMode %q", prof.Name, prof.Spec.TrustMode)
			}
			res.TrustMode = prof.Spec.TrustMode
		}
		mergeChangeFreezeConfig(&res.ChangeFreeze, prof.Spec.ChangeFreeze)
		mergeOpenPRActionConfig(&res.OpenPR, prof.Spec.OpenPR)
		mergeCreateIssueActionConfig(&res.CreateIssue, prof.Spec.CreateIssue)
		mergeWebhookActionConfig(&res.Webhook, prof.Spec.Webhook)
		mergeK8sActionConfig(&res.K8sAction, prof.Spec.K8sAction)
		mergePostCheckConfig(&res.PostCheck, prof.Spec.PostCheck)
		mergeOwnerACLConfig(&res.Approvers, prof.Spec.Approvers)
	}

	if policy != nil {
		if policy.Spec.TrustMode != "" {
			if !policy.Spec.TrustMode.IsValid() {
				return ResolvedActionProfile{}, fmt.Errorf("policy: invalid trustMode %q", policy.Spec.TrustMode)
			}
			res.TrustMode = policy.Spec.TrustMode
		}
		if policy.Spec.ShadowMode {
			res.ShadowMode = true
		}
	}

	if route != nil {
		if route.TrustMode != "" {
			if !route.TrustMode.IsValid() {
				return ResolvedActionProfile{}, fmt.Errorf("route %q: invalid trustMode %q", route.Name, route.TrustMode)
			}
			res.TrustMode = route.TrustMode
		}
		if route.Draft {
			if res.OpenPR == nil {
				res.OpenPR = &OpenPRActionConfig{Draft: true}
			} else {
				res.OpenPR.Draft = true
			}
		}
		if route.RequireApproval && res.TrustMode != TrustModeObserve {
			res.TrustMode = TrustModeHITL
		}
	}

	if res.ShadowMode {
		res.TrustMode = TrustModeObserve
	}
	if res.TrustMode == "" {
		res.TrustMode = TrustModeHITL
	}

	if err := ValidateK8sActionConfig(res.K8sAction, res.TrustMode); err != nil {
		return ResolvedActionProfile{}, err
	}

	return res, nil
}

// DefaultSandboxTemplateForVariant maps a ToolProfile sandbox variant name to its
// default agent-sandbox SandboxTemplate name. Unknown or empty variants return "".
func DefaultSandboxTemplateForVariant(variant string) string {
	switch strings.ToLower(strings.TrimSpace(variant)) {
	case SandboxVariantBase:
		return "faber-validator"
	case SandboxVariantSecurity:
		return "faber-validator-security"
	case SandboxVariantIaC:
		return "faber-validator-iac"
	default:
		return ""
	}
}

// ValidateSandboxVariantConfig verifies that a SandboxVariantConfig uses a known variant when set.
func ValidateSandboxVariantConfig(cfg *SandboxVariantConfig) error {
	if cfg == nil {
		return nil
	}
	if v := strings.TrimSpace(cfg.Variant); v != "" && DefaultSandboxTemplateForVariant(v) == "" {
		return fmt.Errorf("sandbox.variant %q must be one of base, security, or iac", cfg.Variant)
	}
	return nil
}

func mergeSandboxVariantConfig(dst **SandboxVariantConfig, src *SandboxVariantConfig) {
	if src == nil {
		return
	}
	v := strings.ToLower(strings.TrimSpace(src.Variant))
	hasRef := src.TemplateRef != nil && strings.TrimSpace(src.TemplateRef.Name) != ""
	if v == "" && !hasRef {
		return
	}
	if *dst == nil {
		*dst = &SandboxVariantConfig{}
	}
	cur := *dst
	if v != "" {
		cur.Variant = v
		if !hasRef {
			cur.TemplateRef = nil
		}
	}
	if hasRef {
		cur.TemplateRef = &ObjectRef{
			Name:      strings.TrimSpace(src.TemplateRef.Name),
			Namespace: strings.TrimSpace(src.TemplateRef.Namespace),
		}
	}
}

// EffectiveSandbox resolves the effective sandbox template reference and variant across:
//  1. Explicit MaintenancePolicy.spec.tools.sandbox.templateRef (highest precedence)
//  2. ToolProfile.spec.sandbox.templateRef (last profile with sandbox config wins)
//  3. DefaultSandboxTemplateForVariant(ToolProfile.spec.sandbox.variant) when variant is set
//  4. Optional GitOpsRepository.spec.validation.sandboxTemplateRef fallback
func EffectiveSandbox(policy *MaintenancePolicy, profiles []*ToolProfile, repo *GitOpsRepository) ResolvedSandbox {
	var res ResolvedSandbox
	if policy != nil && policy.Spec.Tools.Sandbox != nil {
		res.Enabled = policy.Spec.Tools.Sandbox.Enabled
	}

	var profileSandbox *SandboxVariantConfig
	for _, prof := range profiles {
		if prof == nil {
			continue
		}
		mergeSandboxVariantConfig(&profileSandbox, prof.Spec.Sandbox)
	}
	if profileSandbox != nil {
		res.Variant = profileSandbox.Variant
	}

	if policy != nil && policy.Spec.Tools.Sandbox != nil && policy.Spec.Tools.Sandbox.TemplateRef != nil {
		if name := strings.TrimSpace(policy.Spec.Tools.Sandbox.TemplateRef.Name); name != "" {
			res.TemplateRef = &ObjectRef{
				Name:      name,
				Namespace: strings.TrimSpace(policy.Spec.Tools.Sandbox.TemplateRef.Namespace),
			}
			return res
		}
	}

	if profileSandbox != nil && profileSandbox.TemplateRef != nil {
		if name := strings.TrimSpace(profileSandbox.TemplateRef.Name); name != "" {
			res.TemplateRef = &ObjectRef{
				Name:      name,
				Namespace: strings.TrimSpace(profileSandbox.TemplateRef.Namespace),
			}
			return res
		}
	}

	if profileSandbox != nil && profileSandbox.Variant != "" {
		if tmplName := DefaultSandboxTemplateForVariant(profileSandbox.Variant); tmplName != "" {
			res.TemplateRef = &ObjectRef{Name: tmplName}
			return res
		}
	}

	if repo != nil && repo.Spec.Validation != nil && repo.Spec.Validation.SandboxTemplateRef != nil {
		if name := strings.TrimSpace(repo.Spec.Validation.SandboxTemplateRef.Name); name != "" {
			res.TemplateRef = &ObjectRef{
				Name:      name,
				Namespace: strings.TrimSpace(repo.Spec.Validation.SandboxTemplateRef.Namespace),
			}
			return res
		}
	}

	return res
}

// ValidateCorrelationConfig verifies CorrelationConfig bounds in Go as defense in depth
// alongside CRD CEL and OpenAPI validation.
func ValidateCorrelationConfig(cfg *CorrelationConfig) error {
	if cfg == nil {
		return nil
	}
	if cfg.Window != nil {
		if cfg.Window.Duration <= 0 || cfg.Window.Duration > MaxCorrelationWindow {
			return fmt.Errorf("correlation.window %s must be greater than 0s and at most %s", cfg.Window.Duration, MaxCorrelationWindow)
		}
	}
	if gb := strings.TrimSpace(cfg.GroupBy); gb != "" {
		switch gb {
		case CorrelationGroupBySignature, CorrelationGroupByNamespace, CorrelationGroupByOwner, CorrelationGroupByPolicy:
		default:
			return fmt.Errorf("correlation.groupBy %q must be one of signature, namespace, owner, or policy", cfg.GroupBy)
		}
	}
	if cfg.MaxGroupSize != 0 && (cfg.MaxGroupSize < 2 || cfg.MaxGroupSize > 100) {
		return fmt.Errorf("correlation.maxGroupSize %d must be between 2 and 100", cfg.MaxGroupSize)
	}
	return nil
}

// ResolveCorrelation merges PolicyTemplate.spec.correlation beneath MaintenancePolicy.spec.correlation
// and applies runtime defaults (window=30s, groupBy=signature, maxGroupSize=20).
func ResolveCorrelation(tmpl *PolicyTemplate, policy *MaintenancePolicy) (ResolvedCorrelation, error) {
	var merged *CorrelationConfig
	merge := func(source string, src *CorrelationConfig) error {
		if src == nil {
			return nil
		}
		if err := ValidateCorrelationConfig(src); err != nil {
			return fmt.Errorf("%s: %w", source, err)
		}
		if merged == nil {
			merged = src.DeepCopy()
			return nil
		}
		merged.Enabled = src.Enabled
		if src.Window != nil && src.Window.Duration > 0 {
			cp := *src.Window
			merged.Window = &cp
		}
		if gb := strings.TrimSpace(src.GroupBy); gb != "" {
			merged.GroupBy = gb
		}
		if src.MaxGroupSize > 0 {
			merged.MaxGroupSize = src.MaxGroupSize
		}
		return nil
	}

	if tmpl != nil {
		if err := merge(fmt.Sprintf("policyTemplate %q", tmpl.Name), tmpl.Spec.Correlation); err != nil {
			return ResolvedCorrelation{}, err
		}
	}
	if policy != nil {
		if err := merge("policy", policy.Spec.Correlation); err != nil {
			return ResolvedCorrelation{}, err
		}
	}

	res := ResolvedCorrelation{
		Window:       DefaultCorrelationWindow,
		GroupBy:      DefaultCorrelationGroupBy,
		MaxGroupSize: DefaultCorrelationMaxGroupSize,
	}
	if merged == nil {
		return res, nil
	}
	res.Enabled = merged.Enabled
	if merged.Window != nil && merged.Window.Duration > 0 {
		res.Window = merged.Window.Duration
	}
	if gb := strings.TrimSpace(merged.GroupBy); gb != "" {
		res.GroupBy = gb
	}
	if merged.MaxGroupSize > 0 {
		res.MaxGroupSize = merged.MaxGroupSize
	}
	return res, nil
}

func mergeOwnerACLConfig(dst **OwnerACLConfig, src *OwnerACLConfig) {
	if src == nil {
		return
	}
	users := appendUniqueTrimmedStrings(nil, src.Users)
	groups := appendUniqueTrimmedStrings(nil, src.Groups)
	if len(users) == 0 && len(groups) == 0 && !src.RequireDistinctApprover && src.MinApprovals <= 0 {
		return
	}
	if *dst == nil {
		*dst = &OwnerACLConfig{
			Users:                   users,
			Groups:                  groups,
			RequireDistinctApprover: src.RequireDistinctApprover,
			MinApprovals:            src.MinApprovals,
		}
		return
	}
	cur := *dst
	cur.Users = appendUniqueTrimmedStrings(cur.Users, users)
	cur.Groups = appendUniqueTrimmedStrings(cur.Groups, groups)
	if src.RequireDistinctApprover {
		cur.RequireDistinctApprover = true
	}
	if src.MinApprovals > cur.MinApprovals {
		cur.MinApprovals = src.MinApprovals
	}
}

// EffectiveTargetClusters combines and deduplicates TargetCluster references from
// ordered ToolProfiles and MaintenancePolicy.spec.targetClusterRefs, preserving
// first-seen order. Empty names are skipped. Matching references whose omitted
// namespace resolves to the same owning namespace are deduplicated while preserving
// explicit namespaces on returned ObjectRefs.
func EffectiveTargetClusters(policy *MaintenancePolicy, profiles []*ToolProfile) []ObjectRef {
	var policyNS string
	if policy != nil {
		policyNS = strings.TrimSpace(policy.Namespace)
	}

	seen := make(map[string]struct{})
	var out []ObjectRef

	addRefs := func(defaultNS string, refs []ObjectRef) {
		for _, ref := range refs {
			name := strings.TrimSpace(ref.Name)
			if name == "" {
				continue
			}
			ns := strings.TrimSpace(ref.Namespace)
			effNS := ns
			if effNS == "" {
				effNS = defaultNS
			}
			key := effNS + "/" + name
			if _, dup := seen[key]; dup {
				continue
			}
			seen[key] = struct{}{}
			out = append(out, ObjectRef{
				Name:      name,
				Namespace: ns,
			})
		}
	}

	for _, prof := range profiles {
		if prof == nil {
			continue
		}
		ownerNS := strings.TrimSpace(prof.Namespace)
		if ownerNS == "" {
			ownerNS = policyNS
		}
		addRefs(ownerNS, prof.Spec.TargetClusterRefs)
	}

	if policy != nil {
		addRefs(policyNS, policy.Spec.TargetClusterRefs)
	}

	return out
}

// ResolveOwnerACL resolves the effective ownership-scoped ACL and multi-approval rules
// across PolicyTemplate.spec.owners, MaintenancePolicy.spec.owners, and
// ActionProfile.spec.approvers:
//  1. PolicyTemplate.spec.owners supplies base users, groups, distinct-approver flag, and minApprovals.
//  2. MaintenancePolicy.spec.owners extends users/groups (union), monotonically enables
//     requireDistinctApprover, and overrides minApprovals when explicitly set (> 0).
//  3. ActionProfile.spec.approvers, when present, scopes users/groups to its explicit
//     approver lists (inheriting template/policy subjects when neither users nor groups
//     are set on the ActionProfile), monotonically enables requireDistinctApprover, and
//     enforces the stricter minApprovals threshold (max).
//
// When no layer sets minApprovals, MinApprovals defaults to 1.
func ResolveOwnerACL(policy *MaintenancePolicy, tmpl *PolicyTemplate, actionProfile *ActionProfile) ResolvedOwnerACL {
	res := ResolvedOwnerACL{
		MinApprovals: 1,
	}
	var rawMin int32
	var configured bool

	if tmpl != nil && tmpl.Spec.Owners != nil {
		src := tmpl.Spec.Owners
		res.Users = appendUniqueTrimmedStrings(res.Users, src.Users)
		res.Groups = appendUniqueTrimmedStrings(res.Groups, src.Groups)
		if src.RequireDistinctApprover {
			res.RequireDistinctApprover = true
		}
		if src.MinApprovals > 0 {
			rawMin = src.MinApprovals
		}
		if len(res.Users) > 0 || len(res.Groups) > 0 || src.RequireDistinctApprover || src.MinApprovals > 0 {
			configured = true
		}
	}

	if policy != nil && policy.Spec.Owners != nil {
		src := policy.Spec.Owners
		res.Users = appendUniqueTrimmedStrings(res.Users, src.Users)
		res.Groups = appendUniqueTrimmedStrings(res.Groups, src.Groups)
		if src.RequireDistinctApprover {
			res.RequireDistinctApprover = true
		}
		if src.MinApprovals > 0 {
			rawMin = src.MinApprovals
		}
		if len(res.Users) > 0 || len(res.Groups) > 0 || src.RequireDistinctApprover || src.MinApprovals > 0 {
			configured = true
		}
	}

	if actionProfile != nil && actionProfile.Spec.Approvers != nil {
		src := actionProfile.Spec.Approvers
		apUsers := appendUniqueTrimmedStrings(nil, src.Users)
		apGroups := appendUniqueTrimmedStrings(nil, src.Groups)
		if len(apUsers) > 0 || len(apGroups) > 0 {
			res.Users = apUsers
			res.Groups = apGroups
			configured = true
		}
		if src.RequireDistinctApprover {
			res.RequireDistinctApprover = true
			configured = true
		}
		if src.MinApprovals > 0 {
			if src.MinApprovals > rawMin {
				rawMin = src.MinApprovals
			}
			configured = true
		}
	}

	if rawMin > 0 {
		res.MinApprovals = rawMin
	}
	res.Configured = configured
	return res
}
