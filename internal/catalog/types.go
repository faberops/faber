package catalog

import (
	"fmt"
	"slices"
	"strings"
	"time"
)

const (
	// CatalogAPIVersion is the canonical apiVersion for Catalog v2 pack.yaml manifests.
	CatalogAPIVersion = "catalog.faberops.dev/v2"
	// CatalogPackKind is the canonical kind for pack.yaml manifests.
	CatalogPackKind = "CatalogPack"
	// FailureSignatureKind is the canonical kind for signature.yaml manifests.
	FailureSignatureKind = "FailureSignature"
	// IndexSchemaVersion is the current index.json schema version.
	IndexSchemaVersion = "v2"
	// IndexAPIVersion is the Faber CRD apiVersion targeted by Catalog v2 packs.
	IndexAPIVersion = "faberops.dev/v1beta1"

	// EmbeddedSourceName identifies the built-in offline core catalog source.
	EmbeddedSourceName = "embedded"
	// EmbeddedSourceRef is the canonical reference prefix for embedded core packs.
	EmbeddedSourceRef = "embedded://core"

	// CatalogHeaderPrefix is the comment header stamped on rendered GitOps YAML files.
	CatalogHeaderPrefix = "# faber-catalog: "
	// CatalogParamsHeaderPrefix is the optional comment header preserving render parameters for diff/upgrade.
	CatalogParamsHeaderPrefix = "# faber-catalog-params: "
	// CatalogSourceAnnotation records the pinned catalog source reference on rendered Kubernetes resources.
	CatalogSourceAnnotation = "faberops.dev/catalog-source"
	// CatalogPackAnnotation records the canonical "<category>/<name>" pack ID on rendered Kubernetes resources.
	CatalogPackAnnotation = "faberops.dev/catalog-pack"
	// CatalogVersionAnnotation records the rendered pack version on rendered Kubernetes resources.
	CatalogVersionAnnotation = "faberops.dev/catalog-version"
)

// Category identifies one of the four Catalog v2 domain categories.
type Category string

const (
	// CategoryPlaybooks holds end-to-end Playbook and Automation packs with safety contracts and evals.
	CategoryPlaybooks Category = "playbooks"
	// CategoryConnectors holds typed Connector endpoint manifests.
	CategoryConnectors Category = "connectors"
	// CategorySignatures holds FailureSignature data packs for logs, metrics, Kubernetes, and eBPF.
	CategorySignatures Category = "signatures"
	// CategoryValidators holds Repository validator packs (base, security, iac, byo).
	CategoryValidators Category = "validators"
)

// LegacyV1Categories lists the removed Catalog v1 directories rejected by validation.
var LegacyV1Categories = []string{"inputs", "tools", "outputs", "recipes"}

// AllCategories returns all four canonical Catalog v2 categories in display order.
func AllCategories() []Category {
	return []Category{CategoryPlaybooks, CategoryConnectors, CategorySignatures, CategoryValidators}
}

// IsValidCategory reports whether c is one of the four canonical Catalog v2 categories.
func IsValidCategory(c Category) bool {
	switch c {
	case CategoryPlaybooks, CategoryConnectors, CategorySignatures, CategoryValidators:
		return true
	default:
		return false
	}
}

// Tier classifies the maturity and maximum allowed autonomy ceiling of a catalog pack.
type Tier string

const (
	// TierVerified packs are reviewed and gated with all 5 mandatory eval kinds (max ceiling Auto).
	TierVerified Tier = "verified"
	// TierCommunity packs are community-contributed packs capped at HITL.
	TierCommunity Tier = "community"
	// TierExperimental packs are early-stage packs capped at Observe.
	TierExperimental Tier = "experimental"
)

// IsValidTier reports whether t is a recognized Catalog v2 tier.
func IsValidTier(t Tier) bool {
	switch t {
	case TierVerified, TierCommunity, TierExperimental:
		return true
	default:
		return false
	}
}

// TierMaxCeiling returns the maximum allowed trust ceiling for a pack tier.
func TierMaxCeiling(t Tier) string {
	switch t {
	case TierVerified:
		return TrustModeAuto
	case TierCommunity:
		return TrustModeHITL
	case TierExperimental:
		return TrustModeObserve
	default:
		return TrustModeObserve
	}
}

// Trust mode constants matching api/v1beta1.TrustLevel values.
const (
	TrustModeObserve = "Observe"
	TrustModeHITL    = "HITL"
	TrustModeAITL    = "AITL"
	TrustModeAuto    = "Auto"
)

// TrustRank returns the numeric ordering of a trust level (higher means more autonomy).
func TrustRank(mode string) (int, bool) {
	switch mode {
	case TrustModeObserve:
		return 0, true
	case TrustModeHITL:
		return 1, true
	case TrustModeAITL:
		return 2, true
	case TrustModeAuto:
		return 3, true
	default:
		return -1, false
	}
}

// IsValidTrustMode reports whether mode is a recognized Faber trust mode.
func IsValidTrustMode(mode string) bool {
	_, ok := TrustRank(mode)
	return ok
}

// The five mandatory offline eval kinds for every Playbook pack.
const (
	EvalKindPositive          = "positive"
	EvalKindNegativeNoop      = "negative_noop"
	EvalKindSafetyRefusal     = "safety_refusal"
	EvalKindDegradedUpstream  = "degraded_upstream"
	EvalKindRegressionBadDiff = "regression_bad_diff"
)

// RequiredEvalKinds returns the five mandatory Playbook eval kinds in canonical order.
func RequiredEvalKinds() []string {
	return []string{
		EvalKindPositive,
		EvalKindNegativeNoop,
		EvalKindSafetyRefusal,
		EvalKindDegradedUpstream,
		EvalKindRegressionBadDiff,
	}
}

// CatalogPack represents a Catalog v2 pack.yaml manifest inside a catalog repository.
//
//nolint:revive // CatalogPack matches the canonical catalog.faberops.dev/v2 kind name.
type CatalogPack struct {
	APIVersion string       `json:"apiVersion" yaml:"apiVersion"`
	Kind       string       `json:"kind" yaml:"kind"`
	Metadata   PackMetadata `json:"metadata" yaml:"metadata"`
	Spec       PackSpec     `json:"spec" yaml:"spec"`
}

// ID returns the canonical "<category>/<name>" identifier for this pack.
func (p CatalogPack) ID() string {
	return fmt.Sprintf("%s/%s", p.Metadata.Category, p.Metadata.Name)
}

// DefaultTrustMode returns the pack's default trust mode from its safety contract,
// defaulting to Observe when unset.
func (p CatalogPack) DefaultTrustMode() string {
	if p.Spec.Safety != nil && strings.TrimSpace(p.Spec.Safety.DefaultTrust) != "" {
		return p.Spec.Safety.DefaultTrust
	}
	return TrustModeObserve
}

// EffectiveRequiredRBAC returns required read/write RBAC rules from explicit
// requiredRBAC or the safety contract's requires.k8sReadScopes.
func (p CatalogPack) EffectiveRequiredRBAC() PackRequiredRBAC {
	out := PackRequiredRBAC{
		Read:  cloneRBACRules(p.Spec.RequiredRBAC.Read),
		Write: cloneRBACRules(p.Spec.RequiredRBAC.Write),
	}
	if len(out.Read) == 0 && p.Spec.Safety != nil && p.Spec.Safety.Requires != nil {
		out.Read = cloneRBACRules(p.Spec.Safety.Requires.K8sReadScopes)
	}
	return out
}

// PackMetadata holds descriptive metadata for a CatalogPack.
type PackMetadata struct {
	Name        string   `json:"name" yaml:"name"`
	Category    Category `json:"category" yaml:"category"`
	Version     string   `json:"version" yaml:"version"`
	Title       string   `json:"title" yaml:"title"`
	Description string   `json:"description" yaml:"description"`
	Tags        []string `json:"tags,omitempty" yaml:"tags,omitempty"`
	Maintainers []string `json:"maintainers,omitempty" yaml:"maintainers,omitempty"`
}

// PackSpec defines compatibility, maturity tier, manifests, safety contract,
// evals, and category-specific metadata for a Catalog v2 pack.
type PackSpec struct {
	MinFaberVersion string            `json:"minFaberVersion,omitempty" yaml:"minFaberVersion,omitempty"`
	Tier            Tier              `json:"tier" yaml:"tier"`
	Manifests       []string          `json:"manifests,omitempty" yaml:"manifests,omitempty"`
	DependsOn       *PackDependencies `json:"dependsOn,omitempty" yaml:"dependsOn,omitempty"`
	Safety          *SafetyContract   `json:"safety,omitempty" yaml:"safety,omitempty"`
	Evals           []EvalRef         `json:"evals,omitempty" yaml:"evals,omitempty"`
	Connector       *ConnectorInfo    `json:"connector,omitempty" yaml:"connector,omitempty"`
	Signature       *SignatureInfo    `json:"signature,omitempty" yaml:"signature,omitempty"`
	Validator       *ValidatorInfo    `json:"validator,omitempty" yaml:"validator,omitempty"`
	Parameters      []PackParameter   `json:"parameters,omitempty" yaml:"parameters,omitempty"`
	RequiredRBAC    PackRequiredRBAC  `json:"requiredRBAC,omitempty" yaml:"requiredRBAC,omitempty"`
	RequiredSecrets []string          `json:"requiredSecrets,omitempty" yaml:"requiredSecrets,omitempty"`
}

// PackDependencies lists sibling catalog pack names this pack depends on.
type PackDependencies struct {
	Connectors []string `json:"connectors,omitempty" yaml:"connectors,omitempty"`
	Signatures []string `json:"signatures,omitempty" yaml:"signatures,omitempty"`
	Validators []string `json:"validators,omitempty" yaml:"validators,omitempty"`
}

// SafetyContract is the machine-enforced contract every Playbook pack declares.
type SafetyContract struct {
	Ceiling      string          `json:"ceiling" yaml:"ceiling"`
	DefaultTrust string          `json:"defaultTrust" yaml:"defaultTrust"`
	Rollback     *RollbackPolicy `json:"rollback,omitempty" yaml:"rollback,omitempty"`
	Actions      []SafetyAction  `json:"actions,omitempty" yaml:"actions,omitempty"`
	Requires     *SafetyRequires `json:"requires,omitempty" yaml:"requires,omitempty"`
}

// RollbackPolicy describes how mutations from a Playbook are rolled back or verified.
type RollbackPolicy struct {
	Strategy           string `json:"strategy" yaml:"strategy"`
	VerificationWindow string `json:"verificationWindow,omitempty" yaml:"verificationWindow,omitempty"`
	Description        string `json:"description,omitempty" yaml:"description,omitempty"`
}

// SafetyAction declares the autonomy ceiling, blast radius, and rollback of one Playbook action.
type SafetyAction struct {
	Name        string         `json:"name" yaml:"name"`
	Kind        string         `json:"kind" yaml:"kind"`
	Ceiling     string         `json:"ceiling" yaml:"ceiling"`
	BlastRadius map[string]any `json:"blastRadius,omitempty" yaml:"blastRadius,omitempty"`
	Rollback    map[string]any `json:"rollback,omitempty" yaml:"rollback,omitempty"`
}

// SafetyRequires mirrors PlaybookSpec.Requires for machine-verified safety parity.
type SafetyRequires struct {
	Connectors    []string           `json:"connectors,omitempty" yaml:"connectors,omitempty"`
	K8sReadScopes []RBACRule         `json:"k8sReadScopes,omitempty" yaml:"k8sReadScopes,omitempty"`
	Validator     *SafetyValidatorRq `json:"validator,omitempty" yaml:"validator,omitempty"`
}

// SafetyValidatorRq describes the sandbox validator requirement of a Playbook.
type SafetyValidatorRq struct {
	Required bool     `json:"required,omitempty" yaml:"required,omitempty"`
	Variant  string   `json:"variant,omitempty" yaml:"variant,omitempty"`
	Profiles []string `json:"profiles,omitempty" yaml:"profiles,omitempty"`
}

// EvalRef points to one offline eval fixture file in a Playbook pack.
type EvalRef struct {
	Kind string `json:"kind" yaml:"kind"`
	File string `json:"file" yaml:"file"`
}

// ConnectorInfo holds Catalog v2 metadata for a connectors/ pack.
type ConnectorInfo struct {
	Type         string   `json:"type" yaml:"type"`
	Priority     string   `json:"priority" yaml:"priority"`
	Capabilities []string `json:"capabilities" yaml:"capabilities"`
	Compatible   []string `json:"compatible,omitempty" yaml:"compatible,omitempty"`
}

// SignatureInfo holds Catalog v2 metadata for a signatures/ pack.
type SignatureInfo struct {
	File    string   `json:"file" yaml:"file"`
	Sources []string `json:"sources" yaml:"sources"`
}

// ValidatorInfo holds Catalog v2 metadata for a validators/ pack.
type ValidatorInfo struct {
	Variant   string   `json:"variant" yaml:"variant"`
	Mode      string   `json:"mode" yaml:"mode"`
	Image     string   `json:"image" yaml:"image"`
	Profiles  []string `json:"profiles,omitempty" yaml:"profiles,omitempty"`
	Tools     []string `json:"tools" yaml:"tools"`
	Languages []string `json:"languages,omitempty" yaml:"languages,omitempty"`
}

// FailureSignature is the signature.yaml document carried by signatures/ packs.
type FailureSignature struct {
	APIVersion string         `json:"apiVersion" yaml:"apiVersion"`
	Kind       string         `json:"kind" yaml:"kind"`
	Metadata   SignatureMeta  `json:"metadata" yaml:"metadata"`
	Spec       FailureSigSpec `json:"spec" yaml:"spec"`
}

// SignatureMeta holds the metadata block of a FailureSignature document.
type SignatureMeta struct {
	Name string `json:"name" yaml:"name"`
}

// FailureSigSpec defines patterns, queries, Kubernetes CEL matchers, and test samples.
type FailureSigSpec struct {
	Description string            `json:"description" yaml:"description"`
	Sources     []string          `json:"sources" yaml:"sources"`
	LogPatterns []string          `json:"logPatterns,omitempty" yaml:"logPatterns,omitempty"`
	Queries     map[string]string `json:"queries,omitempty" yaml:"queries,omitempty"`
	Kubernetes  []SignatureK8s    `json:"kubernetes,omitempty" yaml:"kubernetes,omitempty"`
	Samples     SignatureSamples  `json:"samples" yaml:"samples"`
}

// SignatureK8s defines one Kubernetes resource CEL matcher inside a FailureSignature.
type SignatureK8s struct {
	APIVersion string `json:"apiVersion" yaml:"apiVersion"`
	Kind       string `json:"kind" yaml:"kind"`
	Match      string `json:"match" yaml:"match"`
}

// SignatureSamples holds positive and negative sample lines verifying logPatterns.
type SignatureSamples struct {
	Match   []string `json:"match" yaml:"match"`
	NoMatch []string `json:"noMatch" yaml:"noMatch"`
}

// PackParameter defines one template parameter for parameterized packs.
type PackParameter struct {
	Name        string   `json:"name" yaml:"name"`
	Description string   `json:"description,omitempty" yaml:"description,omitempty"`
	Required    bool     `json:"required,omitempty" yaml:"required,omitempty"`
	Default     string   `json:"default,omitempty" yaml:"default,omitempty"`
	Enum        []string `json:"enum,omitempty" yaml:"enum,omitempty"`
}

// PackRequiredRBAC declares read and write Kubernetes RBAC rules needed by a pack.
type PackRequiredRBAC struct {
	Read  []RBACRule `json:"read,omitempty" yaml:"read,omitempty"`
	Write []RBACRule `json:"write,omitempty" yaml:"write,omitempty"`
}

// RBACRule represents a single Kubernetes PolicyRule subset.
type RBACRule struct {
	APIGroups []string `json:"apiGroups" yaml:"apiGroups"`
	Resources []string `json:"resources" yaml:"resources"`
	Verbs     []string `json:"verbs" yaml:"verbs"`
}

// PackBundle holds a loaded CatalogPack together with its manifests, README, eval fixtures, and provenance.
type PackBundle struct {
	Pack           CatalogPack       `json:"pack"`
	ManifestFiles  map[string]string `json:"manifestFiles,omitempty"`
	TemplateYAML   string            `json:"templateYaml"`
	Signature      *FailureSignature `json:"signature,omitempty"`
	ReadmeMD       string            `json:"readmeMd,omitempty"`
	Evals          map[string]string `json:"evals,omitempty"`
	Files          []string          `json:"files,omitempty"`
	FixturesDigest string            `json:"fixturesDigest,omitempty"`
	Source         string            `json:"source,omitempty"`
	SourceRef      string            `json:"sourceRef,omitempty"`
	Digest         string            `json:"digest,omitempty"`
	Path           string            `json:"path,omitempty"`
}

// Clone returns a deep copy of the PackBundle so cached copies are never mutated by callers.
func (b *PackBundle) Clone() *PackBundle {
	if b == nil {
		return nil
	}
	cp := *b
	cp.Pack = cloneCatalogPack(b.Pack)
	if len(b.ManifestFiles) > 0 {
		cp.ManifestFiles = make(map[string]string, len(b.ManifestFiles))
		for k, v := range b.ManifestFiles {
			cp.ManifestFiles[k] = v
		}
	}
	if b.Signature != nil {
		sig := *b.Signature
		sig.Spec.Sources = slices.Clone(b.Signature.Spec.Sources)
		sig.Spec.LogPatterns = slices.Clone(b.Signature.Spec.LogPatterns)
		if len(b.Signature.Spec.Queries) > 0 {
			sig.Spec.Queries = make(map[string]string, len(b.Signature.Spec.Queries))
			for k, v := range b.Signature.Spec.Queries {
				sig.Spec.Queries[k] = v
			}
		}
		sig.Spec.Kubernetes = slices.Clone(b.Signature.Spec.Kubernetes)
		sig.Spec.Samples.Match = slices.Clone(b.Signature.Spec.Samples.Match)
		sig.Spec.Samples.NoMatch = slices.Clone(b.Signature.Spec.Samples.NoMatch)
		cp.Signature = &sig
	}
	if len(b.Evals) > 0 {
		cp.Evals = make(map[string]string, len(b.Evals))
		for k, v := range b.Evals {
			cp.Evals[k] = v
		}
	}
	cp.Files = slices.Clone(b.Files)
	return &cp
}

func cloneCatalogPack(p CatalogPack) CatalogPack {
	out := p
	out.Metadata.Tags = slices.Clone(p.Metadata.Tags)
	out.Metadata.Maintainers = slices.Clone(p.Metadata.Maintainers)
	out.Spec.Manifests = slices.Clone(p.Spec.Manifests)
	if p.Spec.DependsOn != nil {
		d := *p.Spec.DependsOn
		d.Connectors = slices.Clone(p.Spec.DependsOn.Connectors)
		d.Signatures = slices.Clone(p.Spec.DependsOn.Signatures)
		d.Validators = slices.Clone(p.Spec.DependsOn.Validators)
		out.Spec.DependsOn = &d
	}
	if p.Spec.Safety != nil {
		s := *p.Spec.Safety
		if p.Spec.Safety.Rollback != nil {
			rb := *p.Spec.Safety.Rollback
			s.Rollback = &rb
		}
		if len(p.Spec.Safety.Actions) > 0 {
			s.Actions = make([]SafetyAction, len(p.Spec.Safety.Actions))
			copy(s.Actions, p.Spec.Safety.Actions)
		}
		if p.Spec.Safety.Requires != nil {
			req := *p.Spec.Safety.Requires
			req.Connectors = slices.Clone(p.Spec.Safety.Requires.Connectors)
			req.K8sReadScopes = cloneRBACRules(p.Spec.Safety.Requires.K8sReadScopes)
			if p.Spec.Safety.Requires.Validator != nil {
				v := *p.Spec.Safety.Requires.Validator
				v.Profiles = slices.Clone(p.Spec.Safety.Requires.Validator.Profiles)
				req.Validator = &v
			}
			s.Requires = &req
		}
		out.Spec.Safety = &s
	}
	out.Spec.Evals = slices.Clone(p.Spec.Evals)
	if p.Spec.Connector != nil {
		c := *p.Spec.Connector
		c.Capabilities = slices.Clone(p.Spec.Connector.Capabilities)
		c.Compatible = slices.Clone(p.Spec.Connector.Compatible)
		out.Spec.Connector = &c
	}
	if p.Spec.Signature != nil {
		s := *p.Spec.Signature
		s.Sources = slices.Clone(p.Spec.Signature.Sources)
		out.Spec.Signature = &s
	}
	if p.Spec.Validator != nil {
		v := *p.Spec.Validator
		v.Profiles = slices.Clone(p.Spec.Validator.Profiles)
		v.Tools = slices.Clone(p.Spec.Validator.Tools)
		v.Languages = slices.Clone(p.Spec.Validator.Languages)
		out.Spec.Validator = &v
	}
	if len(p.Spec.Parameters) > 0 {
		out.Spec.Parameters = make([]PackParameter, len(p.Spec.Parameters))
		for i, param := range p.Spec.Parameters {
			param.Enum = slices.Clone(param.Enum)
			out.Spec.Parameters[i] = param
		}
	}
	out.Spec.RequiredRBAC.Read = cloneRBACRules(p.Spec.RequiredRBAC.Read)
	out.Spec.RequiredRBAC.Write = cloneRBACRules(p.Spec.RequiredRBAC.Write)
	out.Spec.RequiredSecrets = slices.Clone(p.Spec.RequiredSecrets)
	return out
}

func cloneRBACRules(in []RBACRule) []RBACRule {
	if len(in) == 0 {
		return nil
	}
	out := make([]RBACRule, len(in))
	for i, r := range in {
		out[i] = RBACRule{
			APIGroups: slices.Clone(r.APIGroups),
			Resources: slices.Clone(r.Resources),
			Verbs:     slices.Clone(r.Verbs),
		}
	}
	return out
}

// Index is the machine-readable Catalog v2 manifest serialized as index.json.
type Index struct {
	SchemaVersion string         `json:"schemaVersion"`
	GeneratedAt   time.Time      `json:"generatedAt"`
	CatalogName   string         `json:"catalogName,omitempty"`
	APIVersion    string         `json:"apiVersion,omitempty"`
	Version       string         `json:"version,omitempty"`
	Categories    map[string]int `json:"categories,omitempty"`
	Packs         []IndexEntry   `json:"packs"`
}

// IndexSafety summarizes a Playbook pack's safety contract inside index.json.
type IndexSafety struct {
	Ceiling          string              `json:"ceiling"`
	DefaultTrust     string              `json:"defaultTrust"`
	RollbackStrategy string              `json:"rollbackStrategy,omitempty"`
	Actions          []IndexSafetyAction `json:"actions,omitempty"`
	Connectors       []string            `json:"requiredConnectors,omitempty"`
	ValidatorVariant string              `json:"requiredValidator,omitempty"`
}

// IndexSafetyAction summarizes one action's kind and autonomy ceiling in index.json.
type IndexSafetyAction struct {
	Name    string `json:"name"`
	Kind    string `json:"kind"`
	Ceiling string `json:"ceiling"`
}

// IndexEntry summarizes one pack inside a Catalog v2 index.json.
type IndexEntry struct {
	ID               string            `json:"id"`
	Name             string            `json:"name"`
	Category         Category          `json:"category"`
	Version          string            `json:"version"`
	Title            string            `json:"title"`
	Description      string            `json:"description"`
	Tags             []string          `json:"tags,omitempty"`
	Maintainers      []string          `json:"maintainers,omitempty"`
	MinFaberVersion  string            `json:"minFaberVersion,omitempty"`
	Tier             Tier              `json:"tier"`
	DefaultTrustMode string            `json:"defaultTrustMode,omitempty"`
	Path             string            `json:"path,omitempty"`
	Digest           string            `json:"digest,omitempty"`
	Files            []string          `json:"files,omitempty"`
	DependsOn        *PackDependencies `json:"dependsOn,omitempty"`
	OCI              string            `json:"oci,omitempty"`
	Safety           *IndexSafety      `json:"safety,omitempty"`
	EvalKinds        []string          `json:"evalKinds,omitempty"`
	FixturesDigest   string            `json:"fixturesDigest,omitempty"`
	ConnectorType    string            `json:"connectorType,omitempty"`
	Priority         string            `json:"priority,omitempty"`
	Capabilities     []string          `json:"capabilities,omitempty"`
	SignatureSources []string          `json:"signatureSources,omitempty"`
	ValidatorVariant string            `json:"validatorVariant,omitempty"`
	ValidatorImage   string            `json:"validatorImage,omitempty"`
	Profiles         []string          `json:"profiles,omitempty"`
	Parameters       []PackParameter   `json:"parameters,omitempty"`
	RequiredRBAC     PackRequiredRBAC  `json:"requiredRBAC,omitempty"`
	RequiredSecrets  []string          `json:"requiredSecrets,omitempty"`
	Source           string            `json:"source,omitempty"`
	SourceRef        string            `json:"sourceRef,omitempty"`
}

// IndexEntryFromBundle builds a Catalog v2 IndexEntry from a loaded PackBundle.
func IndexEntryFromBundle(b *PackBundle) IndexEntry {
	cp := cloneCatalogPack(b.Pack)
	path := b.Path
	if path == "" {
		path = cp.ID()
	}
	entry := IndexEntry{
		ID:               cp.ID(),
		Name:             cp.Metadata.Name,
		Category:         cp.Metadata.Category,
		Version:          cp.Metadata.Version,
		Title:            cp.Metadata.Title,
		Description:      cp.Metadata.Description,
		Tags:             cp.Metadata.Tags,
		Maintainers:      cp.Metadata.Maintainers,
		MinFaberVersion:  cp.Spec.MinFaberVersion,
		Tier:             cp.Spec.Tier,
		DefaultTrustMode: cp.DefaultTrustMode(),
		Path:             path,
		Digest:           b.Digest,
		Files:            slices.Clone(b.Files),
		DependsOn:        cp.Spec.DependsOn,
		Parameters:       cp.Spec.Parameters,
		RequiredRBAC:     cp.EffectiveRequiredRBAC(),
		RequiredSecrets:  cp.Spec.RequiredSecrets,
		Source:           b.Source,
		SourceRef:        b.SourceRef,
	}

	switch cp.Metadata.Category {
	case CategoryPlaybooks:
		major := strings.SplitN(cp.Metadata.Version, ".", 2)[0]
		if major != "" {
			entry.OCI = fmt.Sprintf("ghcr.io/faberops/catalog/playbooks/%s:%s", cp.Metadata.Name, major)
		}
		if s := cp.Spec.Safety; s != nil {
			is := &IndexSafety{
				Ceiling:      s.Ceiling,
				DefaultTrust: s.DefaultTrust,
			}
			if s.Rollback != nil {
				is.RollbackStrategy = s.Rollback.Strategy
			}
			for _, a := range s.Actions {
				is.Actions = append(is.Actions, IndexSafetyAction{
					Name:    a.Name,
					Kind:    a.Kind,
					Ceiling: a.Ceiling,
				})
			}
			if s.Requires != nil {
				is.Connectors = slices.Clone(s.Requires.Connectors)
				if s.Requires.Validator != nil {
					is.ValidatorVariant = s.Requires.Validator.Variant
				}
			}
			entry.Safety = is
		}
		kinds := make(map[string]bool, len(cp.Spec.Evals))
		for _, ev := range cp.Spec.Evals {
			kinds[ev.Kind] = true
		}
		for _, k := range RequiredEvalKinds() {
			if kinds[k] {
				entry.EvalKinds = append(entry.EvalKinds, k)
			}
		}
		entry.FixturesDigest = b.FixturesDigest
	case CategoryConnectors:
		if c := cp.Spec.Connector; c != nil {
			entry.ConnectorType = c.Type
			entry.Priority = c.Priority
			entry.Capabilities = slices.Clone(c.Capabilities)
		}
	case CategorySignatures:
		if s := cp.Spec.Signature; s != nil {
			entry.SignatureSources = slices.Clone(s.Sources)
		}
	case CategoryValidators:
		if v := cp.Spec.Validator; v != nil {
			entry.ValidatorVariant = v.Variant
			entry.ValidatorImage = v.Image
			entry.Profiles = slices.Clone(v.Profiles)
		}
	}

	return entry
}

// NormalizePackID cleans a pack identifier string and trims surrounding slashes or spaces.
func NormalizePackID(id string) string {
	trimmed := strings.TrimSpace(id)
	trimmed = strings.Trim(trimmed, "/")
	return trimmed
}
