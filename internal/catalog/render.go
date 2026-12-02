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
	"slices"
	"sort"
	"strconv"
	"strings"
	"text/template"

	"go.yaml.in/yaml/v3"
)

// RBACDelta summarizes the exact read and write Kubernetes RBAC rules required by a rendered pack.
type RBACDelta struct {
	Read           []RBACRule `json:"read,omitempty"`
	Write          []RBACRule `json:"write,omitempty"`
	HelmRBACValues string     `json:"helmRbacValues,omitempty"`
}

// IsEmpty reports whether the pack requires zero additional read or write RBAC rules.
func (d RBACDelta) IsEmpty() bool {
	return len(d.Read) == 0 && len(d.Write) == 0
}

// RenderResult holds the rendered GitOps YAML, provenance details, and RBAC delta for a pack.
type RenderResult struct {
	PackID    string            `json:"packId"`
	Version   string            `json:"version"`
	SourceRef string            `json:"sourceRef"`
	Digest    string            `json:"digest"`
	PinnedRef string            `json:"pinnedRef"`
	YAML      string            `json:"yaml"`
	Params    map[string]string `json:"params,omitempty"`
	RBACDelta RBACDelta         `json:"rbacDelta"`
}

// PinnedProvenance holds parsed metadata from a rendered file's # faber-catalog header and annotations.
type PinnedProvenance struct {
	RawRef   string            `json:"rawRef"`
	Scheme   string            `json:"scheme"`
	RepoRef  string            `json:"repoRef"`
	Category Category          `json:"category"`
	PackName string            `json:"packName"`
	PackID   string            `json:"packId"`
	Version  string            `json:"version"`
	Digest   string            `json:"digest"`
	Params   map[string]string `json:"params,omitempty"`
}

// PackSource resolves the latest PackBundle for a canonical "<category>/<name>" pack ID.
type PackSource interface {
	GetPack(ctx context.Context, packID string) (*PackBundle, error)
}

// DiffEntry reports the comparison between an installed YAML file and the upstream catalog source.
type DiffEntry struct {
	FilePath         string    `json:"filePath"`
	RelPath          string    `json:"relPath"`
	PackID           string    `json:"packId"`
	InstalledVersion string    `json:"installedVersion"`
	InstalledDigest  string    `json:"installedDigest"`
	AvailableVersion string    `json:"availableVersion"`
	AvailableDigest  string    `json:"availableDigest"`
	UpgradeAvailable bool      `json:"upgradeAvailable"`
	Upgraded         bool      `json:"upgraded,omitempty"`
	UnifiedDiff      string    `json:"unifiedDiff,omitempty"`
	NewYAML          string    `json:"-"`
	RBACDelta        RBACDelta `json:"rbacDelta,omitempty"`
	Error            string    `json:"error,omitempty"`
}

// UpgradeOptions controls UpgradeInstalledDir behavior.
type UpgradeOptions struct {
	DryRun bool
}

// RenderPack substitutes {{ .param }} placeholders safely, stamps the
// "# faber-catalog: oci://<ref>@sha256:<digest>" header and
// "faberops.dev/catalog-source" annotation on every Kubernetes document, and
// returns the rendered YAML together with its exact RBACDelta.
func RenderPack(bundle *PackBundle, params map[string]string, sourceRef, digest string) (*RenderResult, error) {
	if bundle == nil {
		return nil, errors.New("catalog: cannot render nil pack bundle")
	}

	resolvedParams, err := resolveRenderParams(bundle.Pack, params)
	if err != nil {
		return nil, err
	}

	renderedBody := bundle.TemplateYAML
	if len(bundle.Pack.Spec.Parameters) > 0 {
		renderedBody, err = executeTemplate(bundle.TemplateYAML, resolvedParams)
		if err != nil {
			return nil, fmt.Errorf("catalog: render %s: %w", bundle.Pack.ID(), err)
		}
	}

	effectiveDigest := normalizeDigest(digest)
	if effectiveDigest == "" {
		effectiveDigest = normalizeDigest(bundle.Digest)
	}
	if effectiveDigest == "" {
		effectiveDigest = ComputePackDigest(bundle)
	}

	effectiveRef := strings.TrimSpace(sourceRef)
	if effectiveRef == "" {
		effectiveRef = strings.TrimSpace(bundle.SourceRef)
	}
	if effectiveRef == "" {
		effectiveRef = fmt.Sprintf("oci://ghcr.io/faberops/catalog/%s:%s", bundle.Pack.ID(), bundle.Pack.Metadata.Version)
	}
	pinnedRef := formatPinnedRef(effectiveRef, effectiveDigest)

	annotatedYAML, err := stampCatalogAnnotations(renderedBody, pinnedRef, bundle.Pack.ID(), bundle.Pack.Metadata.Version)
	if err != nil {
		return nil, fmt.Errorf("catalog: stamp annotations on %s: %w", bundle.Pack.ID(), err)
	}

	var out strings.Builder
	out.WriteString(CatalogHeaderPrefix)
	out.WriteString(pinnedRef)
	out.WriteByte('\n')
	if len(resolvedParams) > 0 {
		encodedParams, mErr := json.Marshal(resolvedParams)
		if mErr != nil {
			return nil, fmt.Errorf("catalog: encode render params: %w", mErr)
		}
		out.WriteString(CatalogParamsHeaderPrefix)
		out.Write(encodedParams)
		out.WriteByte('\n')
	}
	out.WriteString(annotatedYAML)

	rbacDelta := buildRBACDelta(bundle.Pack.EffectiveRequiredRBAC())

	return &RenderResult{
		PackID:    bundle.Pack.ID(),
		Version:   bundle.Pack.Metadata.Version,
		SourceRef: effectiveRef,
		Digest:    effectiveDigest,
		PinnedRef: pinnedRef,
		YAML:      out.String(),
		Params:    resolvedParams,
		RBACDelta: rbacDelta,
	}, nil
}

func resolveRenderParams(pack CatalogPack, provided map[string]string) (map[string]string, error) {
	declared := make(map[string]PackParameter, len(pack.Spec.Parameters))
	declaredNames := make([]string, 0, len(pack.Spec.Parameters))
	for _, p := range pack.Spec.Parameters {
		declared[p.Name] = p
		declaredNames = append(declaredNames, p.Name)
	}
	sort.Strings(declaredNames)

	// Reject unknown parameters so callers catch typos early.
	for k := range provided {
		if _, ok := declared[k]; !ok {
			return nil, fmt.Errorf("catalog: unknown parameter %q for pack %s (valid parameters: %s)",
				k, pack.ID(), strings.Join(declaredNames, ", "))
		}
	}

	resolved := make(map[string]string, len(pack.Spec.Parameters))
	var missing []string
	for _, p := range pack.Spec.Parameters {
		val := strings.TrimSpace(provided[p.Name])
		if val == "" {
			val = p.Default
		}
		if val == "" {
			if p.Required {
				missing = append(missing, p.Name)
			}
			continue
		}
		if strings.ContainsAny(val, "\n\r\x00") {
			return nil, fmt.Errorf("catalog: parameter %q for pack %s must not contain newline or NUL characters", p.Name, pack.ID())
		}
		if len(p.Enum) > 0 && !slices.Contains(p.Enum, val) {
			return nil, fmt.Errorf("catalog: invalid value %q for parameter %q in pack %s (allowed: %s)",
				val, p.Name, pack.ID(), strings.Join(p.Enum, ", "))
		}
		resolved[p.Name] = val
	}
	if len(missing) > 0 {
		sort.Strings(missing)
		return nil, fmt.Errorf("catalog: missing required parameter(s) for pack %s: %s",
			pack.ID(), strings.Join(missing, ", "))
	}
	return resolved, nil
}

func executeTemplate(tmplText string, params map[string]string) (string, error) {
	tmpl, err := template.New("pack").Funcs(template.FuncMap{}).Option("missingkey=error").Parse(tmplText)
	if err != nil {
		return "", fmt.Errorf("parse template: %w", err)
	}
	var buf bytes.Buffer
	if err := tmpl.Execute(&buf, params); err != nil {
		return "", fmt.Errorf("execute template: %w", err)
	}
	return buf.String(), nil
}

func normalizeDigest(digest string) string {
	d := strings.TrimSpace(digest)
	if d == "" {
		return ""
	}
	if strings.HasPrefix(d, "sha256:") {
		return d
	}
	return "sha256:" + d
}

func formatPinnedRef(sourceRef, digest string) string {
	ref := strings.TrimSpace(sourceRef)
	if !strings.Contains(ref, "://") {
		ref = "oci://" + ref
	}
	if idx := strings.Index(ref, "@sha256:"); idx >= 0 {
		ref = ref[:idx]
	}
	if digest != "" {
		return ref + "@" + normalizeDigest(digest)
	}
	return ref
}

func stampCatalogAnnotations(rawYAML, pinnedRef, packID, version string) (string, error) {
	dec := yaml.NewDecoder(strings.NewReader(rawYAML))
	var docs []*yaml.Node
	for {
		var doc yaml.Node
		err := dec.Decode(&doc)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return "", fmt.Errorf("decode rendered YAML: %w", err)
		}
		if doc.Kind == 0 || len(doc.Content) == 0 {
			continue
		}
		root := doc.Content[0]
		if root.Kind == yaml.MappingNode {
			meta := ensureMappingKey(root, "metadata")
			ann := ensureMappingKey(meta, "annotations")
			setMappingScalar(ann, CatalogSourceAnnotation, pinnedRef)
			setMappingScalar(ann, CatalogPackAnnotation, packID)
			if version != "" {
				setMappingScalar(ann, CatalogVersionAnnotation, version)
			}
		}
		docs = append(docs, &doc)
	}
	if len(docs) == 0 {
		return "", errors.New("rendered YAML contains zero documents")
	}

	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	for _, doc := range docs {
		if err := enc.Encode(doc); err != nil {
			return "", errors.Join(fmt.Errorf("encode annotated YAML: %w", err), enc.Close())
		}
	}
	if err := enc.Close(); err != nil {
		return "", fmt.Errorf("close YAML encoder: %w", err)
	}
	return buf.String(), nil
}

func ensureMappingKey(parent *yaml.Node, key string) *yaml.Node {
	for i := 0; i+1 < len(parent.Content); i += 2 {
		if parent.Content[i].Value == key {
			if parent.Content[i+1].Kind != yaml.MappingNode {
				parent.Content[i+1] = &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
			}
			return parent.Content[i+1]
		}
	}
	keyNode := &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key}
	valNode := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	parent.Content = append(parent.Content, keyNode, valNode)
	return valNode
}

func setMappingScalar(parent *yaml.Node, key, value string) {
	for i := 0; i+1 < len(parent.Content); i += 2 {
		if parent.Content[i].Value == key {
			parent.Content[i+1] = &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: value}
			return
		}
	}
	parent.Content = append(parent.Content,
		&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key},
		&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: value},
	)
}

// BuildRBACDelta deduplicates required read and write RBAC rules and renders
// a ready-to-paste Helm values RBAC snippet.
func BuildRBACDelta(req PackRequiredRBAC) RBACDelta {
	return buildRBACDelta(req)
}

func buildRBACDelta(req PackRequiredRBAC) RBACDelta {
	read := dedupeRBACRules(req.Read)
	write := dedupeRBACRules(req.Write)
	return RBACDelta{
		Read:           read,
		Write:          write,
		HelmRBACValues: renderHelmRBACDelta(read, write),
	}
}

func dedupeRBACRules(rules []RBACRule) []RBACRule {
	if len(rules) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(rules))
	out := make([]RBACRule, 0, len(rules))
	for _, r := range rules {
		cp := RBACRule{
			APIGroups: slices.Clone(r.APIGroups),
			Resources: slices.Clone(r.Resources),
			Verbs:     slices.Clone(r.Verbs),
		}
		if len(cp.APIGroups) == 0 {
			cp.APIGroups = []string{""}
		}
		keyBytes, err := json.Marshal(cp)
		if err != nil {
			out = append(out, cp)
			continue
		}
		key := string(keyBytes)
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, cp)
	}
	return out
}

func renderHelmRBACDelta(read, write []RBACRule) string {
	if len(read) == 0 && len(write) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("rbac:\n")
	if len(read) > 0 {
		b.WriteString("  extraClusterRules:\n")
		writeHelmRBACList(&b, read)
	}
	if len(write) > 0 {
		b.WriteString("  writeRules:\n")
		writeHelmRBACList(&b, write)
	}
	return b.String()
}

func writeHelmRBACList(b *strings.Builder, rules []RBACRule) {
	for _, r := range rules {
		groups := r.APIGroups
		if len(groups) == 0 {
			groups = []string{""}
		}
		b.WriteString("    - apiGroups: [")
		for i, g := range groups {
			if i > 0 {
				b.WriteString(", ")
			}
			b.WriteString(strconv.Quote(g))
		}
		b.WriteString("]\n")

		b.WriteString("      resources: [")
		for i, res := range r.Resources {
			if i > 0 {
				b.WriteString(", ")
			}
			b.WriteString(strconv.Quote(res))
		}
		b.WriteString("]\n")

		b.WriteString("      verbs: [")
		for i, v := range r.Verbs {
			if i > 0 {
				b.WriteString(", ")
			}
			b.WriteString(strconv.Quote(v))
		}
		b.WriteString("]\n")
	}
}

// ParseProvenance extracts catalog provenance metadata from a rendered YAML file's
// "# faber-catalog:" header and/or "faberops.dev/catalog-source" annotation.
func ParseProvenance(rawYAML string) (*PinnedProvenance, error) {
	var (
		headerRef  string
		paramsJSON string
	)
	for _, line := range strings.Split(rawYAML, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, CatalogHeaderPrefix) && headerRef == "" {
			headerRef = strings.TrimSpace(strings.TrimPrefix(trimmed, CatalogHeaderPrefix))
			continue
		}
		if strings.HasPrefix(trimmed, CatalogParamsHeaderPrefix) && paramsJSON == "" {
			paramsJSON = strings.TrimSpace(strings.TrimPrefix(trimmed, CatalogParamsHeaderPrefix))
			continue
		}
		if trimmed != "" && !strings.HasPrefix(trimmed, "#") {
			break
		}
	}

	var annRef, annPack, annVersion string
	if docs, err := decodeYAMLDocuments([]byte(rawYAML)); err == nil {
		for _, doc := range docs {
			meta, ok := doc["metadata"].(map[string]any)
			if !ok {
				continue
			}
			anns, ok := meta["annotations"].(map[string]any)
			if !ok {
				continue
			}
			if s, ok := anns[CatalogSourceAnnotation].(string); ok && s != "" && annRef == "" {
				annRef = strings.TrimSpace(s)
			}
			if s, ok := anns[CatalogPackAnnotation].(string); ok && s != "" && annPack == "" {
				annPack = strings.TrimSpace(s)
			}
			if s, ok := anns[CatalogVersionAnnotation].(string); ok && s != "" && annVersion == "" {
				annVersion = strings.TrimSpace(s)
			}
		}
	}

	rawRef := headerRef
	if rawRef == "" {
		rawRef = annRef
	}
	if rawRef == "" {
		return nil, errors.New("catalog: no faber-catalog provenance header or annotation found")
	}

	prov := &PinnedProvenance{
		RawRef: rawRef,
	}

	rest := rawRef
	if scheme, after, found := strings.Cut(rest, "://"); found {
		prov.Scheme = strings.ToLower(scheme)
		rest = after
	} else {
		prov.Scheme = "oci"
	}

	if beforeDigest, afterDigest, found := strings.Cut(rest, "@"); found {
		prov.Digest = strings.TrimSpace(afterDigest)
		rest = beforeDigest
	}

	// Extract version tag after the last ':' that occurs after the final '/'.
	lastSlash := strings.LastIndex(rest, "/")
	lastColon := strings.LastIndex(rest, ":")
	if lastColon > lastSlash {
		prov.Version = rest[lastColon+1:]
		rest = rest[:lastColon]
	}
	prov.RepoRef = rest

	// Derive category and pack name from the last two path segments of RepoRef.
	parts := strings.Split(strings.Trim(rest, "/"), "/")
	if len(parts) >= 2 {
		maybeCat := Category(parts[len(parts)-2])
		if IsValidCategory(maybeCat) {
			prov.Category = maybeCat
			prov.PackName = parts[len(parts)-1]
			prov.PackID = string(maybeCat) + "/" + prov.PackName
		}
	}
	if annPack != "" {
		prov.PackID = NormalizePackID(annPack)
		if cat, name, ok := strings.Cut(prov.PackID, "/"); ok && IsValidCategory(Category(cat)) {
			prov.Category = Category(cat)
			prov.PackName = name
		}
	}
	if prov.Version == "" && annVersion != "" {
		prov.Version = annVersion
	}
	if prov.PackID == "" {
		return nil, fmt.Errorf("catalog: could not determine pack ID from provenance %q", rawRef)
	}

	if paramsJSON != "" {
		var p map[string]string
		if err := json.Unmarshal([]byte(paramsJSON), &p); err != nil {
			return nil, fmt.Errorf("catalog: parse faber-catalog-params header: %w", err)
		}
		prov.Params = p
	}

	return prov, nil
}

// DiffInstalledDir scans dir for YAML files stamped with "# faber-catalog:"
// provenance headers, compares each against source, and returns available
// upgrades with unified YAML diffs.
func DiffInstalledDir(ctx context.Context, dir string, source PackSource) ([]DiffEntry, error) {
	if source == nil {
		return nil, errors.New("catalog: PackSource is required for DiffInstalledDir")
	}
	cleanDir := filepath.Clean(dir)
	var files []string
	err := filepath.WalkDir(cleanDir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			if path != cleanDir && strings.HasPrefix(d.Name(), ".") {
				return filepath.SkipDir
			}
			return nil
		}
		lower := strings.ToLower(d.Name())
		if strings.HasSuffix(lower, ".yaml") || strings.HasSuffix(lower, ".yml") {
			files = append(files, path)
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("catalog: scan %s: %w", cleanDir, err)
	}
	sort.Strings(files)

	var entries []DiffEntry
	for _, filePath := range files {
		// #nosec G304 -- filePath comes from filepath.WalkDir within caller-supplied dir
		rawBytes, readErr := os.ReadFile(filePath)
		if readErr != nil {
			return nil, fmt.Errorf("catalog: read %s: %w", filePath, readErr)
		}
		currentYAML := string(rawBytes)
		prov, parseErr := ParseProvenance(currentYAML)
		if parseErr != nil {
			// Skip ordinary non-catalog YAML files cleanly.
			continue
		}

		rel, relErr := filepath.Rel(cleanDir, filePath)
		if relErr != nil {
			rel = filepath.Base(filePath)
		}
		rel = filepath.ToSlash(rel)

		entry := DiffEntry{
			FilePath:         filePath,
			RelPath:          rel,
			PackID:           prov.PackID,
			InstalledVersion: prov.Version,
			InstalledDigest:  prov.Digest,
		}

		bundle, getErr := source.GetPack(ctx, prov.PackID)
		if getErr != nil {
			entry.Error = getErr.Error()
			entries = append(entries, entry)
			continue
		}

		renderParams := filterParamsForPack(bundle.Pack, prov.Params)
		rendered, renderErr := RenderPack(bundle, renderParams, bundle.SourceRef, bundle.Digest)
		if renderErr != nil {
			entry.Error = renderErr.Error()
			entries = append(entries, entry)
			continue
		}

		entry.AvailableVersion = bundle.Pack.Metadata.Version
		entry.AvailableDigest = rendered.Digest
		entry.RBACDelta = rendered.RBACDelta
		entry.NewYAML = rendered.YAML

		if currentYAML != rendered.YAML {
			entry.UpgradeAvailable = true
			entry.UnifiedDiff = unifiedDiff("a/"+rel, "b/"+rel, currentYAML, rendered.YAML)
		}
		entries = append(entries, entry)
	}
	return entries, nil
}

// UpgradeInstalledDir evaluates DiffInstalledDir and, unless opts.DryRun is
// set, atomically rewrites every outdated pinned YAML file with its upgraded
// rendering.
func UpgradeInstalledDir(ctx context.Context, dir string, source PackSource, opts UpgradeOptions) ([]DiffEntry, error) {
	entries, err := DiffInstalledDir(ctx, dir, source)
	if err != nil {
		return nil, err
	}
	if opts.DryRun {
		return entries, nil
	}
	for i := range entries {
		if !entries[i].UpgradeAvailable || entries[i].Error != "" {
			continue
		}
		if err := writeFileAtomic(entries[i].FilePath, []byte(entries[i].NewYAML), 0o600); err != nil {
			return entries, fmt.Errorf("catalog: write upgraded file %s: %w", entries[i].FilePath, err)
		}
		entries[i].Upgraded = true
	}
	return entries, nil
}

func filterParamsForPack(pack CatalogPack, saved map[string]string) map[string]string {
	if len(saved) == 0 {
		return nil
	}
	declared := make(map[string]bool, len(pack.Spec.Parameters))
	for _, p := range pack.Spec.Parameters {
		declared[p.Name] = true
	}
	filtered := make(map[string]string, len(saved))
	for k, v := range saved {
		if declared[k] {
			filtered[k] = v
		}
	}
	return filtered
}

type diffOpKind int

const (
	diffEqual diffOpKind = iota
	diffDelete
	diffInsert
)

type diffLine struct {
	kind diffOpKind
	text string
}

// unifiedDiff produces a standard unified diff with 3 lines of context using a pure-Go LCS diff.
func unifiedDiff(oldName, newName, oldText, newText string) string {
	if oldText == newText {
		return ""
	}
	oldLines := splitLines(oldText)
	newLines := splitLines(newText)
	ops := computeLineDiff(oldLines, newLines)

	const contextLines = 3
	type hunk struct {
		oldStart, oldCount int
		newStart, newCount int
		lines              []diffLine
	}

	// Track indices of changed ops.
	var changeIdxs []int
	for i, op := range ops {
		if op.kind != diffEqual {
			changeIdxs = append(changeIdxs, i)
		}
	}
	if len(changeIdxs) == 0 {
		return ""
	}

	// Precompute 1-based line numbers before each op.
	oldPos := make([]int, len(ops)+1)
	newPos := make([]int, len(ops)+1)
	oLine, nLine := 1, 1
	for i, op := range ops {
		oldPos[i] = oLine
		newPos[i] = nLine
		switch op.kind {
		case diffEqual:
			oLine++
			nLine++
		case diffDelete:
			oLine++
		case diffInsert:
			nLine++
		}
	}
	oldPos[len(ops)] = oLine
	newPos[len(ops)] = nLine

	var hunks []hunk
	idx := 0
	for idx < len(changeIdxs) {
		start := max(0, changeIdxs[idx]-contextLines)
		end := min(len(ops), changeIdxs[idx]+contextLines+1)
		idx++
		for idx < len(changeIdxs) && changeIdxs[idx]-contextLines <= end {
			end = min(len(ops), changeIdxs[idx]+contextLines+1)
			idx++
		}
		h := hunk{
			oldStart: oldPos[start],
			newStart: newPos[start],
			lines:    ops[start:end],
		}
		for _, op := range h.lines {
			switch op.kind {
			case diffEqual:
				h.oldCount++
				h.newCount++
			case diffDelete:
				h.oldCount++
			case diffInsert:
				h.newCount++
			}
		}
		hunks = append(hunks, h)
	}

	var b strings.Builder
	b.WriteString("--- " + oldName + "\n")
	b.WriteString("+++ " + newName + "\n")
	for _, h := range hunks {
		b.WriteString("@@ -")
		b.WriteString(strconv.Itoa(h.oldStart))
		b.WriteByte(',')
		b.WriteString(strconv.Itoa(h.oldCount))
		b.WriteString(" +")
		b.WriteString(strconv.Itoa(h.newStart))
		b.WriteByte(',')
		b.WriteString(strconv.Itoa(h.newCount))
		b.WriteString(" @@\n")
		for _, op := range h.lines {
			switch op.kind {
			case diffEqual:
				b.WriteByte(' ')
			case diffDelete:
				b.WriteByte('-')
			case diffInsert:
				b.WriteByte('+')
			}
			b.WriteString(op.text)
			b.WriteByte('\n')
		}
	}
	return b.String()
}

func splitLines(s string) []string {
	if s == "" {
		return nil
	}
	s = strings.TrimSuffix(s, "\n")
	return strings.Split(s, "\n")
}

func computeLineDiff(a, b []string) []diffLine {
	m, n := len(a), len(b)
	dp := make([][]int, m+1)
	for i := range dp {
		dp[i] = make([]int, n+1)
	}
	for i := m - 1; i >= 0; i-- {
		for j := n - 1; j >= 0; j-- {
			switch {
			case a[i] == b[j]:
				dp[i][j] = dp[i+1][j+1] + 1
			case dp[i+1][j] >= dp[i][j+1]:
				dp[i][j] = dp[i+1][j]
			default:
				dp[i][j] = dp[i][j+1]
			}
		}
	}

	var ops []diffLine
	i, j := 0, 0
	for i < m && j < n {
		switch {
		case a[i] == b[j]:
			ops = append(ops, diffLine{kind: diffEqual, text: a[i]})
			i++
			j++
		case dp[i+1][j] >= dp[i][j+1]:
			ops = append(ops, diffLine{kind: diffDelete, text: a[i]})
			i++
		default:
			ops = append(ops, diffLine{kind: diffInsert, text: b[j]})
			j++
		}
	}
	for i < m {
		ops = append(ops, diffLine{kind: diffDelete, text: a[i]})
		i++
	}
	for j < n {
		ops = append(ops, diffLine{kind: diffInsert, text: b[j]})
		j++
	}
	return ops
}
