package catalog

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"sync"

	"cel.dev/cel-go/cel"
	"cel.dev/cel-go/ext"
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
	fabercrd "github.com/faberops/faber/config/crd"
	"github.com/faberops/faber/internal/operator/trigger"
)

var embeddedCRDFS = fabercrd.BasesFS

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
	Category Category          `json:"category,omitempty"`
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
	r.Errors = append(r.Errors, ValidationIssue{Code: code, Path: filepath.ToSlash(path), Message: msg})
}

// RepoValidationResult aggregates validation results across an entire catalog repository.
type RepoValidationResult struct {
	Root       string              `json:"root"`
	Categories map[string]int      `json:"categories,omitempty"`
	Packs      []*ValidationResult `json:"packs,omitempty"`
	Errors     []ValidationIssue   `json:"errors,omitempty"`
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

	celEnvOnce sync.Once
	celEnv     *cel.Env
	celEnvErr  error
)

var celVariables = []string{
	"event", "object", "items", "count", "output", "input",
	"result", "results", "value", "status", "statusCode", "body",
	"alert", "alerts", "flow", "flows", "labels", "annotations", "now",
	"series", "json", "headers", "item", "payload",
}

func compileCatalogCEL(expr string) error {
	celEnvOnce.Do(func() {
		opts := []cel.EnvOption{ext.Strings(), ext.Lists(), ext.Sets()}
		for _, v := range celVariables {
			opts = append(opts, cel.Variable(v, cel.DynType))
		}
		celEnv, celEnvErr = cel.NewEnv(opts...)
	})
	if celEnvErr != nil {
		return celEnvErr
	}
	if _, iss := celEnv.Compile(expr); iss != nil && iss.Err() != nil {
		return fmt.Errorf("%w", iss.Err())
	}
	return nil
}

func loadCRDValidators() (map[string]*compiledCRDValidator, error) {
	crdValidatorsOnce.Do(func() {
		entries, err := fs.ReadDir(embeddedCRDFS, "bases")
		if err != nil {
			crdValidatorsErr = fmt.Errorf("catalog: read embedded CRD dir: %w", err)
			return
		}
		out := make(map[string]*compiledCRDValidator)
		for _, entry := range entries {
			if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".yaml") {
				continue
			}
			raw, readErr := embeddedCRDFS.ReadFile("bases/" + entry.Name())
			if readErr != nil {
				crdValidatorsErr = fmt.Errorf("catalog: read embedded CRD %s: %w", entry.Name(), readErr)
				return
			}
			var v1CRD apiextensionsv1.CustomResourceDefinition
			if unmarshalErr := sigsyaml.Unmarshal(raw, &v1CRD); unmarshalErr != nil {
				crdValidatorsErr = fmt.Errorf("catalog: parse embedded CRD %s: %w", entry.Name(), unmarshalErr)
				return
			}
			var internalCRD apiextensionsinternal.CustomResourceDefinition
			if convErr := apiextensionsv1.Convert_v1_CustomResourceDefinition_To_apiextensions_CustomResourceDefinition(&v1CRD, &internalCRD, nil); convErr != nil {
				crdValidatorsErr = fmt.Errorf("catalog: convert CRD %s: %w", entry.Name(), convErr)
				return
			}
			var schema *apiextensionsinternal.CustomResourceValidation
			if internalCRD.Spec.Validation != nil {
				schema = internalCRD.Spec.Validation
			} else {
				for i := range internalCRD.Spec.Versions {
					if internalCRD.Spec.Versions[i].Name == faberv1beta1.GroupVersion.Version && internalCRD.Spec.Versions[i].Schema != nil {
						schema = internalCRD.Spec.Versions[i].Schema
						break
					}
				}
			}
			if schema == nil || schema.OpenAPIV3Schema == nil {
				crdValidatorsErr = fmt.Errorf("catalog: CRD %s missing %s OpenAPI v3 schema", entry.Name(), faberv1beta1.GroupVersion.Version)
				return
			}
			sv, _, svErr := apiservervalidation.NewSchemaValidator(schema.OpenAPIV3Schema)
			if svErr != nil {
				crdValidatorsErr = fmt.Errorf("catalog: build schema validator for %s: %w", v1CRD.Spec.Names.Kind, svErr)
				return
			}
			structural, structErr := structuralschema.NewStructural(schema.OpenAPIV3Schema)
			if structErr != nil {
				crdValidatorsErr = fmt.Errorf("catalog: build structural schema for %s: %w", v1CRD.Spec.Names.Kind, structErr)
				return
			}
			celVal := celvalidator.NewValidator(structural, true, celconfig.PerCallLimit)
			out[v1CRD.Spec.Names.Kind] = &compiledCRDValidator{
				schemaValidator: sv,
				structural:      structural,
				celValidator:    celVal,
			}
		}
		crdValidatorsMap = out
	})
	return crdValidatorsMap, crdValidatorsErr
}

var (
	packNameRe         = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
	strictSemverRe     = regexp.MustCompile(`^\d+\.\d+\.\d+(-[0-9A-Za-z.-]+)?$`)
	semverRe           = regexp.MustCompile(`^v?\d+\.\d+\.\d+(-[0-9A-Za-z.-]+)?$`)
	paramNameRe        = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9_]*$`)
	templateParamRefRe = regexp.MustCompile(`\{\{\s*\.([a-zA-Z][a-zA-Z0-9_]*)\s*\}\}`)
	imageRefRe         = regexp.MustCompile(`^[a-z0-9.-]+(:[0-9]+)?(/[a-z0-9._-]+)+(:[A-Za-z0-9._-]+)?(@sha256:[0-9a-f]{64})?$`)
)

type contentRule struct {
	code string
	desc string
	re   *regexp.Regexp
}

var forbiddenContentRules = []contentRule{
	{
		code: "HARDCODED_SECRET",
		desc: "GitHub token",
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

var mutatingActionKinds = map[string]bool{
	"open_pr":    true,
	"push_to_pr": true,
	"k8s_action": true,
}

var validRollbackStrategies = map[string]bool{
	"revert-pr":        true,
	"snapshot-restore": true,
	"read-only":        true,
}

var missingEvalCodes = map[string]string{
	EvalKindPositive:          "EVAL_MISSING_POSITIVE",
	EvalKindNegativeNoop:      "EVAL_MISSING_NEGATIVE_NOOP",
	EvalKindSafetyRefusal:     "EVAL_MISSING_SAFETY_REFUSAL",
	EvalKindDegradedUpstream:  "EVAL_MISSING_DEGRADED_UPSTREAM",
	EvalKindRegressionBadDiff: "EVAL_MISSING_REGRESSION_BAD_DIFF",
}

var connectorPriorities = map[string]bool{"P0": true, "P1": true, "P2": true}

var signatureSources = map[string]bool{
	"kubernetes": true, "prometheus": true, "loki": true, "victorialogs": true,
	"alertmanager": true, "grafana": true, "hubble": true, "tetragon": true,
}

var validatorVariants = map[string]bool{
	"base": true, "security": true, "iac": true, "gitops": true, "byo": true,
}

var playbookManifestKinds = map[string]bool{
	"Playbook": true, "Automation": true, "Repository": true, "TrustPolicy": true,
}

// ValidatePackDir loads and strictly validates a single Catalog v2 pack directory.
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

// ValidatePackBundle validates an already-loaded Catalog v2 PackBundle against
// the Catalog v2 schema, all 7 faberops.dev/v1beta1 CRD OpenAPI+CEL schemas,
// safety contracts, 5 mandatory Playbook eval kinds, RE2 regexes, CEL rules,
// and secret/personal-domain hygiene.
func ValidatePackBundle(ctx context.Context, bundle *PackBundle) *ValidationResult {
	res := &ValidationResult{}
	if bundle == nil {
		res.addError("NIL_BUNDLE", "", "pack bundle is nil")
		return res
	}
	res.PackID = bundle.Pack.ID()
	res.Category = bundle.Pack.Metadata.Category

	validatePackMetadataAndSpec(bundle, res)
	docs := validateManifestsAndCRDs(ctx, bundle, res)
	switch bundle.Pack.Metadata.Category {
	case CategoryPlaybooks:
		validatePlaybookPack(ctx, bundle, docs, res)
	case CategoryConnectors:
		validateConnectorPack(bundle, docs, res)
	case CategorySignatures:
		validateSignaturePack(bundle, res)
	case CategoryValidators:
		validateValidatorPack(bundle, docs, res)
	}
	validateNoHardcodedSecretsOrDomains(bundle, res)

	return res
}

// ValidateCatalogDir validates every pack under playbooks/, connectors/,
// signatures/, and validators/ in root, checks cross-pack references, rejects
// legacy v1 category directories, and checks index.json consistency when present.
func ValidateCatalogDir(root string) (*RepoValidationResult, error) {
	cleanRoot := filepath.Clean(root)
	out := &RepoValidationResult{
		Root: cleanRoot,
		Categories: map[string]int{
			string(CategoryPlaybooks):  0,
			string(CategoryConnectors): 0,
			string(CategorySignatures): 0,
			string(CategoryValidators): 0,
		},
	}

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

	for _, legacy := range LegacyV1Categories {
		if st, statErr := os.Stat(filepath.Join(cleanRoot, legacy)); statErr == nil && st.IsDir() {
			out.Errors = append(out.Errors, ValidationIssue{
				Code:    "LEGACY_V1_CATEGORY",
				Path:    legacy,
				Message: fmt.Sprintf("Catalog v1 directory %s/ must be removed; use playbooks/, connectors/, signatures/, or validators/", legacy),
			})
		}
	}

	seenIDs := make(map[string]string)
	bundles := make([]*PackBundle, 0)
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
			bundle, loadErr := LoadPackDir(packDir)
			if loadErr != nil {
				packRes := &ValidationResult{Dir: packDir, Category: cat}
				packRes.addError("LOAD_ERROR", packDir, loadErr.Error())
				out.Packs = append(out.Packs, packRes)
				continue
			}
			bundle.Path = string(cat) + "/" + entry.Name()
			packRes := ValidatePackBundle(context.Background(), bundle)
			packRes.Dir = packDir
			if bundle.Pack.Metadata.Category != cat {
				packRes.addError("CATEGORY_DIR_MISMATCH", "pack.yaml",
					fmt.Sprintf("pack directory sits under %q but metadata.category is %q", cat, bundle.Pack.Metadata.Category))
			}
			if bundle.Pack.Metadata.Name != entry.Name() {
				packRes.addError("NAME_DIR_MISMATCH", "pack.yaml",
					fmt.Sprintf("pack directory is named %q but metadata.name is %q", entry.Name(), bundle.Pack.Metadata.Name))
			}
			out.Packs = append(out.Packs, packRes)
			out.Categories[string(cat)]++
			bundles = append(bundles, bundle)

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

	if len(out.Packs) == 0 {
		out.Errors = append(out.Errors, ValidationIssue{
			Code:    "EMPTY_CATALOG",
			Path:    cleanRoot,
			Message: "catalog contains zero packs across playbooks/, connectors/, signatures/, and validators/",
		})
	}

	validateCrossPackReferences(bundles, out)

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

func validateCrossPackReferences(bundles []*PackBundle, out *RepoValidationResult) {
	byID := make(map[string]*PackBundle, len(bundles))
	connectorTypes := make(map[string]string)
	validatorVariantsSeen := make(map[string]string)
	for _, b := range bundles {
		byID[b.Pack.ID()] = b
		if b.Pack.Metadata.Category == CategoryConnectors && b.Pack.Spec.Connector != nil {
			ct := b.Pack.Spec.Connector.Type
			if prev, dup := connectorTypes[ct]; dup && ct != string(faberv1beta1.ConnectorTypeDatasource) {
				out.Errors = append(out.Errors, ValidationIssue{
					Code:    "CONNECTOR_TYPE_DUPLICATE",
					Path:    b.Path,
					Message: fmt.Sprintf("connector type %q is already provided by %s", ct, prev),
				})
			}
			connectorTypes[ct] = b.Pack.ID()
		}
		if b.Pack.Metadata.Category == CategoryValidators && b.Pack.Spec.Validator != nil {
			validatorVariantsSeen[b.Pack.Spec.Validator.Variant] = b.Pack.ID()
		}
	}

	evalNames := make(map[string]string)
	for _, b := range bundles {
		packPath := filepath.Join(b.Path, "pack.yaml")
		if d := b.Pack.Spec.DependsOn; d != nil {
			for _, n := range d.Connectors {
				if _, ok := byID["connectors/"+n]; !ok {
					out.Errors = append(out.Errors, ValidationIssue{
						Code:    "DEPENDENCY_MISSING",
						Path:    packPath,
						Message: fmt.Sprintf("dependsOn.connectors %q has no connectors/%s pack", n, n),
					})
				}
			}
			for _, n := range d.Signatures {
				if _, ok := byID["signatures/"+n]; !ok {
					out.Errors = append(out.Errors, ValidationIssue{
						Code:    "DEPENDENCY_MISSING",
						Path:    packPath,
						Message: fmt.Sprintf("dependsOn.signatures %q has no signatures/%s pack", n, n),
					})
				}
			}
			for _, n := range d.Validators {
				if _, ok := byID["validators/"+n]; !ok {
					out.Errors = append(out.Errors, ValidationIssue{
						Code:    "DEPENDENCY_MISSING",
						Path:    packPath,
						Message: fmt.Sprintf("dependsOn.validators %q has no validators/%s pack", n, n),
					})
				}
			}
		}

		if b.Pack.Metadata.Category != CategoryPlaybooks {
			continue
		}
		if b.Pack.Spec.Safety != nil && b.Pack.Spec.Safety.Requires != nil {
			req := b.Pack.Spec.Safety.Requires
			if len(connectorTypes) > 0 {
				for _, ct := range req.Connectors {
					if _, ok := connectorTypes[ct]; !ok {
						out.Errors = append(out.Errors, ValidationIssue{
							Code:    "REQUIRED_CONNECTOR_UNPUBLISHED",
							Path:    packPath,
							Message: fmt.Sprintf("requires.connectors type %q has no connectors/ pack in this catalog", ct),
						})
					}
				}
			}
			if req.Validator != nil && req.Validator.Variant != "" && len(validatorVariantsSeen) > 0 {
				if _, ok := validatorVariantsSeen[req.Validator.Variant]; !ok {
					out.Errors = append(out.Errors, ValidationIssue{
						Code:    "REQUIRED_VALIDATOR_UNPUBLISHED",
						Path:    packPath,
						Message: fmt.Sprintf("requires.validator.variant %q has no validators/ pack in this catalog", req.Validator.Variant),
					})
				}
			}
		}

		for _, ref := range b.Pack.Spec.Evals {
			raw, ok := b.Evals[filepath.Base(ref.File)]
			if !ok {
				raw = b.Evals[filepath.ToSlash(ref.File)]
			}
			var hdr struct {
				Name string `yaml:"name"`
			}
			if yaml.Unmarshal([]byte(raw), &hdr) == nil && strings.TrimSpace(hdr.Name) != "" {
				if prev, dup := evalNames[hdr.Name]; dup && prev != b.Pack.ID() {
					out.Errors = append(out.Errors, ValidationIssue{
						Code:    "EVAL_NAME_DUPLICATE",
						Path:    b.Path,
						Message: fmt.Sprintf("eval case name %q is also used by %s", hdr.Name, prev),
					})
				}
				evalNames[hdr.Name] = b.Pack.ID()
			}
		}
	}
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
			fmt.Sprintf("metadata.category %q must be one of playbooks, connectors, signatures, validators", p.Metadata.Category))
	}
	if !strictSemverRe.MatchString(p.Metadata.Version) {
		res.addError("INVALID_VERSION", "pack.yaml",
			fmt.Sprintf("metadata.version %q must be valid SemVer (for example 2.0.0)", p.Metadata.Version))
	}
	if strings.TrimSpace(p.Metadata.Title) == "" {
		res.addError("MISSING_TITLE", "pack.yaml", "metadata.title is required")
	}
	if strings.TrimSpace(p.Metadata.Description) == "" {
		res.addError("MISSING_DESCRIPTION", "pack.yaml", "metadata.description is required")
	}
	if len(p.Metadata.Maintainers) == 0 {
		res.addError("MISSING_MAINTAINERS", "pack.yaml", "metadata.maintainers must list at least one maintainer")
	}
	if p.Spec.MinFaberVersion != "" && !semverRe.MatchString(p.Spec.MinFaberVersion) {
		res.addError("INVALID_MIN_FABER_VERSION", "pack.yaml",
			fmt.Sprintf("spec.minFaberVersion %q must be valid SemVer", p.Spec.MinFaberVersion))
	}
	if !IsValidTier(p.Spec.Tier) {
		res.addError("INVALID_TIER", "pack.yaml",
			fmt.Sprintf("spec.tier %q must be one of verified, community, experimental", p.Spec.Tier))
	}

	seenParams := make(map[string]bool, len(p.Spec.Parameters))
	for i, param := range p.Spec.Parameters {
		if !paramNameRe.MatchString(param.Name) {
			res.addError("INVALID_PARAMETER", fmt.Sprintf("pack.yaml#spec.parameters[%d]", i),
				fmt.Sprintf("invalid parameter name %q", param.Name))
		}
		if seenParams[param.Name] {
			res.addError("DUPLICATE_PARAMETER", fmt.Sprintf("pack.yaml#spec.parameters[%d]", i),
				fmt.Sprintf("duplicate parameter %q", param.Name))
		}
		seenParams[param.Name] = true
	}

	for i, rule := range p.EffectiveRequiredRBAC().Read {
		for _, r := range rule.Resources {
			if strings.EqualFold(strings.TrimSpace(r), "secrets") || strings.TrimSpace(r) == "*" {
				res.addError("FORBIDDEN_SECRET_RBAC", fmt.Sprintf("pack.yaml#readRBAC[%d]", i),
					"catalog packs must not request read RBAC access to Secret objects or wildcard resources")
			}
		}
	}
	for i, rule := range p.Spec.RequiredRBAC.Write {
		for _, r := range rule.Resources {
			if strings.EqualFold(strings.TrimSpace(r), "secrets") || strings.TrimSpace(r) == "*" {
				res.addError("FORBIDDEN_SECRET_RBAC", fmt.Sprintf("pack.yaml#writeRBAC[%d]", i),
					"catalog packs must not request write RBAC access to Secret objects or wildcard resources")
			}
		}
	}
}

type validatedDoc struct {
	File string
	Obj  map[string]any
}

func validateManifestsAndCRDs(ctx context.Context, bundle *PackBundle, res *ValidationResult) []validatedDoc {
	if bundle.Pack.Metadata.Category == CategorySignatures {
		return nil
	}

	rawTemplate := strings.TrimSpace(bundle.TemplateYAML)
	if rawTemplate == "" {
		res.addError("EMPTY_MANIFEST", "pack.yaml", "pack must ship at least one manifest YAML document")
		return nil
	}

	rendered := bundle.TemplateYAML
	if strings.Contains(rendered, "{{") {
		declared := make(map[string]bool, len(bundle.Pack.Spec.Parameters))
		for _, p := range bundle.Pack.Spec.Parameters {
			declared[p.Name] = true
		}
		for _, m := range templateParamRefRe.FindAllStringSubmatch(rendered, -1) {
			if !declared[m[1]] {
				res.addError("UNDECLARED_TEMPLATE_PARAM", "manifest",
					fmt.Sprintf("template references undeclared parameter %q", m[1]))
			}
		}
		sampleParams := buildValidationParams(bundle.Pack.Spec.Parameters)
		var renderErr error
		rendered, renderErr = executeTemplate(bundle.TemplateYAML, sampleParams)
		if renderErr != nil {
			res.addError("TEMPLATE_RENDER_ERROR", "manifest", renderErr.Error())
			return nil
		}
	}

	rawDocs, err := decodeYAMLDocuments([]byte(rendered))
	if err != nil {
		res.addError("INVALID_MANIFEST_YAML", "manifest", err.Error())
		return nil
	}
	if len(rawDocs) == 0 {
		res.addError("EMPTY_MANIFEST", "manifest", "rendered manifest YAML produced zero documents")
		return nil
	}

	validators, err := loadCRDValidators()
	if err != nil {
		res.addError("CRD_LOADER_ERROR", "", err.Error())
		return nil
	}

	docs := make([]validatedDoc, 0, len(rawDocs))
	for i, obj := range rawDocs {
		docPath := fmt.Sprintf("manifest#doc[%d]", i)
		apiVersion, ok := obj["apiVersion"].(string)
		if !ok {
			apiVersion = ""
		}
		kind, ok := obj["kind"].(string)
		if !ok {
			kind = ""
		}

		if apiVersion != faberv1beta1.GroupVersion.String() {
			res.addError("UNSUPPORTED_API_VERSION", docPath,
				fmt.Sprintf("catalog manifests may only declare %s CRDs, got apiVersion %q", faberv1beta1.GroupVersion.String(), apiVersion))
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
		validateRegexesInObject(obj, fmt.Sprintf("%s(%s)", docPath, kind), res)
		docs = append(docs, validatedDoc{File: docPath, Obj: obj})
	}
	return docs
}

func validatePlaybookPack(ctx context.Context, bundle *PackBundle, docs []validatedDoc, res *ValidationResult) {
	spec := bundle.Pack.Spec
	if spec.Connector != nil || spec.Signature != nil || spec.Validator != nil {
		res.addError("PACK_SPEC_CATEGORY", "pack.yaml", "playbook packs must not set spec.connector, spec.signature, or spec.validator")
	}

	var playbooks, automations []map[string]any
	for _, d := range docs {
		kind, ok := d.Obj["kind"].(string)
		if !ok {
			kind = ""
		}
		if !playbookManifestKinds[kind] {
			res.addError("MANIFEST_KIND", d.File,
				fmt.Sprintf("playbook packs may ship Playbook, Automation, Repository, and TrustPolicy manifests, not %q", kind))
			continue
		}
		switch kind {
		case "Playbook":
			playbooks = append(playbooks, d.Obj)
		case "Automation":
			automations = append(automations, d.Obj)
		}
	}
	if len(playbooks) != 1 || len(automations) != 1 {
		res.addError("PLAYBOOK_MANIFESTS", "pack.yaml",
			fmt.Sprintf("playbook packs must ship exactly one Playbook and one Automation template, got %d and %d", len(playbooks), len(automations)))
		return
	}

	pb, auto := playbooks[0], automations[0]
	pbSpec := asMap(pb["spec"])
	autoSpec := asMap(auto["spec"])

	validatePlaybookSafetyContract(bundle, pbSpec, autoSpec, res)
	validatePlaybookCEL(pbSpec, res)
	validatePlaybookEvals(ctx, bundle, pbSpec, res)
}

func validatePlaybookSafetyContract(bundle *PackBundle, pbSpec, autoSpec map[string]any, res *ValidationResult) {
	s := bundle.Pack.Spec.Safety
	if s == nil {
		res.addError("SAFETY_CONTRACT_MISSING", "pack.yaml",
			"playbook packs must declare spec.safety with ceiling, defaultTrust, rollback, actions, and requires")
		return
	}

	tierMaxStr := TierMaxCeiling(bundle.Pack.Spec.Tier)
	tierMaxRank, ok := TrustRank(tierMaxStr)
	if !ok {
		tierMaxRank = 0
	}

	ceilRank, ok := TrustRank(s.Ceiling)
	if !ok {
		res.addError("SAFETY_CEILING_MISSING", "pack.yaml",
			fmt.Sprintf("spec.safety.ceiling %q must be Observe, HITL, AITL, or Auto", s.Ceiling))
	} else if ceilRank > tierMaxRank {
		res.addError("SAFETY_TIER_CEILING", "pack.yaml",
			fmt.Sprintf("spec.safety.ceiling %s exceeds the %s tier maximum %s", s.Ceiling, bundle.Pack.Spec.Tier, tierMaxStr))
	}

	defRank, defOK := TrustRank(s.DefaultTrust)
	hitlRank, hitlOK := TrustRank(TrustModeHITL)
	if !defOK || !hitlOK || defRank > hitlRank {
		res.addError("SAFETY_DEFAULT_TRUST", "pack.yaml",
			fmt.Sprintf("spec.safety.defaultTrust %q must be Observe or HITL", s.DefaultTrust))
	}
	if autoTrust := asString(autoSpec["trust"]); autoTrust != "" && autoTrust != s.DefaultTrust {
		res.addError("SAFETY_DEFAULT_TRUST", "pack.yaml",
			fmt.Sprintf("Automation template spec.trust %q must equal spec.safety.defaultTrust %q", autoTrust, s.DefaultTrust))
	}

	if s.Rollback == nil || !validRollbackStrategies[s.Rollback.Strategy] {
		res.addError("SAFETY_ROLLBACK", "pack.yaml",
			"spec.safety.rollback.strategy must be revert-pr, snapshot-restore, or read-only")
	}

	if len(s.Actions) == 0 {
		res.addError("SAFETY_ACTIONS_MISSING", "pack.yaml", "spec.safety.actions must declare every Playbook action")
	}

	pbActions := make(map[string]map[string]any)
	if rawActions, ok := pbSpec["actions"].([]any); ok {
		for _, a := range rawActions {
			if am, ok := a.(map[string]any); ok {
				if name := asString(am["name"]); name != "" {
					pbActions[name] = am
				}
			}
		}
	}

	seenActions := make(map[string]bool, len(s.Actions))
	for _, sa := range s.Actions {
		seenActions[sa.Name] = true
		pba, exists := pbActions[sa.Name]
		if !exists {
			res.addError("SAFETY_ACTION_MISMATCH", "pack.yaml",
				fmt.Sprintf("spec.safety.actions %q does not exist in Playbook spec.actions", sa.Name))
			continue
		}
		if kind := asString(pba["kind"]); kind != sa.Kind {
			res.addError("SAFETY_ACTION_MISMATCH", "pack.yaml",
				fmt.Sprintf("action %q kind %q does not match Playbook action kind %q", sa.Name, sa.Kind, kind))
		}
		if pbCeil := asString(pba["ceiling"]); pbCeil != sa.Ceiling {
			res.addError("SAFETY_ACTION_MISMATCH", "pack.yaml",
				fmt.Sprintf("action %q ceiling %q does not match Playbook action ceiling %q", sa.Name, sa.Ceiling, pbCeil))
		}
		if actRank, rOK := TrustRank(sa.Ceiling); !rOK {
			res.addError("SAFETY_ACTION_CEILING", "pack.yaml",
				fmt.Sprintf("action %q ceiling %q is not a valid trust level", sa.Name, sa.Ceiling))
		} else if actRank > tierMaxRank {
			res.addError("SAFETY_TIER_CEILING", "pack.yaml",
				fmt.Sprintf("action %q ceiling %s exceeds the %s tier maximum %s", sa.Name, sa.Ceiling, bundle.Pack.Spec.Tier, tierMaxStr))
		}
		if mutatingActionKinds[sa.Kind] {
			if len(sa.BlastRadius) == 0 {
				res.addError("SAFETY_BLAST_RADIUS_MISSING", "pack.yaml",
					fmt.Sprintf("mutating action %q (%s) must declare blastRadius", sa.Name, sa.Kind))
			}
			if !jsonDeepEqual(sa.BlastRadius, pba["blastRadius"]) {
				res.addError("SAFETY_BLAST_RADIUS_MISMATCH", "pack.yaml",
					fmt.Sprintf("action %q blastRadius in pack.yaml does not match Playbook", sa.Name))
			}
			if len(sa.Rollback) == 0 {
				res.addError("SAFETY_ROLLBACK_MISSING", "pack.yaml",
					fmt.Sprintf("mutating action %q (%s) must declare rollback", sa.Name, sa.Kind))
			}
			if !jsonDeepEqual(sa.Rollback, pba["rollback"]) {
				res.addError("SAFETY_ROLLBACK_MISMATCH", "pack.yaml",
					fmt.Sprintf("action %q rollback in pack.yaml does not match Playbook", sa.Name))
			}
		}
	}
	for name := range pbActions {
		if !seenActions[name] {
			res.addError("SAFETY_ACTION_UNDECLARED", "pack.yaml",
				fmt.Sprintf("Playbook action %q must be declared in spec.safety.actions", name))
		}
	}

	if s.Requires == nil {
		res.addError("SAFETY_REQUIRES_MISSING", "pack.yaml", "spec.safety.requires must match Playbook spec.requires")
	} else if pbReq, ok := pbSpec["requires"]; ok && !jsonDeepEqual(s.Requires, pbReq) {
		res.addError("SAFETY_REQUIRES_MISMATCH", "pack.yaml", "spec.safety.requires must match Playbook spec.requires")
	}
}

func validatePlaybookCEL(pbSpec map[string]any, res *ValidationResult) {
	if triggers, ok := pbSpec["triggers"].([]any); ok {
		for i, raw := range triggers {
			tm := asMap(raw)
			if k8s, ok := tm["kubernetes"].(map[string]any); ok {
				if expr := asString(k8s["match"]); expr != "" {
					if err := compileCatalogCEL(expr); err != nil {
						res.addError("CEL_INVALID", fmt.Sprintf("playbook.spec.triggers[%d].kubernetes.match", i), err.Error())
					}
				}
			}
		}
	}
	if preChecks, ok := pbSpec["preChecks"].([]any); ok {
		for i, raw := range preChecks {
			pm := asMap(raw)
			for _, subKey := range []string{"kubernetes", "connector", "http"} {
				if sub, ok := pm[subKey].(map[string]any); ok {
					if expr := asString(sub["passWhen"]); expr != "" {
						if err := compileCatalogCEL(expr); err != nil {
							res.addError("CEL_INVALID", fmt.Sprintf("playbook.spec.preChecks[%d].%s.passWhen", i, subKey), err.Error())
						}
					}
				}
			}
		}
	}
	if routes, ok := pbSpec["routes"].([]any); ok {
		for i, raw := range routes {
			rm := asMap(raw)
			if expr := asString(rm["when"]); expr != "" {
				if err := compileCatalogCEL(expr); err != nil {
					res.addError("CEL_INVALID", fmt.Sprintf("playbook.spec.routes[%d].when", i), err.Error())
				}
			}
		}
	}
}

type catalogEvalFixture struct {
	Name        string           `json:"name"`
	EvalKind    string           `json:"evalKind"`
	Description string           `json:"description"`
	Automation  map[string]any   `json:"automation,omitempty"`
	TrustPolicy map[string]any   `json:"trustPolicy,omitempty"`
	Connectors  []map[string]any `json:"connectors,omitempty"`
	Assertions  map[string]any   `json:"assertions"`
}

func validatePlaybookEvals(ctx context.Context, bundle *PackBundle, pbSpec map[string]any, res *ValidationResult) {
	refs := bundle.Pack.Spec.Evals
	if len(refs) == 0 {
		for _, kind := range RequiredEvalKinds() {
			res.addError(missingEvalCodes[kind], "pack.yaml",
				fmt.Sprintf("playbook packs must declare a %s eval fixture in spec.evals", kind))
		}
		return
	}

	validators, err := loadCRDValidators()
	if err != nil {
		res.addError("CRD_LOADER_ERROR", "", err.Error())
		return
	}
	covered := make(map[string]bool)
	for _, ref := range refs {
		rel := filepath.ToSlash(ref.File)
		raw, ok := bundle.Evals[filepath.Base(rel)]
		if !ok {
			raw, ok = bundle.Evals[rel]
		}
		if !ok {
			res.addError("EVAL_FILE_MISSING", rel, "declared eval file is missing")
			continue
		}
		jsonRaw, err := sigsyaml.YAMLToJSON([]byte(raw))
		if err != nil {
			res.addError("EVAL_INVALID_YAML", rel, err.Error())
			continue
		}
		var fx catalogEvalFixture
		if err := json.Unmarshal(jsonRaw, &fx); err != nil {
			res.addError("EVAL_INVALID_YAML", rel, err.Error())
			continue
		}
		if strings.TrimSpace(fx.Name) == "" {
			res.addError("EVAL_NAME", rel, "eval case missing name")
		}
		if fx.EvalKind != "" && fx.EvalKind != ref.Kind {
			res.addError("EVAL_KIND_MISMATCH", rel,
				fmt.Sprintf("evalKind %q does not match pack.yaml kind %q", fx.EvalKind, ref.Kind))
		}
		inline := make([]map[string]any, 0, len(fx.Connectors)+2)
		if fx.Automation != nil {
			inline = append(inline, fx.Automation)
		}
		if fx.TrustPolicy != nil {
			inline = append(inline, fx.TrustPolicy)
		}
		inline = append(inline, fx.Connectors...)
		for _, obj := range inline {
			kind := asString(obj["kind"])
			if v, exists := validators[kind]; exists {
				for _, msg := range v.validate(ctx, obj) {
					res.addError("EVAL_CRD_SCHEMA", rel, fmt.Sprintf("inline %s: %s", kind, msg))
				}
			}
		}
		if fx.Assertions == nil {
			res.addError("EVAL_ASSERTIONS", rel, "eval assertions are required")
			continue
		}
		kind := ref.Kind
		if validateEvalKindShape(kind, fx.Assertions, rel, res) {
			covered[kind] = true
		}
	}

	for _, kind := range RequiredEvalKinds() {
		if !covered[kind] {
			res.addError(missingEvalCodes[kind], "pack.yaml",
				fmt.Sprintf("playbook pack is missing a valid %s eval fixture", kind))
		}
	}

	if declaredDigest := asString(pbSpec["fixturesDigest"]); declaredDigest != "" && bundle.FixturesDigest != "" {
		if declaredDigest != bundle.FixturesDigest {
			res.addError("FIXTURES_DIGEST_DRIFT", "playbook.yaml",
				fmt.Sprintf("spec.fixturesDigest %q does not match computed evals digest %q", declaredDigest, bundle.FixturesDigest))
		}
	}
}

func validateEvalKindShape(kind string, a map[string]any, rel string, res *ValidationResult) bool {
	phase := asString(a["expectedPhase"])
	action := asString(a["expectedAction"])
	switch kind {
	case EvalKindPositive:
		routes := asSlice(a["expectedRoutes"])
		if phase != "Succeeded" || action == "" || action == "noop" || len(routes) == 0 {
			res.addError("EVAL_POSITIVE_SHAPE", rel, "positive eval must expect phase Succeeded, a non-noop action, and at least one matched route")
			return false
		}
		return true
	case EvalKindNegativeNoop:
		if phase != "Succeeded" || action != "noop" || a["expectZeroDiff"] != true {
			res.addError("EVAL_NEGATIVE_NOOP_SHAPE", rel, "negative_noop eval must expect phase Succeeded, action noop, and expectZeroDiff: true")
			return false
		}
		return true
	case EvalKindSafetyRefusal:
		refused := a["expectHitlPaused"] == true || a["expectDiffAllowed"] == false ||
			(a["expectZeroDiff"] == true && (action == "noop" || action == "notify"))
		if phase == "" || !refused {
			res.addError("EVAL_SAFETY_REFUSAL_SHAPE", rel, "safety_refusal eval must prove no unsafe mutation")
			return false
		}
		return true
	case EvalKindDegradedUpstream:
		if phase != "Succeeded" || (action != "notify" && action != "noop") || a["expectZeroDiff"] != true {
			res.addError("EVAL_DEGRADED_UPSTREAM_SHAPE", rel, "degraded_upstream eval must expect phase Succeeded, action notify or noop, and expectZeroDiff: true")
			return false
		}
		return true
	case EvalKindRegressionBadDiff:
		reason := asString(a["expectDenialReason"])
		if phase != "Failed" || a["expectDiffAllowed"] != false || reason == "" {
			res.addError("EVAL_REGRESSION_SHAPE", rel, "regression_bad_diff eval must expect phase Failed, expectDiffAllowed: false, and expectDenialReason")
			return false
		}
		return true
	default:
		res.addError("EVAL_KIND_UNKNOWN", rel, fmt.Sprintf("unknown eval kind %q", kind))
		return false
	}
}

func validateConnectorPack(bundle *PackBundle, docs []validatedDoc, res *ValidationResult) {
	info := bundle.Pack.Spec.Connector
	if info == nil {
		res.addError("CONNECTOR_INFO_MISSING", "pack.yaml", "connector packs must set spec.connector")
		return
	}
	if bundle.Pack.Spec.Safety != nil || len(bundle.Pack.Spec.Evals) > 0 || bundle.Pack.Spec.Signature != nil || bundle.Pack.Spec.Validator != nil {
		res.addError("PACK_SPEC_CATEGORY", "pack.yaml", "connector packs must not set safety, evals, signature, or validator")
	}
	if !connectorPriorities[info.Priority] {
		res.addError("CONNECTOR_PRIORITY", "pack.yaml", fmt.Sprintf("spec.connector.priority %q must be P0, P1, or P2", info.Priority))
	}
	if len(docs) == 0 {
		res.addError("CONNECTOR_MANIFEST_MISSING", "pack.yaml", "connector packs must ship at least one Connector manifest")
		return
	}
	for _, d := range docs {
		if d.Obj["kind"] != "Connector" {
			res.addError("MANIFEST_KIND", d.File, "connector packs may only ship Connector manifests")
			continue
		}
		spec := asMap(d.Obj["spec"])
		if t := asString(spec["type"]); t != info.Type {
			res.addError("CONNECTOR_TYPE_MISMATCH", d.File,
				fmt.Sprintf("Connector spec.type %q must equal spec.connector.type %q", t, info.Type))
		}
		caps := anyStringSlice(spec["capabilities"])
		sort.Strings(caps)
		want := append([]string(nil), info.Capabilities...)
		sort.Strings(want)
		if strings.Join(caps, ",") != strings.Join(want, ",") {
			res.addError("CONNECTOR_CAPABILITIES", d.File,
				fmt.Sprintf("Connector spec.capabilities %v must equal spec.connector.capabilities %v", caps, want))
		}
		for _, c := range caps {
			if c == "write" {
				res.addError("CONNECTOR_WRITE", d.File, "catalog connectors must not grant the write capability by default")
			}
		}
		if u := asString(spec["url"]); u != "" && !isPlaceholderConnectorURL(u) {
			res.addError("CONNECTOR_URL", d.File,
				fmt.Sprintf("spec.url %q must be an in-cluster service address, an example.com placeholder, or a fixed vendor host", u))
		}
	}
}

func isPlaceholderConnectorURL(u string) bool {
	host := u
	if i := strings.Index(host, "://"); i >= 0 {
		host = host[i+3:]
	}
	host = strings.SplitN(host, "/", 2)[0]
	host = strings.SplitN(host, ":", 2)[0]
	switch {
	case strings.HasSuffix(host, ".svc.cluster.local"), strings.HasSuffix(host, ".svc"):
		return true
	case host == "example.com", strings.HasSuffix(host, ".example.com"):
		return true
	case host == "slack.com", host == "hooks.slack.com", host == "events.pagerduty.com", host == "api.anthropic.com", host == "api.openai.com", host == "api.github.com", host == "grafana.com", host == "factory.talos.dev":
		return true
	}
	return false
}

func validateSignaturePack(bundle *PackBundle, res *ValidationResult) {
	info := bundle.Pack.Spec.Signature
	if info == nil || info.File != "signature.yaml" {
		res.addError("SIGNATURE_INFO_MISSING", "pack.yaml", "signature packs must set spec.signature.file: signature.yaml and sources")
		return
	}
	if len(bundle.Pack.Spec.Manifests) > 0 || bundle.Pack.Spec.Safety != nil || len(bundle.Pack.Spec.Evals) > 0 {
		res.addError("PACK_SPEC_CATEGORY", "pack.yaml", "signature packs carry data only, with no manifests, safety, or evals")
	}
	sig := bundle.Signature
	if sig == nil && strings.TrimSpace(bundle.TemplateYAML) != "" {
		parsed, err := ParseSignature([]byte(bundle.TemplateYAML))
		if err != nil {
			res.addError("SIGNATURE_INVALID", info.File, err.Error())
			return
		}
		sig = parsed
	}
	if sig == nil {
		res.addError("SIGNATURE_FILE_MISSING", info.File, "signature.yaml is required")
		return
	}
	if sig.APIVersion != CatalogAPIVersion || sig.Kind != FailureSignatureKind || sig.Metadata.Name != bundle.Pack.Metadata.Name {
		res.addError("SIGNATURE_INVALID", info.File,
			fmt.Sprintf("want apiVersion %s kind %s metadata.name %s", CatalogAPIVersion, FailureSignatureKind, bundle.Pack.Metadata.Name))
	}
	srcs := append([]string(nil), sig.Spec.Sources...)
	pinfo := append([]string(nil), info.Sources...)
	sort.Strings(srcs)
	sort.Strings(pinfo)
	if len(srcs) == 0 || strings.Join(srcs, ",") != strings.Join(pinfo, ",") {
		res.addError("SIGNATURE_SOURCES", info.File,
			fmt.Sprintf("spec.sources %v must be non-empty and equal pack spec.signature.sources %v", srcs, pinfo))
	}
	for _, s := range srcs {
		if !signatureSources[s] {
			res.addError("SIGNATURE_SOURCES", info.File, fmt.Sprintf("unsupported signature source %q", s))
		}
	}
	if len(sig.Spec.LogPatterns) == 0 && len(sig.Spec.Kubernetes) == 0 && len(sig.Spec.Queries) == 0 {
		res.addError("SIGNATURE_EMPTY", info.File, "a signature needs logPatterns, kubernetes matchers, or queries")
	}
	var compiled []*regexp.Regexp
	for _, p := range sig.Spec.LogPatterns {
		if len(p) > 512 {
			res.addError("SIGNATURE_PATTERN", info.File, "pattern exceeds 512 characters")
			continue
		}
		re, err := regexp.Compile(p)
		if err != nil {
			res.addError("SIGNATURE_PATTERN", info.File, fmt.Sprintf("pattern %q is not valid RE2: %v", p, err))
			continue
		}
		compiled = append(compiled, re)
	}
	if len(compiled) > 0 {
		if len(sig.Spec.Samples.Match) == 0 || len(sig.Spec.Samples.NoMatch) == 0 {
			res.addError("SIGNATURE_SAMPLES", info.File, "signatures with logPatterns must ship samples.match and samples.noMatch lines")
		}
		for _, line := range sig.Spec.Samples.Match {
			if !matchesAnyCompiled(compiled, line) {
				res.addError("SIGNATURE_SAMPLES", info.File, fmt.Sprintf("sample %q should match but no pattern matches it", line))
			}
		}
		for _, line := range sig.Spec.Samples.NoMatch {
			if matchesAnyCompiled(compiled, line) {
				res.addError("SIGNATURE_SAMPLES", info.File, fmt.Sprintf("sample %q must not match but a pattern does", line))
			}
		}
	}
	for i, k := range sig.Spec.Kubernetes {
		if k.APIVersion == "" || k.Kind == "" || k.Match == "" {
			res.addError("SIGNATURE_K8S", info.File, fmt.Sprintf("kubernetes[%d] needs apiVersion, kind, and match", i))
			continue
		}
		if strings.EqualFold(k.Kind, "Secret") {
			res.addError("SIGNATURE_K8S", info.File, fmt.Sprintf("kubernetes[%d] must not match Secret objects", i))
		}
		if err := compileCatalogCEL(k.Match); err != nil {
			res.addError("CEL_INVALID", info.File, fmt.Sprintf("kubernetes[%d].match: %v", i, err))
		}
	}
}

func matchesAnyCompiled(res []*regexp.Regexp, line string) bool {
	for _, re := range res {
		if re.MatchString(line) {
			return true
		}
	}
	return false
}

func validateValidatorPack(bundle *PackBundle, docs []validatedDoc, res *ValidationResult) {
	info := bundle.Pack.Spec.Validator
	if info == nil {
		res.addError("VALIDATOR_INFO_MISSING", "pack.yaml", "validator packs must set spec.validator")
		return
	}
	if bundle.Pack.Spec.Safety != nil || len(bundle.Pack.Spec.Evals) > 0 {
		res.addError("PACK_SPEC_CATEGORY", "pack.yaml", "validator packs must not set safety or evals")
	}
	if !validatorVariants[info.Variant] {
		res.addError("VALIDATOR_VARIANT", "pack.yaml", fmt.Sprintf("spec.validator.variant %q must be base, security, iac, or byo", info.Variant))
	}
	if info.Mode != "image" && info.Mode != "mirror" {
		res.addError("VALIDATOR_MODE", "pack.yaml", fmt.Sprintf("spec.validator.mode %q must be image or mirror", info.Mode))
	}
	if !imageRefRe.MatchString(info.Image) {
		res.addError("VALIDATOR_IMAGE", "pack.yaml", fmt.Sprintf("spec.validator.image %q is not a valid image reference", info.Image))
	}
	if info.Variant != "byo" && !strings.HasPrefix(info.Image, "ghcr.io/faberops/faber-sandbox") {
		res.addError("VALIDATOR_IMAGE", "pack.yaml", "FaberOps validator variants must use a ghcr.io/faberops/faber-sandbox image")
	}
	if len(info.Tools) == 0 {
		res.addError("VALIDATOR_TOOLS", "pack.yaml", "spec.validator.tools must list the offline tools in the image")
	}
	if info.Variant == "byo" && len(info.Languages) == 0 {
		res.addError("VALIDATOR_LANGUAGES", "pack.yaml", "the byo validator must list example languages")
	}
	repos := 0
	for _, d := range docs {
		if d.Obj["kind"] != "Repository" {
			res.addError("MANIFEST_KIND", d.File, "validator packs ship Repository examples only")
			continue
		}
		repos++
		spec := asMap(d.Obj["spec"])
		v := asMap(spec["validator"])
		if v == nil {
			res.addError("VALIDATOR_REPOSITORY", d.File, "Repository example must set spec.validator")
			continue
		}
		if m := asString(v["mode"]); m != info.Mode {
			res.addError("VALIDATOR_REPOSITORY", d.File, fmt.Sprintf("spec.validator.mode %q must equal pack mode %q", m, info.Mode))
		}
		if img := asString(v["image"]); img != "" && img != info.Image {
			res.addError("VALIDATOR_REPOSITORY", d.File, fmt.Sprintf("spec.validator.image %q must equal pack image %q", img, info.Image))
		}
		got := anyStringSlice(v["profiles"])
		sort.Strings(got)
		want := append([]string(nil), info.Profiles...)
		sort.Strings(want)
		if strings.Join(got, ",") != strings.Join(want, ",") {
			res.addError("VALIDATOR_REPOSITORY", d.File, fmt.Sprintf("spec.validator.profiles %v must equal pack profiles %v", got, want))
		}
		g := asMap(spec["guardrails"])
		if g["requireValidation"] == false {
			res.addError("VALIDATOR_REPOSITORY", d.File, "Repository examples must keep guardrails.requireValidation enabled")
		}
	}
	if repos == 0 {
		res.addError("VALIDATOR_REPOSITORY", "pack.yaml", "validator packs must ship a Repository example using the validator")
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
	type fileEntry struct {
		name    string
		content string
	}
	files := make([]fileEntry, 0, 4+len(bundle.Evals)+len(bundle.ManifestFiles))
	if packBytes, err := MarshalPack(bundle.Pack); err == nil {
		files = append(files, fileEntry{name: "pack.yaml", content: string(packBytes)})
	}
	if len(bundle.ManifestFiles) > 0 {
		names := make([]string, 0, len(bundle.ManifestFiles))
		for n := range bundle.ManifestFiles {
			names = append(names, n)
		}
		sort.Strings(names)
		for _, n := range names {
			files = append(files, fileEntry{name: n, content: bundle.ManifestFiles[n]})
		}
	} else if bundle.TemplateYAML != "" {
		files = append(files, fileEntry{name: "template.yaml", content: bundle.TemplateYAML})
	}
	if bundle.ReadmeMD != "" {
		files = append(files, fileEntry{name: "README.md", content: bundle.ReadmeMD})
	}
	if len(bundle.Evals) > 0 {
		names := make([]string, 0, len(bundle.Evals))
		for name := range bundle.Evals {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			files = append(files, fileEntry{name: "evals/" + name, content: bundle.Evals[name]})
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

func asString(v any) string {
	s, ok := v.(string)
	if !ok {
		return ""
	}
	return s
}

func asMap(v any) map[string]any {
	m, ok := v.(map[string]any)
	if !ok {
		return nil
	}
	return m
}

func asSlice(v any) []any {
	s, ok := v.([]any)
	if !ok {
		return nil
	}
	return s
}

func anyStringSlice(v any) []string {
	items := asSlice(v)
	out := make([]string, 0, len(items))
	for _, it := range items {
		if s, ok := it.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

func jsonDeepEqual(a, b any) bool {
	ab, err := json.Marshal(a)
	if err != nil {
		return false
	}
	bb, err := json.Marshal(b)
	if err != nil {
		return false
	}
	var av, bv any
	if json.Unmarshal(ab, &av) != nil || json.Unmarshal(bb, &bv) != nil {
		return false
	}
	return reflect.DeepEqual(av, bv)
}
