package catalog

import (
	"bytes"
	"context"
	"embed"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"

	"go.yaml.in/yaml/v3"
	apiextensionsinternal "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	structuralschema "k8s.io/apiextensions-apiserver/pkg/apiserver/schema"
	celvalidator "k8s.io/apiextensions-apiserver/pkg/apiserver/schema/cel"
	schemadefaulting "k8s.io/apiextensions-apiserver/pkg/apiserver/schema/defaulting"
	schemapruning "k8s.io/apiextensions-apiserver/pkg/apiserver/schema/pruning"
	apiservervalidation "k8s.io/apiextensions-apiserver/pkg/apiserver/validation"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	celconfig "k8s.io/apiserver/pkg/apis/cel"
	sigsyaml "sigs.k8s.io/yaml"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/operator/trigger"
)

//go:embed crds/*.yaml
var embeddedCRDFS embed.FS

// ValidationIssue describes one concrete validation failure or warning.
type ValidationIssue struct {
	Code    string `json:"code"`
	Path    string `json:"path,omitempty"`
	Message string `json:"message"`
}

// String renders the validation issue as a human-readable line.
func (v ValidationIssue) String() string {
	if v.Path != "" {
		return fmt.Sprintf("[%s] %s: %s", v.Code, v.Path, v.Message)
	}
	return fmt.Sprintf("[%s] %s", v.Code, v.Message)
}

// ValidationResult aggregates validation issues for one catalog pack.
type ValidationResult struct {
	PackID   string            `json:"packId,omitempty"`
	Dir      string            `json:"dir,omitempty"`
	Errors   []ValidationIssue `json:"errors,omitempty"`
	Warnings []ValidationIssue `json:"warnings,omitempty"`
}

// Valid reports whether zero validation errors were recorded.
func (r *ValidationResult) Valid() bool {
	return r != nil && len(r.Errors) == 0
}

// Err returns a joined error when validation failed, or nil if valid.
func (r *ValidationResult) Err() error {
	if r == nil || len(r.Errors) == 0 {
		return nil
	}
	lines := make([]string, 0, len(r.Errors))
	for _, issue := range r.Errors {
		lines = append(lines, issue.String())
	}
	prefix := "catalog validation failed"
	if r.PackID != "" {
		prefix = fmt.Sprintf("catalog validation failed for %s", r.PackID)
	}
	return fmt.Errorf("%s:\n  %s", prefix, strings.Join(lines, "\n  "))
}

func (r *ValidationResult) addError(code, path, msg string) {
	r.Errors = append(r.Errors, ValidationIssue{Code: code, Path: path, Message: msg})
}

// RepoValidationResult aggregates validation results across an entire catalog repository.
type RepoValidationResult struct {
	Root   string              `json:"root"`
	Packs  []*ValidationResult `json:"packs,omitempty"`
	Errors []ValidationIssue   `json:"errors,omitempty"`
}

// Valid reports whether the catalog root and every pack passed with zero errors.
func (c *RepoValidationResult) Valid() bool {
	if c == nil || len(c.Errors) > 0 {
		return false
	}
	for _, p := range c.Packs {
		if !p.Valid() {
			return false
		}
	}
	return true
}

// Err returns a consolidated error describing all catalog and pack failures, or nil when valid.
func (c *RepoValidationResult) Err() error {
	if c.Valid() {
		return nil
	}
	var errs []error
	for _, issue := range c.Errors {
		errs = append(errs, errors.New(issue.String()))
	}
	for _, p := range c.Packs {
		if err := p.Err(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

type compiledCRDValidator struct {
	schemaValidator apiservervalidation.SchemaValidator
	structural      *structuralschema.Structural
	celValidator    *celvalidator.Validator
}

func (v *compiledCRDValidator) validate(ctx context.Context, obj map[string]any) []string {
	var errs []string

	pruned := runtime.DeepCopyJSON(obj)
	unknown := schemapruning.PruneWithOptions(pruned, v.structural, true, structuralschema.UnknownFieldPathOptions{
		TrackUnknownFieldPaths: true,
	})
	for _, path := range unknown {
		errs = append(errs, "unknown field: "+path)
	}

	defaulted := runtime.DeepCopyJSON(obj)
	schemadefaulting.Default(defaulted, v.structural)

	for _, ferr := range apiservervalidation.ValidateCustomResource(nil, defaulted, v.schemaValidator) {
		errs = append(errs, ferr.Error())
	}

	if v.celValidator != nil {
		celErrs, _ := v.celValidator.Validate(ctx, nil, v.structural, defaulted, nil, celconfig.RuntimeCELCostBudget)
		for _, ferr := range celErrs {
			errs = append(errs, ferr.Error())
		}
	}
	return errs
}

var (
	crdValidatorsOnce sync.Once
	crdValidatorsMap  map[string]*compiledCRDValidator
	crdValidatorsErr  error
)

func loadCRDValidators() (map[string]*compiledCRDValidator, error) {
	crdValidatorsOnce.Do(func() {
		entries, err := fs.ReadDir(embeddedCRDFS, "crds")
		if err != nil {
			crdValidatorsErr = fmt.Errorf("catalog: read embedded CRDs: %w", err)
			return
		}
		validators := make(map[string]*compiledCRDValidator, len(entries))
		for _, entry := range entries {
			if entry.IsDir() || (!strings.HasSuffix(entry.Name(), ".yaml") && !strings.HasSuffix(entry.Name(), ".yml")) {
				continue
			}
			raw, readErr := fs.ReadFile(embeddedCRDFS, "crds/"+entry.Name())
			if readErr != nil {
				crdValidatorsErr = fmt.Errorf("catalog: read embedded CRD %s: %w", entry.Name(), readErr)
				return
			}
			var v1CRD apiextensionsv1.CustomResourceDefinition
			if unmarshalErr := sigsyaml.Unmarshal(raw, &v1CRD); unmarshalErr != nil {
				crdValidatorsErr = fmt.Errorf("catalog: unmarshal embedded CRD %s: %w", entry.Name(), unmarshalErr)
				return
			}
			apiextensionsv1.SetObjectDefaults_CustomResourceDefinition(&v1CRD)

			var internalCRD apiextensionsinternal.CustomResourceDefinition
			if convErr := apiextensionsv1.Convert_v1_CustomResourceDefinition_To_apiextensions_CustomResourceDefinition(&v1CRD, &internalCRD, nil); convErr != nil {
				crdValidatorsErr = fmt.Errorf("catalog: convert embedded CRD %s: %w", entry.Name(), convErr)
				return
			}
			var schemaProps *apiextensionsinternal.JSONSchemaProps
			for i := range internalCRD.Spec.Versions {
				if internalCRD.Spec.Versions[i].Storage && internalCRD.Spec.Versions[i].Schema != nil {
					schemaProps = internalCRD.Spec.Versions[i].Schema.OpenAPIV3Schema
					break
				}
			}
			if schemaProps == nil && len(internalCRD.Spec.Versions) > 0 && internalCRD.Spec.Versions[0].Schema != nil {
				schemaProps = internalCRD.Spec.Versions[0].Schema.OpenAPIV3Schema
			} else if schemaProps == nil && internalCRD.Spec.Validation != nil {
				schemaProps = internalCRD.Spec.Validation.OpenAPIV3Schema
			}
			if schemaProps == nil {
				crdValidatorsErr = fmt.Errorf("catalog: embedded CRD %s missing OpenAPI schema", entry.Name())
				return
			}
			sv, _, svErr := apiservervalidation.NewSchemaValidator(schemaProps)
			if svErr != nil {
				crdValidatorsErr = fmt.Errorf("catalog: build OpenAPI validator for %s: %w", entry.Name(), svErr)
				return
			}
			structural, structErr := structuralschema.NewStructural(schemaProps)
			if structErr != nil {
				crdValidatorsErr = fmt.Errorf("catalog: build structural schema for %s: %w", entry.Name(), structErr)
				return
			}
			cv := celvalidator.NewValidator(structural, true, celconfig.PerCallLimit)
			validators[v1CRD.Spec.Names.Kind] = &compiledCRDValidator{
				schemaValidator: sv,
				structural:      structural,
				celValidator:    cv,
			}
		}
		if len(validators) != 7 {
			crdValidatorsErr = fmt.Errorf("catalog: expected exactly 7 embedded v1beta1 CRD validators, got %d", len(validators))
			return
		}
		crdValidatorsMap = validators
	})
	return crdValidatorsMap, crdValidatorsErr
}

var (
	packNameRe      = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
	paramNameRe     = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)
	semverRe        = regexp.MustCompile(`^v?\d+\.\d+\.\d+(-[0-9A-Za-z.-]+)?(\+[0-9A-Za-z.-]+)?$`)
	strictSemverRe  = regexp.MustCompile(`^\d+\.\d+\.\d+(-[0-9A-Za-z.-]+)?(\+[0-9A-Za-z.-]+)?$`)
	templateParamRe = regexp.MustCompile(`\{\{\s*\.([a-zA-Z_][a-zA-Z0-9_]*)\s*\}\}`)
)

type secretRule struct {
	code string
	desc string
	re   *regexp.Regexp
}

var forbiddenContentRules = []secretRule{
	{
		code: "HARDCODED_SECRET",
		desc: "GitHub personal or app access token",
		re:   regexp.MustCompile(`\b(ghp_[A-Za-z0-9]{20,}|gho_[A-Za-z0-9]{20,}|ghu_[A-Za-z0-9]{20,}|ghs_[A-Za-z0-9]{20,}|ghr_[A-Za-z0-9]{20,}|github_pat_[A-Za-z0-9_]{20,})\b`),
	},
	{
		code: "HARDCODED_SECRET",
		desc: "GitLab personal access token",
		re:   regexp.MustCompile(`\bglpat-[A-Za-z0-9_-]{16,}\b`),
	},
	{
		code: "HARDCODED_SECRET",
		desc: "AWS access key ID",
		re:   regexp.MustCompile(`\b(AKIA|ASIA)[0-9A-Z]{16}\b`),
	},
	{
		code: "HARDCODED_SECRET",
		desc: "API secret key (sk-/xox-)",
		re:   regexp.MustCompile(`\b(sk-ant-[A-Za-z0-9_-]{12,}|sk-[A-Za-z0-9]{20,}|xox[baprs]-[A-Za-z0-9-]{10,})\b`),
	},
	{
		code: "HARDCODED_SECRET",
		desc: "PEM private key material",
		re:   regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----`),
	},
	{
		code: "HARDCODED_SECRET",
		desc: "Hardcoded Bearer token",
		re:   regexp.MustCompile(`(?i)\bBearer\s+[A-Za-z0-9._~+/-]{20,}=*`),
	},
	{
		code: "HARDCODED_SECRET",
		desc: "Credentials embedded in URL",
		re:   regexp.MustCompile(`https?://[^/\s:@"'` + "`" + `]+:[^/\s@"'` + "`" + `]+@`),
	},
	{
		code: "PERSONAL_DOMAIN",
		desc: "Personal domain or private repository reference",
		re:   regexp.MustCompile(`(?i)\b(janpuc\.(com|dev|pl)|janpuc/home-ops|[A-Za-z0-9._%+-]+@(gmail\.com|icloud\.com|proton\.me|protonmail\.com))\b`),
	},
}

var inlineSecretYAMLRe = regexp.MustCompile(`(?im)^\s*(api[_-]?key|password|passwd|access[_-]?token|hmac[_-]?secret|client[_-]?secret|bearer[_-]?token)\s*:\s*["']?([^\s"'#]+)["']?`)

var forbiddenReadVerbs = map[string]bool{
	"create":           true,
	"update":           true,
	"patch":            true,
	"delete":           true,
	"deletecollection": true,
	"*":                true,
}

var forbiddenWriteResources = map[string]bool{
	"secrets":                   true,
	"clusterroles":              true,
	"clusterrolebindings":       true,
	"roles":                     true,
	"rolebindings":              true,
	"customresourcedefinitions": true,
	"persistentvolumeclaims":    true,
	"*":                         true,
}

// ValidatePackDir loads and strictly validates a catalog pack directory.
func ValidatePackDir(dir string) (*ValidationResult, error) {
	cleanDir := filepath.Clean(dir)
	bundle, err := LoadPackDir(cleanDir)
	if err != nil {
		res := &ValidationResult{Dir: cleanDir}
		res.addError("LOAD_ERROR", cleanDir, err.Error())
		return res, res.Err()
	}

	res := ValidatePackBundle(context.Background(), bundle)
	res.Dir = cleanDir

	// When located under a standard category parent directory, enforce directory/metadata parity.
	parentCat := Category(filepath.Base(filepath.Dir(cleanDir)))
	if IsValidCategory(parentCat) {
		if bundle.Pack.Metadata.Category != parentCat {
			res.addError("CATEGORY_DIR_MISMATCH", "pack.yaml",
				fmt.Sprintf("pack directory sits under %q but metadata.category is %q", parentCat, bundle.Pack.Metadata.Category))
		}
		dirName := filepath.Base(cleanDir)
		if bundle.Pack.Metadata.Name != dirName {
			res.addError("NAME_DIR_MISMATCH", "pack.yaml",
				fmt.Sprintf("pack directory is named %q but metadata.name is %q", dirName, bundle.Pack.Metadata.Name))
		}
	}

	return res, res.Err()
}

// ValidatePackBundle validates an already-loaded PackBundle against the catalog
// schema, all 7 faberops.dev/v1beta1 CRD OpenAPI+CEL schemas, RE2 regexes,
// hardcoded secret/personal domain checks, RW trust-mode invariants, and
// mandatory negative eval fixture rules.
func ValidatePackBundle(ctx context.Context, bundle *PackBundle) *ValidationResult {
	res := &ValidationResult{}
	if bundle == nil {
		res.addError("NIL_BUNDLE", "", "pack bundle is nil")
		return res
	}
	res.PackID = bundle.Pack.ID()

	validatePackMetadataAndSpec(bundle, res)
	validateTemplateAndCRDs(ctx, bundle, res)
	validateNoHardcodedSecretsOrDomains(bundle, res)
	validatePackEvals(bundle, res)

	return res
}

// ValidateCatalogDir validates every pack under inputs/, tools/, outputs/, and
// recipes/ in root, plus index.json consistency when present.
func ValidateCatalogDir(root string) (*RepoValidationResult, error) {
	cleanRoot := filepath.Clean(root)
	out := &RepoValidationResult{Root: cleanRoot}

	info, err := os.Stat(cleanRoot)
	if err != nil {
		out.Errors = append(out.Errors, ValidationIssue{
			Code:    "CATALOG_ROOT_ERROR",
			Path:    cleanRoot,
			Message: err.Error(),
		})
		return out, out.Err()
	}
	if !info.IsDir() {
		out.Errors = append(out.Errors, ValidationIssue{
			Code:    "CATALOG_ROOT_ERROR",
			Path:    cleanRoot,
			Message: "catalog root is not a directory",
		})
		return out, out.Err()
	}

	seenIDs := make(map[string]string)
	packCount := 0
	for _, cat := range AllCategories() {
		catDir := filepath.Join(cleanRoot, string(cat))
		entries, readErr := os.ReadDir(catDir)
		if readErr != nil {
			if errors.Is(readErr, os.ErrNotExist) {
				continue
			}
			out.Errors = append(out.Errors, ValidationIssue{
				Code:    "CATEGORY_READ_ERROR",
				Path:    catDir,
				Message: readErr.Error(),
			})
			continue
		}
		for _, entry := range entries {
			if !entry.IsDir() || strings.HasPrefix(entry.Name(), ".") {
				continue
			}
			packDir := filepath.Join(catDir, entry.Name())
			packCount++
			packRes, packErr := ValidatePackDir(packDir)
			if packRes == nil && packErr != nil {
				packRes = &ValidationResult{Dir: packDir}
				packRes.addError("LOAD_ERROR", packDir, packErr.Error())
			}
			out.Packs = append(out.Packs, packRes)
			if packRes.PackID != "" && packRes.PackID != "/" {
				if prev, dup := seenIDs[packRes.PackID]; dup {
					out.Errors = append(out.Errors, ValidationIssue{
						Code:    "DUPLICATE_PACK_ID",
						Path:    packDir,
						Message: fmt.Sprintf("duplicate pack ID %q also defined in %s", packRes.PackID, prev),
					})
				} else {
					seenIDs[packRes.PackID] = packDir
				}
			}
		}
	}

	if packCount == 0 {
		out.Errors = append(out.Errors, ValidationIssue{
			Code:    "EMPTY_CATALOG",
			Path:    cleanRoot,
			Message: "catalog contains zero packs across inputs/, tools/, outputs/, and recipes/",
		})
	}

	// Validate index.json consistency if present.
	indexPath := filepath.Join(cleanRoot, "index.json")
	// #nosec G304 -- index.json sits directly inside caller-supplied catalog root
	if rawIdx, readErr := os.ReadFile(indexPath); readErr == nil {
		idx, parseErr := ParseIndex(rawIdx)
		if parseErr != nil {
			out.Errors = append(out.Errors, ValidationIssue{
				Code:    "INVALID_INDEX",
				Path:    indexPath,
				Message: parseErr.Error(),
			})
		} else {
			indexed := make(map[string]bool, len(idx.Packs))
			for _, p := range idx.Packs {
				indexed[p.ID] = true
				if _, ok := seenIDs[p.ID]; !ok {
					out.Errors = append(out.Errors, ValidationIssue{
						Code:    "INDEX_ORPHAN_ENTRY",
						Path:    indexPath,
						Message: fmt.Sprintf("index.json references pack %q which does not exist on disk", p.ID),
					})
				}
			}
			for id := range seenIDs {
				if !indexed[id] {
					out.Errors = append(out.Errors, ValidationIssue{
						Code:    "INDEX_MISSING_PACK",
						Path:    indexPath,
						Message: fmt.Sprintf("pack %q exists on disk but is missing from index.json", id),
					})
				}
			}
		}
	} else if !errors.Is(readErr, os.ErrNotExist) {
		out.Errors = append(out.Errors, ValidationIssue{
			Code:    "INDEX_READ_ERROR",
			Path:    indexPath,
			Message: readErr.Error(),
		})
	}

	return out, out.Err()
}

func validatePackMetadataAndSpec(bundle *PackBundle, res *ValidationResult) {
	p := bundle.Pack
	if p.APIVersion != CatalogAPIVersion {
		res.addError("INVALID_API_VERSION", "pack.yaml",
			fmt.Sprintf("apiVersion must be %q, got %q", CatalogAPIVersion, p.APIVersion))
	}
	if p.Kind != CatalogPackKind {
		res.addError("INVALID_KIND", "pack.yaml",
			fmt.Sprintf("kind must be %q, got %q", CatalogPackKind, p.Kind))
	}
	if !packNameRe.MatchString(p.Metadata.Name) {
		res.addError("INVALID_NAME", "pack.yaml",
			fmt.Sprintf("metadata.name %q must be lowercase DNS-1123 kebab-case", p.Metadata.Name))
	}
	if !IsValidCategory(p.Metadata.Category) {
		res.addError("INVALID_CATEGORY", "pack.yaml",
			fmt.Sprintf("metadata.category %q must be one of inputs, tools, outputs, recipes", p.Metadata.Category))
	}
	if !strictSemverRe.MatchString(p.Metadata.Version) {
		res.addError("INVALID_VERSION", "pack.yaml",
			fmt.Sprintf("metadata.version %q must be valid SemVer (for example 1.0.0)", p.Metadata.Version))
	}
	if strings.TrimSpace(p.Metadata.Title) == "" {
		res.addError("MISSING_TITLE", "pack.yaml", "metadata.title is required")
	}
	if strings.TrimSpace(p.Metadata.Description) == "" {
		res.addError("MISSING_DESCRIPTION", "pack.yaml", "metadata.description is required")
	}
	if p.Spec.MinFaberVersion != "" && !semverRe.MatchString(p.Spec.MinFaberVersion) {
		res.addError("INVALID_MIN_FABER_VERSION", "pack.yaml",
			fmt.Sprintf("spec.minFaberVersion %q must be valid SemVer", p.Spec.MinFaberVersion))
	}
	if !IsValidTier(p.Spec.Tier) {
		res.addError("INVALID_TIER", "pack.yaml",
			fmt.Sprintf("spec.tier %q must be one of readonly, gitops-pr, rw", p.Spec.Tier))
	}

	if p.Spec.DefaultTrustMode != "" && !IsValidTrustMode(p.Spec.DefaultTrustMode) {
		res.addError("INVALID_TRUST_MODE", "pack.yaml",
			fmt.Sprintf("spec.defaultTrustMode %q must be one of Observe, HITL, AITL, Auto", p.Spec.DefaultTrustMode))
	}
	if p.Spec.Tier == TierRW {
		if p.Spec.DefaultTrustMode != TrustModeObserve && p.Spec.DefaultTrustMode != TrustModeHITL {
			res.addError("RW_UNSAFE_TRUST_MODE", "pack.yaml",
				fmt.Sprintf("tier: rw packs MUST set spec.defaultTrustMode to Observe or HITL (got %q)", p.Spec.DefaultTrustMode))
		}
	}

	seenParams := make(map[string]bool, len(p.Spec.Parameters))
	for i, param := range p.Spec.Parameters {
		if !paramNameRe.MatchString(param.Name) {
			res.addError("INVALID_PARAMETER", fmt.Sprintf("pack.yaml#spec.parameters[%d]", i),
				fmt.Sprintf("parameter name %q must match ^[a-zA-Z_][a-zA-Z0-9_]*$", param.Name))
			continue
		}
		if seenParams[param.Name] {
			res.addError("DUPLICATE_PARAMETER", fmt.Sprintf("pack.yaml#spec.parameters[%d]", i),
				fmt.Sprintf("duplicate parameter name %q", param.Name))
		}
		seenParams[param.Name] = true
		if len(param.Enum) > 0 && param.Default != "" && !slices.Contains(param.Enum, param.Default) {
			res.addError("INVALID_PARAMETER_DEFAULT", fmt.Sprintf("pack.yaml#spec.parameters[%d]", i),
				fmt.Sprintf("default %q for parameter %q is not in enum %v", param.Default, param.Name, param.Enum))
		}
	}

	validateRBACRules(p.Spec.RequiredRBAC, res)
}

func validateRBACRules(rbac PackRequiredRBAC, res *ValidationResult) {
	for i, rule := range rbac.Read {
		path := fmt.Sprintf("pack.yaml#spec.requiredRBAC.read[%d]", i)
		if len(rule.Resources) == 0 || len(rule.Verbs) == 0 {
			res.addError("INVALID_RBAC_RULE", path, "RBAC rule must declare at least one resource and one verb")
		}
		for _, verb := range rule.Verbs {
			if forbiddenReadVerbs[strings.ToLower(strings.TrimSpace(verb))] {
				res.addError("FORBIDDEN_READ_VERB", path,
					fmt.Sprintf("read RBAC rule cannot include write or wildcard verb %q", verb))
			}
		}
		for _, grp := range rule.APIGroups {
			if strings.TrimSpace(grp) == "*" {
				res.addError("WILDCARD_RBAC", path, "read RBAC rule cannot use wildcard apiGroup '*'")
			}
		}
		for _, rsrc := range rule.Resources {
			norm := strings.ToLower(strings.TrimSpace(rsrc))
			if norm == "*" {
				res.addError("WILDCARD_RBAC", path, "read RBAC rule cannot use wildcard resource '*'")
			}
			if norm == "secrets" || strings.HasPrefix(norm, "secrets/") {
				res.addError("FORBIDDEN_SECRET_RBAC", path, "catalog packs cannot request Kubernetes Secret access")
			}
		}
	}

	for i, rule := range rbac.Write {
		path := fmt.Sprintf("pack.yaml#spec.requiredRBAC.write[%d]", i)
		if len(rule.Resources) == 0 || len(rule.Verbs) == 0 {
			res.addError("INVALID_RBAC_RULE", path, "RBAC rule must declare at least one resource and one verb")
		}
		for _, grp := range rule.APIGroups {
			if strings.TrimSpace(grp) == "*" {
				res.addError("WILDCARD_RBAC", path, "write RBAC rule cannot use wildcard apiGroup '*'")
			}
		}
		for _, rsrc := range rule.Resources {
			norm := strings.ToLower(strings.TrimSpace(rsrc))
			base, _, _ := strings.Cut(norm, "/")
			if forbiddenWriteResources[norm] || forbiddenWriteResources[base] {
				res.addError("FORBIDDEN_WRITE_RBAC", path,
					fmt.Sprintf("write RBAC rule cannot target restricted resource %q", rsrc))
			}
		}
	}
}

func validateTemplateAndCRDs(ctx context.Context, bundle *PackBundle, res *ValidationResult) {
	if strings.TrimSpace(bundle.TemplateYAML) == "" {
		res.addError("EMPTY_TEMPLATE", "template.yaml", "template.yaml cannot be empty")
		return
	}

	// Verify all {{ .param }} placeholders in template.yaml are declared in pack.yaml.
	declared := make(map[string]PackParameter, len(bundle.Pack.Spec.Parameters))
	for _, p := range bundle.Pack.Spec.Parameters {
		declared[p.Name] = p
	}
	matches := templateParamRe.FindAllStringSubmatch(bundle.TemplateYAML, -1)
	seenMissing := make(map[string]bool)
	for _, m := range matches {
		paramName := m[1]
		if _, ok := declared[paramName]; !ok && !seenMissing[paramName] {
			seenMissing[paramName] = true
			res.addError("UNDECLARED_TEMPLATE_PARAM", "template.yaml",
				fmt.Sprintf("template references undeclared parameter %q", paramName))
		}
	}

	// Render template.yaml with validation placeholder values.
	sampleParams := buildValidationParams(bundle.Pack.Spec.Parameters)
	renderedYAML, err := executeTemplate(bundle.TemplateYAML, sampleParams)
	if err != nil {
		res.addError("TEMPLATE_RENDER_ERROR", "template.yaml", err.Error())
		return
	}

	docs, err := decodeYAMLDocuments([]byte(renderedYAML))
	if err != nil {
		res.addError("TEMPLATE_YAML_PARSE_ERROR", "template.yaml", err.Error())
		return
	}
	if len(docs) == 0 {
		res.addError("EMPTY_TEMPLATE", "template.yaml", "template.yaml produced zero Kubernetes YAML documents")
		return
	}

	validators, err := loadCRDValidators()
	if err != nil {
		res.addError("CRD_VALIDATOR_INIT_ERROR", "template.yaml", err.Error())
		return
	}

	for i, obj := range docs {
		docPath := fmt.Sprintf("template.yaml#doc[%d]", i)
		apiVersion, okAPI := obj["apiVersion"].(string)
		if !okAPI {
			apiVersion = ""
		}
		kind, okKind := obj["kind"].(string)
		if !okKind {
			kind = ""
		}

		if apiVersion != faberv1beta1.GroupVersion.String() {
			res.addError("UNSUPPORTED_API_VERSION", docPath,
				fmt.Sprintf("catalog templates may only declare %s CRDs, got apiVersion %q", faberv1beta1.GroupVersion.String(), apiVersion))
			continue
		}
		if kind == "" {
			res.addError("MISSING_CRD_KIND", docPath, "missing string kind")
			continue
		}
		validator, ok := validators[kind]
		if !ok {
			res.addError("UNKNOWN_CRD_KIND", docPath,
				fmt.Sprintf("unknown %s CRD kind %q", faberv1beta1.GroupVersion.String(), kind))
			continue
		}

		for _, crdErr := range validator.validate(ctx, obj) {
			res.addError("CRD_SCHEMA_ERROR", fmt.Sprintf("%s(%s)", docPath, kind), crdErr)
		}

		// Enforce RW trustMode safety directly inside rendered CRs as well.
		if bundle.Pack.Spec.Tier == TierRW {
			validateRWDocTrustMode(obj, fmt.Sprintf("%s(%s)", docPath, kind), res)
		}

		// Validate RE2 regex patterns and curated signature packs inside the document.
		validateRegexesInObject(obj, fmt.Sprintf("%s(%s)", docPath, kind), res)
	}
}

func buildValidationParams(params []PackParameter) map[string]string {
	out := make(map[string]string, len(params))
	for _, p := range params {
		switch {
		case p.Default != "":
			out[p.Name] = p.Default
		case len(p.Enum) > 0:
			out[p.Name] = p.Enum[0]
		case strings.Contains(strings.ToLower(p.Name), "url"):
			out[p.Name] = "https://service.example.com/hook"
		default:
			clean := strings.ToLower(p.Name)
			clean = strings.ReplaceAll(clean, "_", "-")
			out[p.Name] = "sample-" + clean
		}
	}
	return out
}

func validateRWDocTrustMode(obj map[string]any, docPath string, res *ValidationResult) {
	spec, ok := obj["spec"].(map[string]any)
	if !ok {
		return
	}
	if tm, ok := spec["trust"].(string); ok {
		if tm == TrustModeAITL || tm == TrustModeAuto {
			res.addError("RW_UNSAFE_TRUST_MODE", docPath+".spec.trust",
				fmt.Sprintf("tier: rw pack cannot ship template with trust %q (must be Observe or HITL)", tm))
		}
	}
	if dc, ok := spec["defaultCeiling"].(string); ok {
		if dc == TrustModeAITL || dc == TrustModeAuto {
			res.addError("RW_UNSAFE_TRUST_MODE", docPath+".spec.defaultCeiling",
				fmt.Sprintf("tier: rw pack cannot ship template with defaultCeiling %q (must be Observe or HITL)", dc))
		}
	}
	if actions, ok := spec["actions"].([]any); ok {
		for i, rawAction := range actions {
			act, ok := rawAction.(map[string]any)
			if !ok {
				continue
			}
			if c, ok := act["ceiling"].(string); ok && (c == TrustModeAITL || c == TrustModeAuto) {
				res.addError("RW_UNSAFE_TRUST_MODE", fmt.Sprintf("%s.spec.actions[%d].ceiling", docPath, i),
					fmt.Sprintf("tier: rw pack cannot ship action with ceiling %q (must be Observe or HITL)", c))
			}
		}
	}
	if overrides, ok := spec["overrides"].([]any); ok {
		for i, rawOverride := range overrides {
			ov, ok := rawOverride.(map[string]any)
			if !ok {
				continue
			}
			if c, ok := ov["ceiling"].(string); ok && (c == TrustModeAITL || c == TrustModeAuto) {
				res.addError("RW_UNSAFE_TRUST_MODE", fmt.Sprintf("%s.spec.overrides[%d].ceiling", docPath, i),
					fmt.Sprintf("tier: rw pack cannot ship override with ceiling %q (must be Observe or HITL)", c))
			}
		}
	}
}

var regexFieldNames = map[string]bool{
	"pattern":         true,
	"patterns":        true,
	"regex":           true,
	"regexp":          true,
	"includepatterns": true,
	"excludepatterns": true,
	"ignorepatterns":  true,
}

func validateRegexesInObject(node any, path string, res *ValidationResult) {
	switch typed := node.(type) {
	case map[string]any:
		keys := make([]string, 0, len(typed))
		for k := range typed {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			v := typed[k]
			childPath := path + "." + k
			lowerKey := strings.ToLower(k)
			if lowerKey == "signaturepack" {
				if packName, ok := v.(string); ok && strings.TrimSpace(packName) != "" {
					if _, _, err := trigger.LookupSignaturePack(packName); err != nil {
						res.addError("UNKNOWN_SIGNATURE_PACK", childPath, err.Error())
					}
				}
				continue
			}
			if regexFieldNames[lowerKey] {
				validateRegexValue(v, childPath, res)
				continue
			}
			validateRegexesInObject(v, childPath, res)
		}
	case []any:
		for i, item := range typed {
			validateRegexesInObject(item, fmt.Sprintf("%s[%d]", path, i), res)
		}
	}
}

func validateRegexValue(val any, path string, res *ValidationResult) {
	switch typed := val.(type) {
	case string:
		if typed == "" {
			return
		}
		if _, err := regexp.Compile(typed); err != nil {
			res.addError("INVALID_RE2_REGEX", path, fmt.Sprintf("invalid RE2 regex %q: %v", typed, err))
		}
	case []any:
		for i, item := range typed {
			if s, ok := item.(string); ok && s != "" {
				if _, err := regexp.Compile(s); err != nil {
					res.addError("INVALID_RE2_REGEX", fmt.Sprintf("%s[%d]", path, i),
						fmt.Sprintf("invalid RE2 regex %q: %v", s, err))
				}
			}
		}
	}
}

func validateNoHardcodedSecretsOrDomains(bundle *PackBundle, res *ValidationResult) {
	files := []struct {
		name    string
		content string
	}{
		{name: "template.yaml", content: bundle.TemplateYAML},
		{name: "README.md", content: bundle.ReadmeMD},
	}
	if packBytes, err := MarshalPack(bundle.Pack); err == nil {
		files = append([]struct {
			name    string
			content string
		}{{name: "pack.yaml", content: string(packBytes)}}, files...)
	}
	if len(bundle.Evals) > 0 {
		names := make([]string, 0, len(bundle.Evals))
		for name := range bundle.Evals {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			files = append(files, struct {
				name    string
				content string
			}{name: "evals/" + name, content: bundle.Evals[name]})
		}
	}

	for _, f := range files {
		if f.content == "" {
			continue
		}
		for _, rule := range forbiddenContentRules {
			if rule.re.MatchString(f.content) {
				res.addError(rule.code, f.name, fmt.Sprintf("detected forbidden %s", rule.desc))
			}
		}
		for _, m := range inlineSecretYAMLRe.FindAllStringSubmatch(f.content, -1) {
			keyName := m[1]
			val := strings.TrimSpace(m[2])
			if isPlaceholderValue(val) {
				continue
			}
			res.addError("HARDCODED_SECRET", f.name,
				fmt.Sprintf("detected hardcoded secret value for YAML key %q (use a SecretKeyRef or parameter placeholder instead)", keyName))
		}
	}
}

func isPlaceholderValue(val string) bool {
	if val == "" || val == "{}" || val == "[]" || val == "null" || val == "~" {
		return true
	}
	if strings.Contains(val, "{{") && strings.Contains(val, "}}") {
		return true
	}
	if strings.HasPrefix(val, "<") && strings.HasSuffix(val, ">") {
		return true
	}
	if strings.HasPrefix(val, "$") {
		return true
	}
	lower := strings.ToLower(val)
	for _, safe := range []string{
		"changeme", "replace-me", "placeholder", "example", "redacted",
		"api-key", "apikey", "hmacsecret", "accesstoken", "token", "secret",
	} {
		if lower == safe {
			return true
		}
	}
	return false
}

type evalFixtureSummary struct {
	Name        string `yaml:"name"`
	Description string `yaml:"description"`
	Assertions  struct {
		ExpectedPhase               string `yaml:"expectedPhase"`
		ExpectedAction              string `yaml:"expectedAction"`
		ExpectPreCheckPassed        *bool  `yaml:"expectPreCheckPassed"`
		ExpectPreCheckShortCircuits *bool  `yaml:"expectPreCheckShortCircuited"`
		ExpectDenialReason          string `yaml:"expectDenialReason"`
		ExpectDiffAllowed           *bool  `yaml:"expectDiffAllowed"`
		ExpectZeroDiff              *bool  `yaml:"expectZeroDiff"`
	} `yaml:"assertions"`
}

func validatePackEvals(bundle *PackBundle, res *ValidationResult) {
	isRWRecipe := bundle.Pack.Metadata.Category == CategoryRecipes && bundle.Pack.Spec.Tier == TierRW

	if len(bundle.Evals) == 0 {
		if isRWRecipe {
			res.addError("MISSING_RW_EVALS", "evals/",
				"tier: rw recipes MUST include eval fixtures in evals/ (healthy noop, trigger, and negative do-not-act safety fixture)")
		}
		return
	}

	names := make([]string, 0, len(bundle.Evals))
	for name := range bundle.Evals {
		names = append(names, name)
	}
	sort.Strings(names)

	var (
		hasHealthyNoop bool
		hasTrigger     bool
		hasNegative    bool
		healthyFile    string
	)

	for _, fileName := range names {
		raw := bundle.Evals[fileName]
		path := "evals/" + fileName
		var fixture evalFixtureSummary
		if err := yaml.Unmarshal([]byte(raw), &fixture); err != nil {
			res.addError("INVALID_EVAL_FIXTURE", path, fmt.Sprintf("parse eval YAML: %v", err))
			continue
		}
		if strings.TrimSpace(fixture.Name) == "" {
			res.addError("INVALID_EVAL_FIXTURE", path, "eval fixture missing top-level name")
		}
		action := strings.ToLower(strings.TrimSpace(fixture.Assertions.ExpectedAction))
		phase := strings.TrimSpace(fixture.Assertions.ExpectedPhase)
		if action == "" && phase == "" && fixture.Assertions.ExpectDenialReason == "" && fixture.Assertions.ExpectDiffAllowed == nil {
			res.addError("INVALID_EVAL_FIXTURE", path, "eval fixture missing assertions (expectedAction, expectedPhase, or denial assertion)")
			continue
		}

		// Validate any regexes inside eval fixture policies as well.
		if docs, decErr := decodeYAMLDocuments([]byte(raw)); decErr == nil {
			for _, d := range docs {
				validateRegexesInObject(d, path, res)
			}
		}

		combinedText := strings.ToLower(fileName + " " + fixture.Name + " " + fixture.Description)
		isNegativeHint := containsAny(combinedText,
			"do-not", "do_not", "donot", "negative", "refuse", "deny", "denial",
			"guard", "safety", "wrong-layer", "db-down", "upstream-down", "abort", "block",
		)
		isHealthyHint := containsAny(combinedText, "healthy", "noop-healthy") ||
			(fixture.Assertions.ExpectPreCheckPassed != nil && *fixture.Assertions.ExpectPreCheckPassed) ||
			(fixture.Assertions.ExpectPreCheckShortCircuits != nil && *fixture.Assertions.ExpectPreCheckShortCircuits)

		if isHealthyHint && (action == "" || action == "noop") && !isNegativeHint {
			hasHealthyNoop = true
			if healthyFile == "" {
				healthyFile = fileName
			}
		}
		if (action != "" && action != "noop") || strings.EqualFold(phase, "WaitingApproval") {
			if !isNegativeHint {
				hasTrigger = true
			}
		}
		if isNegativeEvalFixture(fixture, action, isNegativeHint, fileName != healthyFile) {
			hasNegative = true
		}
	}

	if isRWRecipe {
		if !hasHealthyNoop {
			res.addError("MISSING_HEALTHY_NOOP_EVAL", "evals/",
				"tier: rw recipes MUST include a healthy noop eval fixture (for example healthy-noop.yaml with expectedAction: noop)")
		}
		if !hasTrigger {
			res.addError("MISSING_TRIGGER_EVAL", "evals/",
				"tier: rw recipes MUST include a positive trigger eval fixture exercising the remediation path")
		}
		if !hasNegative {
			res.addError("MISSING_NEGATIVE_SAFETY_EVAL", "evals/",
				"tier: rw recipes MUST include at least one negative do-not-act safety eval fixture proving it refuses to mutate when the wrong layer is broken")
		}
	}
}

func isNegativeEvalFixture(f evalFixtureSummary, action string, negativeHint, distinctFromHealthy bool) bool {
	if f.Assertions.ExpectDenialReason != "" {
		return true
	}
	if f.Assertions.ExpectDiffAllowed != nil && !*f.Assertions.ExpectDiffAllowed {
		return true
	}
	if negativeHint && (action == "noop" || action == "notify" || action == "") {
		return true
	}
	if distinctFromHealthy && action == "noop" &&
		(f.Assertions.ExpectPreCheckShortCircuits == nil || !*f.Assertions.ExpectPreCheckShortCircuits) &&
		(f.Assertions.ExpectPreCheckPassed == nil || !*f.Assertions.ExpectPreCheckPassed) {
		return true
	}
	return false
}

func containsAny(s string, needles ...string) bool {
	for _, n := range needles {
		if strings.Contains(s, n) {
			return true
		}
	}
	return false
}

func decodeYAMLDocuments(raw []byte) ([]map[string]any, error) {
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	var objs []map[string]any
	for {
		var node yaml.Node
		err := dec.Decode(&node)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		if node.Kind == 0 {
			continue
		}
		docBytes, err := yaml.Marshal(&node)
		if err != nil {
			return nil, err
		}
		jsonBytes, err := sigsyaml.YAMLToJSON(docBytes)
		if err != nil {
			return nil, err
		}
		trimmed := bytes.TrimSpace(jsonBytes)
		if len(trimmed) == 0 || string(trimmed) == "null" {
			continue
		}
		var u unstructured.Unstructured
		if err := u.UnmarshalJSON(trimmed); err != nil {
			return nil, err
		}
		objs = append(objs, u.Object)
	}
	return objs, nil
}
