package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"path"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/bmatcuk/doublestar/v4"
	"go.yaml.in/yaml/v3"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	sigyaml "sigs.k8s.io/yaml"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/catalog"
)

const playbookVerifyRequeueInterval = time.Minute

// verifyPlaybookAgainstCatalog checks pb against the configured CatalogManager
// and updates pb.Status.VerificationState, VerifiedDigest, FixturesPassed,
// LastVerifiedAt, and the Verified condition. When a Playbook declares an OCI
// catalog source that is temporarily unavailable, it returns a requeue interval
// so verification completes once the catalog syncs.
func (r *PlaybookReconciler) verifyPlaybookAgainstCatalog(ctx context.Context, pb *faberv1beta1.Playbook) time.Duration {
	if r.Catalog == nil || pb == nil {
		return 0
	}

	candidates := candidateCatalogPlaybookIDs(pb)
	var (
		bundle     *catalog.PackBundle
		transient  error
		checkedAny bool
	)
	for _, id := range candidates {
		checkedAny = true
		b, err := r.Catalog.GetPack(ctx, id)
		if err == nil && b != nil && b.Pack.Metadata.Category == catalog.CategoryPlaybooks {
			bundle = b
			break
		}
		if err != nil && !isCatalogNotFoundErr(err) {
			transient = err
		}
	}

	if bundle == nil {
		// Preserve VerifiedLocal when a custom local playbook was verified
		// explicitly for this generation, otherwise keep Unverified.
		if pb.Status.VerificationState != faberv1beta1.PlaybookVerificationVerifiedLocal {
			pb.Status.VerificationState = faberv1beta1.PlaybookVerificationUnverified
			pb.Status.FixturesPassed = false
		}
		if transient != nil {
			if r.Logger != nil {
				r.Logger.Warn("playbook catalog verification deferred due to catalog sync error",
					slog.String("playbook", pb.Name),
					slog.String("namespace", pb.Namespace),
					slog.Any("error", transient),
				)
			}
			meta.SetStatusCondition(&pb.Status.Conditions, metav1.Condition{
				Type:               conditionTypeVerified,
				Status:             metav1.ConditionFalse,
				ObservedGeneration: pb.Generation,
				Reason:             "CatalogUnavailable",
				Message:            truncateTo("waiting for catalog source sync: "+transient.Error(), 512),
			})
			return playbookVerifyRequeueInterval
		}
		// If the Playbook declares an OCI catalog source and a remote catalog
		// source has not yet succeeded, requeue once so startup races resolve.
		if checkedAny && pb.Spec.Source != nil && strings.TrimSpace(pb.Spec.Source.OCI) != "" && hasPendingCatalogSource(r.Catalog.Sources()) {
			meta.SetStatusCondition(&pb.Status.Conditions, metav1.Condition{
				Type:               conditionTypeVerified,
				Status:             metav1.ConditionFalse,
				ObservedGeneration: pb.Generation,
				Reason:             "CatalogPending",
				Message:            "waiting for configured OCI catalog source to populate pack",
			})
			return playbookVerifyRequeueInterval
		}
		if pb.Status.VerificationState == faberv1beta1.PlaybookVerificationUnverified {
			meta.SetStatusCondition(&pb.Status.Conditions, metav1.Condition{
				Type:               conditionTypeVerified,
				Status:             metav1.ConditionFalse,
				ObservedGeneration: pb.Generation,
				Reason:             "NoCatalogMatch",
				Message:            "playbook does not match a configured catalog pack; capped at HITL",
			})
		}
		return 0
	}

	catPB, err := parseCatalogPlaybookManifest(bundle, pb.Name, pb.Namespace)
	if err != nil {
		pb.Status.VerificationState = faberv1beta1.PlaybookVerificationUnverified
		pb.Status.FixturesPassed = false
		meta.SetStatusCondition(&pb.Status.Conditions, metav1.Condition{
			Type:               conditionTypeVerified,
			Status:             metav1.ConditionFalse,
			ObservedGeneration: pb.Generation,
			Reason:             "CatalogManifestInvalid",
			Message:            truncateTo("catalog pack manifest invalid: "+err.Error(), 512),
		})
		return 0
	}

	if mismatch := verifyPlaybookMatchesCatalog(pb, catPB, bundle); mismatch != "" {
		pb.Status.VerificationState = faberv1beta1.PlaybookVerificationUnverified
		pb.Status.FixturesPassed = false
		meta.SetStatusCondition(&pb.Status.Conditions, metav1.Condition{
			Type:               conditionTypeVerified,
			Status:             metav1.ConditionFalse,
			ObservedGeneration: pb.Generation,
			Reason:             "CatalogMismatch",
			Message:            truncateTo(mismatch+"; capped at HITL", 512),
		})
		return 0
	}

	nowFn := r.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	nowTS := metav1.NewTime(nowFn().UTC())

	digest := strings.TrimSpace(bundle.FixturesDigest)
	if digest == "" {
		digest = strings.TrimSpace(bundle.Digest)
	}
	pb.Status.VerificationState = faberv1beta1.PlaybookVerificationVerified
	pb.Status.VerifiedDigest = digest
	pb.Status.FixturesPassed = true
	pb.Status.LastVerifiedAt = &nowTS
	meta.SetStatusCondition(&pb.Status.Conditions, metav1.Condition{
		Type:               conditionTypeVerified,
		Status:             metav1.ConditionTrue,
		ObservedGeneration: pb.Generation,
		Reason:             "CatalogVerified",
		Message:            truncateTo(fmt.Sprintf("verified against catalog pack %s (%s)", bundle.Pack.ID(), digest), 512),
	})
	return 0
}

func candidateCatalogPlaybookIDs(pb *faberv1beta1.Playbook) []string {
	var out []string
	add := func(id string) {
		n := catalog.NormalizePackID(id)
		if n != "" && !slices.Contains(out, n) {
			out = append(out, n)
		}
	}
	if pb.Spec.Source != nil {
		if slug := extractPlaybookPackIDFromOCI(pb.Spec.Source.OCI); slug != "" {
			add(slug)
		}
	}
	if name := strings.TrimSpace(pb.Name); name != "" {
		add(string(catalog.CategoryPlaybooks) + "/" + name)
	}
	return out
}

func extractPlaybookPackIDFromOCI(raw string) string {
	ref := strings.TrimSpace(raw)
	if ref == "" {
		return ""
	}
	ref = strings.TrimPrefix(ref, "oci://")
	if idx := strings.Index(ref, "@"); idx >= 0 {
		ref = ref[:idx]
	}
	// Strip trailing :tag without stripping host:port.
	lastSlash := strings.LastIndex(ref, "/")
	if lastColon := strings.LastIndex(ref, ":"); lastColon > lastSlash {
		ref = ref[:lastColon]
	}
	ref = strings.Trim(ref, "/")
	if ref == "" {
		return ""
	}
	parts := strings.Split(ref, "/")
	for i := len(parts) - 2; i >= 0; i-- {
		if parts[i] == string(catalog.CategoryPlaybooks) && i+1 < len(parts) && parts[i+1] != "" {
			return string(catalog.CategoryPlaybooks) + "/" + parts[i+1]
		}
	}
	last := strings.TrimSpace(parts[len(parts)-1])
	if last == "" {
		return ""
	}
	return string(catalog.CategoryPlaybooks) + "/" + last
}

func isCatalogNotFoundErr(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "not found") || strings.Contains(msg, "ambiguous")
}

func hasPendingCatalogSource(sources []catalog.SourceStatus) bool {
	for _, src := range sources {
		if src.Kind == "embedded" {
			continue
		}
		if src.LastSync.IsZero() || strings.TrimSpace(src.LastError) != "" {
			return true
		}
	}
	return false
}

// parseCatalogPlaybookManifest renders a catalog pack bundle with default
// parameters (filling required parameters with benign placeholders when
// omitted) and extracts its Playbook CR document.
func parseCatalogPlaybookManifest(bundle *catalog.PackBundle, name, namespace string) (*faberv1beta1.Playbook, error) {
	if bundle == nil || strings.TrimSpace(bundle.TemplateYAML) == "" {
		return nil, errors.New("empty template YAML")
	}
	templateYAML := bundle.TemplateYAML
	if len(bundle.Pack.Spec.Parameters) > 0 || strings.Contains(templateYAML, "{{") {
		params := make(map[string]string, len(bundle.Pack.Spec.Parameters)+2)
		if strings.TrimSpace(name) != "" {
			params["name"] = strings.TrimSpace(name)
		}
		if strings.TrimSpace(namespace) != "" {
			params["namespace"] = strings.TrimSpace(namespace)
		}
		for _, p := range bundle.Pack.Spec.Parameters {
			if _, ok := params[p.Name]; ok {
				continue
			}
			if strings.TrimSpace(p.Default) != "" {
				params[p.Name] = p.Default
			} else if p.Required {
				params[p.Name] = p.Name
			}
		}
		rendered, err := catalog.RenderPack(bundle, params, "", "")
		if err != nil {
			return nil, fmt.Errorf("render catalog pack: %w", err)
		}
		templateYAML = rendered.YAML
	}
	dec := yaml.NewDecoder(strings.NewReader(templateYAML))
	for {
		var node yaml.Node
		err := dec.Decode(&node)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("decode YAML document: %w", err)
		}
		if node.Kind == 0 || len(node.Content) == 0 {
			continue
		}
		var header struct {
			Kind string `yaml:"kind"`
		}
		if err := node.Decode(&header); err != nil {
			continue
		}
		if strings.TrimSpace(header.Kind) != "Playbook" {
			continue
		}
		rawDoc, err := yaml.Marshal(&node)
		if err != nil {
			return nil, fmt.Errorf("marshal Playbook document: %w", err)
		}
		var pb faberv1beta1.Playbook
		if err := sigyaml.Unmarshal(rawDoc, &pb); err != nil {
			return nil, fmt.Errorf("unmarshal Playbook CR: %w", err)
		}
		return &pb, nil
	}
	return nil, errors.New("no Playbook document found in catalog template")
}

// verifyPlaybookMatchesCatalog returns an empty string when pb satisfies the
// catalog pack's fixtures digest and safety contract (allowing strict narrowing
// of blast radius, ceilings, and read scopes), or a concise mismatch reason.
func verifyPlaybookMatchesCatalog(pb, catPB *faberv1beta1.Playbook, bundle *catalog.PackBundle) string {
	wantDigest := strings.TrimSpace(bundle.FixturesDigest)
	if wantDigest == "" {
		wantDigest = strings.TrimSpace(catPB.Spec.FixturesDigest)
	}
	gotDigest := strings.TrimSpace(pb.Spec.FixturesDigest)
	if wantDigest == "" {
		return "catalog pack has no fixturesDigest"
	}
	if gotDigest == "" {
		return "playbook spec.fixturesDigest is missing"
	}
	if !strings.EqualFold(gotDigest, wantDigest) {
		return fmt.Sprintf("spec.fixturesDigest %q does not match catalog %q", gotDigest, wantDigest)
	}

	if normalizePlaybookText(pb.Spec.Prompt) != normalizePlaybookText(catPB.Spec.Prompt) {
		return "spec.prompt differs from verified catalog pack"
	}
	if !equalJSONExtension(pb.Spec.OutputSchema, catPB.Spec.OutputSchema) {
		return "spec.outputSchema differs from verified catalog pack"
	}
	if !equalPlaybookRoutes(pb.Spec.Routes, catPB.Spec.Routes) {
		return "spec.routes differs from verified catalog pack"
	}
	if reason := verifyPlaybookActionsWithinCatalog(pb.Spec.Actions, catPB.Spec.Actions); reason != "" {
		return reason
	}
	if reason := verifyPlaybookReadScopesWithinCatalog(pb.Spec.Requires, catPB.Spec.Requires); reason != "" {
		return reason
	}
	return ""
}

func normalizePlaybookText(s string) string {
	return strings.TrimSpace(strings.ReplaceAll(s, "\r\n", "\n"))
}

func equalJSONExtension(a, b *apiextensionsv1.JSON) bool {
	var rawA, rawB []byte
	if a != nil {
		rawA = bytes.TrimSpace(a.Raw)
	}
	if b != nil {
		rawB = bytes.TrimSpace(b.Raw)
	}
	if len(rawA) == 0 && len(rawB) == 0 {
		return true
	}
	if len(rawA) == 0 || len(rawB) == 0 {
		return false
	}
	var objA, objB any
	if err := json.Unmarshal(rawA, &objA); err != nil {
		return bytes.Equal(rawA, rawB)
	}
	if err := json.Unmarshal(rawB, &objB); err != nil {
		return bytes.Equal(rawA, rawB)
	}
	return reflect.DeepEqual(objA, objB)
}

func equalPlaybookRoutes(got, want []faberv1beta1.PlaybookRoute) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if strings.TrimSpace(got[i].Name) != strings.TrimSpace(want[i].Name) ||
			strings.TrimSpace(got[i].When) != strings.TrimSpace(want[i].When) ||
			strings.TrimSpace(got[i].Action) != strings.TrimSpace(want[i].Action) {
			return false
		}
	}
	return true
}

func verifyPlaybookActionsWithinCatalog(got, want []faberv1beta1.PlaybookAction) string {
	wantByName := make(map[string]faberv1beta1.PlaybookAction, len(want))
	for _, act := range want {
		wantByName[strings.TrimSpace(act.Name)] = act
	}
	for _, act := range got {
		name := strings.TrimSpace(act.Name)
		catAct, ok := wantByName[name]
		if !ok {
			return fmt.Sprintf("action %q is not declared in catalog pack", name)
		}
		if act.Kind != catAct.Kind {
			return fmt.Sprintf("action %q kind %q differs from catalog %q", name, act.Kind, catAct.Kind)
		}
		if act.Ceiling.Rank() > catAct.Ceiling.Rank() {
			return fmt.Sprintf("action %q ceiling %s exceeds catalog ceiling %s", name, act.Ceiling, catAct.Ceiling)
		}
		for _, op := range act.K8sOperations {
			if !slices.Contains(catAct.K8sOperations, op) {
				return fmt.Sprintf("action %q k8sOperation %q is not permitted by catalog pack", name, op)
			}
		}
		if catAct.Rollback != nil && act.Rollback == nil {
			return fmt.Sprintf("action %q removes catalog rollback contract", name)
		}
		if catAct.MaxRiskScoreForApprove != nil {
			if act.MaxRiskScoreForApprove == nil || *act.MaxRiskScoreForApprove > *catAct.MaxRiskScoreForApprove {
				return fmt.Sprintf("action %q widens maxRiskScoreForApprove beyond catalog limit", name)
			}
		}
		if reason := verifyBlastRadiusWithinCatalog(name, act.BlastRadius, catAct.BlastRadius); reason != "" {
			return reason
		}
	}
	return ""
}

func verifyBlastRadiusWithinCatalog(actionName string, got, want *faberv1beta1.BlastRadius) string {
	if want == nil {
		return ""
	}
	if got == nil {
		return fmt.Sprintf("action %q omits catalog blastRadius contract", actionName)
	}
	if want.MaxFiles > 0 && (got.MaxFiles <= 0 || got.MaxFiles > want.MaxFiles) {
		return fmt.Sprintf("action %q blastRadius.maxFiles %d exceeds catalog limit %d", actionName, got.MaxFiles, want.MaxFiles)
	}
	if want.MaxLines > 0 && (got.MaxLines <= 0 || got.MaxLines > want.MaxLines) {
		return fmt.Sprintf("action %q blastRadius.maxLines %d exceeds catalog limit %d", actionName, got.MaxLines, want.MaxLines)
	}
	if len(want.Kinds) > 0 {
		if len(got.Kinds) == 0 {
			return fmt.Sprintf("action %q widens blastRadius.kinds beyond catalog", actionName)
		}
		for _, k := range got.Kinds {
			if !containsFold(want.Kinds, k) {
				return fmt.Sprintf("action %q blastRadius kind %q is not in catalog", actionName, k)
			}
		}
	}
	if len(want.Paths) > 0 {
		if len(got.Paths) == 0 {
			return fmt.Sprintf("action %q widens blastRadius.paths beyond catalog", actionName)
		}
		for _, p := range got.Paths {
			if !isPathPatternWithinAny(p, want.Paths) {
				return fmt.Sprintf("action %q blastRadius path %q is not covered by catalog paths", actionName, p)
			}
		}
	}
	return ""
}

func isPathPatternWithinAny(sub string, allowed []string) bool {
	s := normalizeGlobPath(sub)
	if s == "" {
		return false
	}
	for _, raw := range allowed {
		a := normalizeGlobPath(raw)
		if a == "" {
			continue
		}
		if s == a {
			return true
		}
		// Exact prefix narrowing for recursive directory globs, e.g.:
		// "kubernetes/apps/**" is strictly within "kubernetes/**".
		if strings.HasSuffix(a, "/**") {
			prefix := strings.TrimSuffix(a, "**")
			if strings.HasPrefix(s, prefix) {
				return true
			}
		}
		// Concrete path (no glob metacharacters) matched by catalog glob.
		if !strings.ContainsAny(s, "*?[") {
			if matched, err := doublestar.Match(a, s); err == nil && matched {
				return true
			}
		}
	}
	return false
}

func normalizeGlobPath(raw string) string {
	p := strings.TrimSpace(strings.ReplaceAll(raw, "\\", "/"))
	p = strings.TrimPrefix(p, "./")
	if p == "" {
		return ""
	}
	// Preserve trailing "/**" while cleaning interior segments.
	if strings.HasSuffix(p, "/**") {
		base := strings.TrimSuffix(p, "/**")
		cleaned := strings.TrimPrefix(path.Clean(base), "./")
		if cleaned == "." || cleaned == "" {
			return "**"
		}
		return cleaned + "/**"
	}
	return strings.TrimPrefix(path.Clean(p), "./")
}

func verifyPlaybookReadScopesWithinCatalog(got, want *faberv1beta1.PlaybookRequirements) string {
	if got == nil || len(got.K8sReadScopes) == 0 {
		return ""
	}
	if want == nil || len(want.K8sReadScopes) == 0 {
		return "spec.requires.k8sReadScopes widens beyond catalog pack"
	}
	for _, sc := range got.K8sReadScopes {
		for _, grp := range sc.APIGroups {
			for _, res := range sc.Resources {
				for _, verb := range sc.Verbs {
					if !k8sReadTupleAllowed(grp, res, verb, want.K8sReadScopes) {
						return fmt.Sprintf("spec.requires.k8sReadScopes tuple (%q, %q, %q) is not in catalog pack", grp, res, verb)
					}
				}
			}
		}
	}
	return ""
}

func k8sReadTupleAllowed(group, resource, verb string, allowed []faberv1beta1.K8sReadScope) bool {
	g := strings.TrimSpace(group)
	r := strings.ToLower(strings.TrimSpace(resource))
	v := strings.ToLower(strings.TrimSpace(verb))
	for _, sc := range allowed {
		if containsExactTrimmed(sc.APIGroups, g) &&
			containsFold(sc.Resources, r) &&
			containsFold(sc.Verbs, v) {
			return true
		}
	}
	return false
}

func containsExactTrimmed(list []string, needle string) bool {
	for _, item := range list {
		if strings.TrimSpace(item) == needle {
			return true
		}
	}
	return false
}

func containsFold(list []string, needle string) bool {
	n := strings.TrimSpace(needle)
	for _, item := range list {
		if strings.EqualFold(strings.TrimSpace(item), n) {
			return true
		}
	}
	return false
}
