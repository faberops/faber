package ui

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	"github.com/faberops/faber/internal/catalog"
)

const maxCatalogRenderBodyBytes = 1 << 20

// CatalogListResponse is returned by GET /api/v1/catalog.
type CatalogListResponse struct {
	Items       []catalog.IndexEntry   `json:"items"`
	Count       int                    `json:"count"`
	Categories  map[string]int         `json:"categories,omitempty"`
	Sources     []catalog.SourceStatus `json:"sources"`
	SyncWarning string                 `json:"syncWarning,omitempty"`
}

// CatalogPackDetailResponse is returned by GET /api/v1/catalog/{category}/{name}.
type CatalogPackDetailResponse struct {
	ID               string                    `json:"id"`
	Name             string                    `json:"name"`
	Category         catalog.Category          `json:"category"`
	Version          string                    `json:"version"`
	Title            string                    `json:"title"`
	Description      string                    `json:"description"`
	Tags             []string                  `json:"tags,omitempty"`
	Maintainers      []string                  `json:"maintainers,omitempty"`
	MinFaberVersion  string                    `json:"minFaberVersion,omitempty"`
	Tier             catalog.Tier              `json:"tier"`
	DefaultTrustMode string                    `json:"defaultTrustMode,omitempty"`
	DependsOn        *catalog.PackDependencies `json:"dependsOn,omitempty"`
	Safety           *catalog.SafetyContract   `json:"safety,omitempty"`
	Evals            []catalog.EvalRef         `json:"evals,omitempty"`
	FixturesDigest   string                    `json:"fixturesDigest,omitempty"`
	Connector        *catalog.ConnectorInfo    `json:"connector,omitempty"`
	Signature        *catalog.SignatureInfo    `json:"signature,omitempty"`
	Validator        *catalog.ValidatorInfo    `json:"validator,omitempty"`
	Parameters       []catalog.PackParameter   `json:"parameters"`
	RequiredRBAC     catalog.PackRequiredRBAC  `json:"requiredRBAC"`
	RequiredSecrets  []string                  `json:"requiredSecrets"`
	RBACDelta        catalog.RBACDelta         `json:"rbacDelta"`
	TemplateYAML     string                    `json:"templateYaml"`
	ReadmeMD         string                    `json:"readmeMd,omitempty"`
	Source           string                    `json:"source,omitempty"`
	SourceRef        string                    `json:"sourceRef,omitempty"`
	Digest           string                    `json:"digest,omitempty"`
}

// CatalogRenderRequest is the JSON payload accepted by POST /api/v1/catalog/render.
type CatalogRenderRequest struct {
	Category  string            `json:"category,omitempty"`
	Name      string            `json:"name,omitempty"`
	ID        string            `json:"id,omitempty"`
	Source    string            `json:"source,omitempty"`
	Namespace string            `json:"namespace,omitempty"`
	Params    map[string]string `json:"params,omitempty"`
}

// CatalogRenderResponse is returned by POST /api/v1/catalog/render.
type CatalogRenderResponse struct {
	PackID           string            `json:"packId"`
	Name             string            `json:"name"`
	Category         catalog.Category  `json:"category"`
	Version          string            `json:"version"`
	Title            string            `json:"title"`
	Description      string            `json:"description"`
	Tier             catalog.Tier      `json:"tier"`
	DefaultTrustMode string            `json:"defaultTrustMode,omitempty"`
	Source           string            `json:"source,omitempty"`
	SourceRef        string            `json:"sourceRef"`
	Digest           string            `json:"digest"`
	PinnedRef        string            `json:"pinnedRef"`
	YAML             string            `json:"yaml"`
	Params           map[string]string `json:"params,omitempty"`
	RBACDelta        catalog.RBACDelta `json:"rbacDelta"`
	RequiredSecrets  []string          `json:"requiredSecrets"`
}

func (s *Server) handleListCatalog(w http.ResponseWriter, r *http.Request) {
	if _, code, msg := s.authorizeAndResolveListNamespaces(r.Context(), "maintenancepolicies", ""); code != 0 {
		s.writeJSON(w, code, map[string]string{"error": msg})
		return
	}
	if s.catalogManager == nil {
		s.writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "catalog manager is not configured"})
		return
	}

	q := r.URL.Query()
	rawCat := strings.TrimSpace(q.Get("category"))
	var cat catalog.Category
	if rawCat != "" {
		cat = catalog.Category(strings.ToLower(rawCat))
		if !catalog.IsValidCategory(cat) {
			s.writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid category: expected playbooks, connectors, signatures, or validators"})
			return
		}
	}

	rawTier := strings.TrimSpace(q.Get("tier"))
	var tier catalog.Tier
	if rawTier != "" {
		tier = catalog.Tier(strings.ToLower(rawTier))
		if !catalog.IsValidTier(tier) {
			s.writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid tier: expected verified, community, or experimental"})
			return
		}
	}

	var syncWarning string
	if rawRefresh := strings.TrimSpace(q.Get("refresh")); rawRefresh != "" {
		refresh, err := strconv.ParseBool(rawRefresh)
		if err != nil {
			s.writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid refresh query parameter"})
			return
		}
		if refresh {
			if err := s.catalogManager.Sync(r.Context()); err != nil {
				s.logger.Warn("catalog sync returned partial errors", slog.Any("error", err))
				syncWarning = err.Error()
			}
		}
	}

	items, err := s.catalogManager.Search(r.Context(), catalog.SearchFilter{
		Query:    strings.TrimSpace(q.Get("q")),
		Category: cat,
		Tag:      strings.TrimSpace(q.Get("tag")),
		Tier:     tier,
		Source:   strings.TrimSpace(q.Get("source")),
	})
	if err != nil {
		s.logger.Error("catalog search failed", slog.Any("error", err))
		s.writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	if items == nil {
		items = make([]catalog.IndexEntry, 0)
	}
	sources := s.catalogManager.Sources()
	if sources == nil {
		sources = make([]catalog.SourceStatus, 0)
	}

	categories := map[string]int{
		string(catalog.CategoryPlaybooks):  0,
		string(catalog.CategoryConnectors): 0,
		string(catalog.CategorySignatures): 0,
		string(catalog.CategoryValidators): 0,
	}
	for _, it := range items {
		categories[string(it.Category)]++
	}

	s.writeJSON(w, http.StatusOK, CatalogListResponse{
		Items:       items,
		Count:       len(items),
		Categories:  categories,
		Sources:     sources,
		SyncWarning: syncWarning,
	})
}

func (s *Server) handleGetCatalogPack(w http.ResponseWriter, r *http.Request) {
	if _, code, msg := s.authorizeAndResolveListNamespaces(r.Context(), "maintenancepolicies", ""); code != 0 {
		s.writeJSON(w, code, map[string]string{"error": msg})
		return
	}
	if s.catalogManager == nil {
		s.writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "catalog manager is not configured"})
		return
	}

	cat := catalog.Category(strings.ToLower(strings.TrimSpace(r.PathValue("category"))))
	name := strings.TrimSpace(r.PathValue("name"))
	if !catalog.IsValidCategory(cat) || name == "" {
		s.writeJSON(w, http.StatusBadRequest, map[string]string{"error": "valid category (playbooks, connectors, signatures, validators) and pack name are required"})
		return
	}

	packID := string(cat) + "/" + name
	bundle, err := s.catalogManager.GetPack(r.Context(), packID)
	if err != nil {
		s.writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		return
	}

	if sourceFilter := strings.TrimSpace(r.URL.Query().Get("source")); sourceFilter != "" && !matchesCatalogSource(bundle, sourceFilter) {
		s.writeJSON(w, http.StatusNotFound, map[string]string{"error": "catalog pack not found in requested source"})
		return
	}

	s.writeJSON(w, http.StatusOK, buildCatalogPackDetailResponse(bundle))
}

func (s *Server) handleRenderCatalogPack(w http.ResponseWriter, r *http.Request) {
	if s.catalogManager == nil {
		s.writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "catalog manager is not configured"})
		return
	}

	var req CatalogRenderRequest
	dec := json.NewDecoder(io.LimitReader(r.Body, maxCatalogRenderBodyBytes))
	if err := dec.Decode(&req); err != nil {
		s.writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON request body"})
		return
	}

	ns := strings.TrimSpace(req.Namespace)
	if _, code, msg := s.authorizeAndResolveListNamespaces(r.Context(), "maintenancepolicies", ns); code != 0 {
		s.writeJSON(w, code, map[string]string{"error": msg})
		return
	}

	catStr := strings.ToLower(strings.TrimSpace(req.Category))
	name := strings.TrimSpace(req.Name)
	if catStr == "" && name == "" && strings.TrimSpace(req.ID) != "" {
		norm := catalog.NormalizePackID(req.ID)
		if before, after, ok := strings.Cut(norm, "/"); ok {
			catStr = strings.ToLower(strings.TrimSpace(before))
			name = strings.TrimSpace(after)
		}
	}

	cat := catalog.Category(catStr)
	if !catalog.IsValidCategory(cat) || name == "" {
		s.writeJSON(w, http.StatusBadRequest, map[string]string{"error": "valid category (playbooks, connectors, signatures, validators) and name are required"})
		return
	}

	packID := string(cat) + "/" + name
	bundle, err := s.catalogManager.GetPack(r.Context(), packID)
	if err != nil {
		s.writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		return
	}

	if sourceFilter := strings.TrimSpace(req.Source); sourceFilter != "" && !matchesCatalogSource(bundle, sourceFilter) {
		s.writeJSON(w, http.StatusNotFound, map[string]string{"error": "catalog pack not found in requested configured source"})
		return
	}

	params := make(map[string]string, len(req.Params)+1)
	for k, v := range req.Params {
		params[k] = v
	}
	if ns != "" && strings.TrimSpace(params["namespace"]) == "" && hasCatalogPackParameter(bundle.Pack, "namespace") {
		params["namespace"] = ns
	}

	rendered, err := catalog.RenderPack(bundle, params, bundle.SourceRef, bundle.Digest)
	if err != nil {
		s.writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}

	secrets := bundle.Pack.Spec.RequiredSecrets
	if secrets == nil {
		secrets = make([]string, 0)
	}

	s.writeJSON(w, http.StatusOK, CatalogRenderResponse{
		PackID:           rendered.PackID,
		Name:             bundle.Pack.Metadata.Name,
		Category:         bundle.Pack.Metadata.Category,
		Version:          rendered.Version,
		Title:            bundle.Pack.Metadata.Title,
		Description:      bundle.Pack.Metadata.Description,
		Tier:             bundle.Pack.Spec.Tier,
		DefaultTrustMode: bundle.Pack.DefaultTrustMode(),
		Source:           bundle.Source,
		SourceRef:        rendered.SourceRef,
		Digest:           rendered.Digest,
		PinnedRef:        rendered.PinnedRef,
		YAML:             rendered.YAML,
		Params:           rendered.Params,
		RBACDelta:        rendered.RBACDelta,
		RequiredSecrets:  secrets,
	})
}

func buildCatalogPackDetailResponse(bundle *catalog.PackBundle) CatalogPackDetailResponse {
	params := bundle.Pack.Spec.Parameters
	if params == nil {
		params = make([]catalog.PackParameter, 0)
	}
	secrets := bundle.Pack.Spec.RequiredSecrets
	if secrets == nil {
		secrets = make([]string, 0)
	}
	rbacDelta := previewCatalogRBACDelta(bundle)
	return CatalogPackDetailResponse{
		ID:               bundle.Pack.ID(),
		Name:             bundle.Pack.Metadata.Name,
		Category:         bundle.Pack.Metadata.Category,
		Version:          bundle.Pack.Metadata.Version,
		Title:            bundle.Pack.Metadata.Title,
		Description:      bundle.Pack.Metadata.Description,
		Tags:             bundle.Pack.Metadata.Tags,
		Maintainers:      bundle.Pack.Metadata.Maintainers,
		MinFaberVersion:  bundle.Pack.Spec.MinFaberVersion,
		Tier:             bundle.Pack.Spec.Tier,
		DefaultTrustMode: bundle.Pack.DefaultTrustMode(),
		DependsOn:        bundle.Pack.Spec.DependsOn,
		Safety:           bundle.Pack.Spec.Safety,
		Evals:            bundle.Pack.Spec.Evals,
		FixturesDigest:   bundle.FixturesDigest,
		Connector:        bundle.Pack.Spec.Connector,
		Signature:        bundle.Pack.Spec.Signature,
		Validator:        bundle.Pack.Spec.Validator,
		Parameters:       params,
		RequiredRBAC:     bundle.Pack.EffectiveRequiredRBAC(),
		RequiredSecrets:  secrets,
		RBACDelta:        rbacDelta,
		TemplateYAML:     bundle.TemplateYAML,
		ReadmeMD:         bundle.ReadmeMD,
		Source:           bundle.Source,
		SourceRef:        bundle.SourceRef,
		Digest:           bundle.Digest,
	}
}

func previewCatalogRBACDelta(bundle *catalog.PackBundle) catalog.RBACDelta {
	sampleParams := make(map[string]string, len(bundle.Pack.Spec.Parameters))
	for _, p := range bundle.Pack.Spec.Parameters {
		switch {
		case p.Default != "":
			sampleParams[p.Name] = p.Default
		case len(p.Enum) > 0:
			sampleParams[p.Name] = p.Enum[0]
		case p.Required:
			sampleParams[p.Name] = "example-" + p.Name
		}
	}
	if rendered, err := catalog.RenderPack(bundle, sampleParams, bundle.SourceRef, bundle.Digest); err == nil {
		return rendered.RBACDelta
	}
	eff := bundle.Pack.EffectiveRequiredRBAC()
	return catalog.RBACDelta{
		Read:  eff.Read,
		Write: eff.Write,
	}
}

func hasCatalogPackParameter(pack catalog.CatalogPack, name string) bool {
	for _, p := range pack.Spec.Parameters {
		if p.Name == name {
			return true
		}
	}
	return false
}

func matchesCatalogSource(bundle *catalog.PackBundle, filter string) bool {
	f := strings.ToLower(strings.TrimSpace(filter))
	if f == "" {
		return true
	}
	src := strings.ToLower(strings.TrimSpace(bundle.Source))
	ref := strings.ToLower(strings.TrimSpace(bundle.SourceRef))
	return src == f || strings.Contains(src, f) || ref == f || strings.Contains(ref, f)
}
