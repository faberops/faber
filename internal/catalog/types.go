package catalog

import (
	"fmt"
	"slices"
	"strings"
	"time"
)

const (
	// CatalogAPIVersion is the canonical apiVersion for pack.yaml manifests.
	CatalogAPIVersion = "catalog.faberops.dev/v1alpha1"
	// CatalogPackKind is the canonical kind for pack.yaml manifests.
	CatalogPackKind = "CatalogPack"
	// IndexSchemaVersion is the current index.json schema version.
	IndexSchemaVersion = "v1"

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

// Category identifies one of the four composable catalog primitives.
type Category string

const (
	// CategoryInputs holds reusable trigger, preCheck, and signature fragments.
	CategoryInputs Category = "inputs"
	// CategoryTools holds reusable ToolProfile bundles (MCP, K8s scopes, sandbox profiles).
	CategoryTools Category = "tools"
	// CategoryOutputs holds reusable ActionProfile and NotificationProfile bundles.
	CategoryOutputs Category = "outputs"
	// CategoryRecipes holds end-to-end PolicyTemplate and MaintenancePolicy blueprints.
	CategoryRecipes Category = "recipes"
)

// AllCategories returns all four canonical catalog categories in display order.
func AllCategories() []Category {
	return []Category{CategoryRecipes, CategoryInputs, CategoryTools, CategoryOutputs}
}

// IsValidCategory reports whether c is one of the four canonical catalog categories.
func IsValidCategory(c Category) bool {
	switch c {
	case CategoryInputs, CategoryTools, CategoryOutputs, CategoryRecipes:
		return true
	default:
		return false
	}
}

// Tier classifies the operational blast radius of a catalog pack.
type Tier string

const (
	// TierReadOnly packs only observe cluster/log/metric state and emit notifications or reports.
	TierReadOnly Tier = "readonly"
	// TierGitOpsPR packs open or update GitOps pull requests after offline validation.
	TierGitOpsPR Tier = "gitops-pr"
	// TierRW packs execute live cluster mutations (such as rollout-restart or scale) via ActionProfile.
	TierRW Tier = "rw"
)

// IsValidTier reports whether t is a recognized catalog tier.
func IsValidTier(t Tier) bool {
	switch t {
	case TierReadOnly, TierGitOpsPR, TierRW:
		return true
	default:
		return false
	}
}

// Trust mode constants matching api/v1alpha1.TrustMode values.
const (
	TrustModeObserve = "Observe"
	TrustModeHITL    = "HITL"
	TrustModeAITL    = "AITL"
	TrustModeAuto    = "Auto"
)

// IsValidTrustMode reports whether mode is a recognized Faber trust mode.
func IsValidTrustMode(mode string) bool {
	switch mode {
	case TrustModeObserve, TrustModeHITL, TrustModeAITL, TrustModeAuto:
		return true
	default:
		return false
	}
}

// CatalogPack represents a pack.yaml manifest inside a catalog repository.
//
//nolint:revive // CatalogPack matches the canonical catalog.faberops.dev/v1alpha1 kind name.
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

// PackSpec defines compatibility, safety tier, parameters, RBAC, and secrets for a CatalogPack.
type PackSpec struct {
	MinFaberVersion  string           `json:"minFaberVersion,omitempty" yaml:"minFaberVersion,omitempty"`
	Tier             Tier             `json:"tier" yaml:"tier"`
	DefaultTrustMode string           `json:"defaultTrustMode,omitempty" yaml:"defaultTrustMode,omitempty"`
	DependsOn        PackDependencies `json:"dependsOn,omitempty" yaml:"dependsOn,omitempty"`
	Parameters       []PackParameter  `json:"parameters,omitempty" yaml:"parameters,omitempty"`
	RequiredRBAC     PackRequiredRBAC `json:"requiredRBAC,omitempty" yaml:"requiredRBAC,omitempty"`
	RequiredSecrets  []string         `json:"requiredSecrets,omitempty" yaml:"requiredSecrets,omitempty"`
}

// PackDependencies lists sibling catalog packs referenced by a pack.
type PackDependencies struct {
	Inputs  []PackDependency `json:"inputs,omitempty" yaml:"inputs,omitempty"`
	Tools   []PackDependency `json:"tools,omitempty" yaml:"tools,omitempty"`
	Outputs []PackDependency `json:"outputs,omitempty" yaml:"outputs,omitempty"`
	Recipes []PackDependency `json:"recipes,omitempty" yaml:"recipes,omitempty"`
}

// PackDependency references one sibling pack by name and optional semver constraint.
type PackDependency struct {
	Name    string `json:"name" yaml:"name"`
	Version string `json:"version,omitempty" yaml:"version,omitempty"`
}

// PackParameter declares one template substitution variable accepted by RenderPack.
type PackParameter struct {
	Name        string   `json:"name" yaml:"name"`
	Description string   `json:"description,omitempty" yaml:"description,omitempty"`
	Required    bool     `json:"required,omitempty" yaml:"required,omitempty"`
	Default     string   `json:"default,omitempty" yaml:"default,omitempty"`
	Enum        []string `json:"enum,omitempty" yaml:"enum,omitempty"`
}

// PackRequiredRBAC separates read-only and write Kubernetes RBAC requirements.
type PackRequiredRBAC struct {
	Read  []RBACRule `json:"read,omitempty" yaml:"read,omitempty"`
	Write []RBACRule `json:"write,omitempty" yaml:"write,omitempty"`
}

// RBACRule describes one Kubernetes RBAC PolicyRule required by a pack.
type RBACRule struct {
	APIGroups []string `json:"apiGroups" yaml:"apiGroups"`
	Resources []string `json:"resources" yaml:"resources"`
	Verbs     []string `json:"verbs" yaml:"verbs"`
}

// PackBundle holds a loaded CatalogPack together with its template, README, eval fixtures, and provenance.
type PackBundle struct {
	Pack         CatalogPack       `json:"pack"`
	TemplateYAML string            `json:"templateYaml"`
	ReadmeMD     string            `json:"readmeMd,omitempty"`
	Evals        map[string]string `json:"evals,omitempty"`
	Source       string            `json:"source,omitempty"`
	SourceRef    string            `json:"sourceRef,omitempty"`
	Digest       string            `json:"digest,omitempty"`
	Path         string            `json:"path,omitempty"`
}

// Clone returns a deep copy of the PackBundle so cached copies are never mutated by callers.
func (b *PackBundle) Clone() *PackBundle {
	if b == nil {
		return nil
	}
	cp := *b
	cp.Pack = cloneCatalogPack(b.Pack)
	if len(b.Evals) > 0 {
		cp.Evals = make(map[string]string, len(b.Evals))
		for k, v := range b.Evals {
			cp.Evals[k] = v
		}
	}
	return &cp
}

func cloneCatalogPack(p CatalogPack) CatalogPack {
	out := p
	out.Metadata.Tags = slices.Clone(p.Metadata.Tags)
	out.Metadata.Maintainers = slices.Clone(p.Metadata.Maintainers)
	out.Spec.DependsOn.Inputs = slices.Clone(p.Spec.DependsOn.Inputs)
	out.Spec.DependsOn.Tools = slices.Clone(p.Spec.DependsOn.Tools)
	out.Spec.DependsOn.Outputs = slices.Clone(p.Spec.DependsOn.Outputs)
	out.Spec.DependsOn.Recipes = slices.Clone(p.Spec.DependsOn.Recipes)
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

// Index is the machine-readable catalog manifest serialized as index.json.
type Index struct {
	SchemaVersion string       `json:"schemaVersion"`
	GeneratedAt   time.Time    `json:"generatedAt"`
	CatalogName   string       `json:"catalogName,omitempty"`
	Version       string       `json:"version,omitempty"`
	Packs         []IndexEntry `json:"packs"`
}

// IndexEntry summarizes one pack inside a catalog index.json.
type IndexEntry struct {
	ID               string           `json:"id"`
	Name             string           `json:"name"`
	Category         Category         `json:"category"`
	Version          string           `json:"version"`
	Title            string           `json:"title"`
	Description      string           `json:"description"`
	Tags             []string         `json:"tags,omitempty"`
	Maintainers      []string         `json:"maintainers,omitempty"`
	MinFaberVersion  string           `json:"minFaberVersion,omitempty"`
	Tier             Tier             `json:"tier"`
	DefaultTrustMode string           `json:"defaultTrustMode,omitempty"`
	Parameters       []PackParameter  `json:"parameters,omitempty"`
	RequiredRBAC     PackRequiredRBAC `json:"requiredRBAC,omitempty"`
	RequiredSecrets  []string         `json:"requiredSecrets,omitempty"`
	Path             string           `json:"path,omitempty"`
	Digest           string           `json:"digest,omitempty"`
	Source           string           `json:"source,omitempty"`
	SourceRef        string           `json:"sourceRef,omitempty"`
}

// IndexEntryFromBundle builds an IndexEntry from a loaded PackBundle.
func IndexEntryFromBundle(b *PackBundle) IndexEntry {
	cp := cloneCatalogPack(b.Pack)
	path := b.Path
	if path == "" {
		path = cp.ID()
	}
	return IndexEntry{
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
		DefaultTrustMode: cp.Spec.DefaultTrustMode,
		Parameters:       cp.Spec.Parameters,
		RequiredRBAC:     cp.Spec.RequiredRBAC,
		RequiredSecrets:  cp.Spec.RequiredSecrets,
		Path:             path,
		Digest:           b.Digest,
		Source:           b.Source,
		SourceRef:        b.SourceRef,
	}
}

// NormalizePackID cleans a pack identifier string and trims surrounding slashes or spaces.
func NormalizePackID(id string) string {
	trimmed := strings.TrimSpace(id)
	trimmed = strings.Trim(trimmed, "/")
	return trimmed
}
