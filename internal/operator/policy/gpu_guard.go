package policy

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"path"
	"sort"
	"strings"

	"go.yaml.in/yaml/v3"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/engine/sandbox"
	"github.com/faberops/faber/internal/observability"
)

type parsedYAMLDoc struct {
	kind       string
	name       string
	namespace  string
	labels     map[string]string
	podLabels  map[string]string
	containers []string
	memory     map[string]string // canonical key -> raw K8s quantity string
	raw        map[string]any
}

type kustomizePatchRef struct {
	target parsedYAMLDoc
}

func checkProtectedPods(changes []sandbox.FileChange, selectors []faberv1beta1.ProtectedWorkloadSelector) []Violation {
	var violations []Violation

	activeSelectors := make([]faberv1beta1.ProtectedWorkloadSelector, 0, len(selectors))
	for _, sel := range selectors {
		if sel.ForbidMemoryReduction != nil && !*sel.ForbidMemoryReduction {
			continue
		}
		activeSelectors = append(activeSelectors, sel)
	}
	if len(activeSelectors) == 0 {
		return nil
	}

	// Collect standalone patch file paths referenced by any Kustomization in the diff.
	referencedPatches := collectReferencedKustomizePatches(changes)

	for _, ch := range changes {
		if !isManifestPath(ch.Path) {
			continue
		}

		// 1. Standard workload memory monotonicity check when a baseline file exists.
		if len(ch.OldContent) > 0 {
			oldDocs := parseYAMLDocs(ch.OldContent)
			var newDocs []parsedYAMLDoc
			if !ch.IsDeleted && len(ch.Content) > 0 {
				newDocs = parseYAMLDocs(ch.Content)
			}

			for idx, oldDoc := range oldDocs {
				matchedSel := matchProtectedSelector(ch.Path, oldDoc, activeSelectors)
				if matchedSel == nil {
					continue
				}
				if len(oldDoc.memory) == 0 {
					continue
				}

				newDoc, found := findCorrespondingDoc(oldDoc, idx, newDocs)
				if !found {
					violations = append(violations, Violation{
						Reason:  observability.DenialReasonGPUPodProtected,
						Path:    ch.Path,
						Message: fmt.Sprintf("protected workload %q (%s) manifest removed", docLabel(oldDoc), matchedSel.Name),
					})
					continue
				}

				memKeys := make([]string, 0, len(oldDoc.memory))
				for k := range oldDoc.memory {
					memKeys = append(memKeys, k)
				}
				sort.Strings(memKeys)

				for _, mk := range memKeys {
					oldRaw := oldDoc.memory[mk]
					oldQty, err := resource.ParseQuantity(oldRaw)
					if err != nil {
						continue
					}
					newRaw, exists := newDoc.memory[mk]
					if !exists || strings.TrimSpace(newRaw) == "" {
						violations = append(violations, Violation{
							Reason:  observability.DenialReasonGPUPodProtected,
							Path:    ch.Path,
							Message: fmt.Sprintf("removed memory setting %s (was %s) on protected workload %q (%s)", mk, oldRaw, docLabel(oldDoc), matchedSel.Name),
						})
						continue
					}
					newQty, err := resource.ParseQuantity(newRaw)
					if err != nil {
						violations = append(violations, Violation{
							Reason:  observability.DenialReasonGPUPodProtected,
							Path:    ch.Path,
							Message: fmt.Sprintf("invalid memory quantity %q for %s on protected workload %q (%s)", newRaw, mk, docLabel(oldDoc), matchedSel.Name),
						})
						continue
					}
					if newQty.Cmp(oldQty) < 0 {
						violations = append(violations, Violation{
							Reason:  observability.DenialReasonGPUPodProtected,
							Path:    ch.Path,
							Message: fmt.Sprintf("reduced memory %s from %s to %s on protected workload %q (%s)", mk, oldRaw, newRaw, docLabel(oldDoc), matchedSel.Name),
						})
					}
				}
			}
		}

		// 2. Kustomize inline patches and standalone patch files (including newly
		//    added files where OldContent is empty).
		if !ch.IsDeleted && len(ch.Content) > 0 {
			violations = append(violations, checkKustomizePatches(ch, referencedPatches[ch.Path], activeSelectors)...)
		}
	}

	return violations
}

func collectReferencedKustomizePatches(changes []sandbox.FileChange) map[string][]kustomizePatchRef {
	out := make(map[string][]kustomizePatchRef)
	for _, ch := range changes {
		if ch.IsDeleted || !isManifestPath(ch.Path) || len(ch.Content) == 0 {
			continue
		}
		baseDir := path.Dir(ch.Path)
		for _, node := range parseRawYAMLNodes(ch.Content) {
			docMap, ok := node.(map[string]any)
			if !ok || !isKustomizationDoc(ch.Path, docMap) {
				continue
			}
			for _, entry := range extractKustomizePatchEntries(docMap) {
				if entry.path == "" {
					continue
				}
				resolved := path.Clean(path.Join(baseDir, entry.path))
				out[resolved] = append(out[resolved], kustomizePatchRef{target: entry.target})
			}
		}
	}
	return out
}

type kustomizePatchEntry struct {
	target parsedYAMLDoc
	patch  string
	path   string
}

func isKustomizationDoc(filePath string, doc map[string]any) bool {
	if strings.EqualFold(asString(doc["kind"]), "Kustomization") {
		return true
	}
	base := strings.ToLower(path.Base(filePath))
	if base == "kustomization.yaml" || base == "kustomization.yml" || base == "kustomization.json" {
		return true
	}
	_, hasPatches := doc["patches"]
	_, hasJSON := doc["patchesJson6902"]
	_, hasSMP := doc["patchesStrategicMerge"]
	return hasPatches || hasJSON || hasSMP
}

func extractKustomizePatchEntries(doc map[string]any) []kustomizePatchEntry {
	var out []kustomizePatchEntry

	parseTarget := func(raw any) parsedYAMLDoc {
		td := parsedYAMLDoc{
			labels:    map[string]string{},
			podLabels: map[string]string{},
			memory:    map[string]string{},
		}
		tm, ok := raw.(map[string]any)
		if !ok {
			return td
		}
		td.kind = asString(tm["kind"])
		td.name = asString(tm["name"])
		td.namespace = asString(tm["namespace"])
		if selStr := asString(tm["labelSelector"]); selStr != "" {
			for _, part := range strings.Split(selStr, ",") {
				kv := strings.SplitN(strings.TrimSpace(part), "=", 2)
				if len(kv) == 2 {
					td.labels[strings.TrimSpace(kv[0])] = strings.TrimSpace(kv[1])
				}
			}
		}
		return td
	}

	for _, field := range []string{"patches", "patchesJson6902"} {
		list, ok := doc[field].([]any)
		if !ok {
			continue
		}
		for _, item := range list {
			switch v := item.(type) {
			case string:
				s := strings.TrimSpace(v)
				if s != "" {
					out = append(out, kustomizePatchEntry{path: s})
				}
			case map[string]any:
				out = append(out, kustomizePatchEntry{
					target: parseTarget(v["target"]),
					patch:  asString(v["patch"]),
					path:   asString(v["path"]),
				})
			}
		}
	}

	if smpList, ok := doc["patchesStrategicMerge"].([]any); ok {
		for _, item := range smpList {
			if s, ok := item.(string); ok {
				trimmed := strings.TrimSpace(s)
				if trimmed == "" {
					continue
				}
				// Inline YAML/JSON contains newlines or colons, otherwise treat as file path.
				if strings.Contains(trimmed, "\n") || strings.Contains(trimmed, ":") {
					out = append(out, kustomizePatchEntry{patch: trimmed})
				} else {
					out = append(out, kustomizePatchEntry{path: trimmed})
				}
			}
		}
	}
	return out
}

func checkKustomizePatches(ch sandbox.FileChange, refs []kustomizePatchRef, selectors []faberv1beta1.ProtectedWorkloadSelector) []Violation {
	var violations []Violation

	oldInlineSet := make(map[string]struct{})
	if len(ch.OldContent) > 0 {
		for _, node := range parseRawYAMLNodes(ch.OldContent) {
			if m, ok := node.(map[string]any); ok && isKustomizationDoc(ch.Path, m) {
				for _, entry := range extractKustomizePatchEntries(m) {
					if entry.patch != "" {
						oldInlineSet[entry.target.name+"|"+entry.target.namespace+"|"+strings.TrimSpace(entry.patch)] = struct{}{}
					}
				}
			}
		}
	}

	oldNodes := parseRawYAMLNodes(ch.OldContent)
	newNodes := parseRawYAMLNodes(ch.Content)
	oldDocs := parseYAMLDocs(ch.OldContent)

	for _, node := range newNodes {
		switch v := node.(type) {
		case map[string]any:
			if isKustomizationDoc(ch.Path, v) {
				for _, entry := range extractKustomizePatchEntries(v) {
					if strings.TrimSpace(entry.patch) == "" {
						continue
					}
					sig := entry.target.name + "|" + entry.target.namespace + "|" + strings.TrimSpace(entry.patch)
					if _, unchanged := oldInlineSet[sig]; unchanged {
						continue
					}
					if msg := inspectInlinePatch(ch.Path, entry, selectors); msg != "" {
						violations = append(violations, Violation{
							Reason:  observability.DenialReasonGPUPodProtected,
							Path:    ch.Path,
							Message: msg,
						})
					}
				}
				continue
			}

			// Standalone StrategicMergePatch document (added or newly altering memory
			// without a verifiable prior baseline in OldContent).
			if !isStandaloneSMPPatch(ch.Path, v, len(refs) > 0) {
				continue
			}
			doc := extractDocFromMap(v)
			matchedSel := matchPatchTarget(ch.Path, doc, refs, selectors)
			if matchedSel == nil {
				continue
			}
			if !smpTouchesMemoryOrDelete(v, doc) {
				continue
			}
			// If OldContent already had a baseline doc with memory keys, the standard
			// monotonicity check above verified it. Fail closed only when there is no
			// baseline memory or when the patch deletes or nulls memory.
			hasOldBaseline := false
			for _, od := range oldDocs {
				if len(od.memory) > 0 && (od.name == doc.name || doc.name == "") {
					hasOldBaseline = true
					break
				}
			}
			if !hasOldBaseline || hasMemoryNullOrPatchDelete(v) {
				violations = append(violations, Violation{
					Reason:  observability.DenialReasonGPUPodProtected,
					Path:    ch.Path,
					Message: fmt.Sprintf("patch modifies or removes memory on protected workload %q (%s) without verifiable non-reduction", docLabel(doc), matchedSel.Name),
				})
			}

		case []any:
			// Standalone JSON6902 patch array file.
			if !isJSON6902Array(v) {
				continue
			}
			if bytes.Equal(bytes.TrimSpace(ch.OldContent), bytes.TrimSpace(ch.Content)) {
				continue
			}
			if len(oldNodes) > 0 && json6902Unchanged(oldNodes, v) {
				continue
			}
			matchedSel := matchPatchTarget(ch.Path, parsedYAMLDoc{}, refs, selectors)
			if matchedSel == nil {
				continue
			}
			if json6902TouchesMemory(v) {
				violations = append(violations, Violation{
					Reason:  observability.DenialReasonGPUPodProtected,
					Path:    ch.Path,
					Message: fmt.Sprintf("JSON6902 patch alters or removes memory on protected workload (%s) without verifiable non-reduction", matchedSel.Name),
				})
			}
		}
	}

	return violations
}

func inspectInlinePatch(filePath string, entry kustomizePatchEntry, selectors []faberv1beta1.ProtectedWorkloadSelector) string {
	nodes := parseRawYAMLNodes([]byte(entry.patch))
	for _, node := range nodes {
		switch v := node.(type) {
		case []any:
			if !isJSON6902Array(v) {
				continue
			}
			matchedSel := matchProtectedSelector(filePath, entry.target, selectors)
			if matchedSel == nil {
				continue
			}
			if json6902TouchesMemory(v) {
				return fmt.Sprintf("inline Kustomize JSON6902 patch alters or removes memory on protected workload %q (%s) without verifiable non-reduction", docLabel(entry.target), matchedSel.Name)
			}
		case map[string]any:
			doc := extractDocFromMap(v)
			merged := mergeTargetDoc(entry.target, doc)
			matchedSel := matchProtectedSelector(filePath, merged, selectors)
			if matchedSel == nil {
				continue
			}
			if smpTouchesMemoryOrDelete(v, doc) {
				return fmt.Sprintf("inline Kustomize patch alters or removes memory on protected workload %q (%s) without verifiable non-reduction", docLabel(merged), matchedSel.Name)
			}
		}
	}
	return ""
}

func mergeTargetDoc(target, doc parsedYAMLDoc) parsedYAMLDoc {
	out := doc
	if out.kind == "" {
		out.kind = target.kind
	}
	if out.name == "" {
		out.name = target.name
	}
	if out.namespace == "" {
		out.namespace = target.namespace
	}
	if len(target.labels) > 0 {
		if out.labels == nil {
			out.labels = map[string]string{}
		}
		for k, v := range target.labels {
			if _, exists := out.labels[k]; !exists {
				out.labels[k] = v
			}
		}
	}
	return out
}

func matchPatchTarget(filePath string, doc parsedYAMLDoc, refs []kustomizePatchRef, selectors []faberv1beta1.ProtectedWorkloadSelector) *faberv1beta1.ProtectedWorkloadSelector {
	if sel := matchProtectedSelector(filePath, doc, selectors); sel != nil {
		return sel
	}
	for _, ref := range refs {
		merged := mergeTargetDoc(ref.target, doc)
		if sel := matchProtectedSelector(filePath, merged, selectors); sel != nil {
			return sel
		}
	}
	return nil
}

func isStandaloneSMPPatch(filePath string, doc map[string]any, referenced bool) bool {
	if referenced {
		return true
	}
	base := strings.ToLower(path.Base(filePath))
	if strings.Contains(base, "patch") {
		return true
	}
	if hasMemoryNullOrPatchDelete(doc) {
		return true
	}
	// A container entry specifying resources without an image is a StrategicMergePatch
	// fragment rather than a complete standalone workload manifest.
	return hasContainerResourcesWithoutImage(doc)
}

func hasContainerResourcesWithoutImage(node any) bool {
	switch v := node.(type) {
	case map[string]any:
		if containers, ok := v["containers"].([]any); ok {
			for _, item := range containers {
				cm, ok := item.(map[string]any)
				if !ok {
					continue
				}
				_, hasRes := cm["resources"]
				_, hasImg := cm["image"]
				if hasRes && !hasImg {
					return true
				}
			}
		}
		for _, val := range v {
			if hasContainerResourcesWithoutImage(val) {
				return true
			}
		}
	case []any:
		for _, item := range v {
			if hasContainerResourcesWithoutImage(item) {
				return true
			}
		}
	}
	return false
}

func smpTouchesMemoryOrDelete(raw map[string]any, doc parsedYAMLDoc) bool {
	return len(doc.memory) > 0 || hasMemoryNullOrPatchDelete(raw)
}

func hasMemoryNullOrPatchDelete(node any) bool {
	switch v := node.(type) {
	case map[string]any:
		if directive := strings.ToLower(asString(v["$patch"])); directive == "delete" || directive == "replace" {
			return true
		}
		if memVal, exists := v["memory"]; exists && memVal == nil {
			return true
		}
		for _, val := range v {
			if hasMemoryNullOrPatchDelete(val) {
				return true
			}
		}
	case []any:
		for _, item := range v {
			if hasMemoryNullOrPatchDelete(item) {
				return true
			}
		}
	}
	return false
}

func isJSON6902Array(arr []any) bool {
	if len(arr) == 0 {
		return false
	}
	for _, item := range arr {
		m, ok := item.(map[string]any)
		if !ok {
			return false
		}
		if asString(m["op"]) == "" || asString(m["path"]) == "" {
			return false
		}
	}
	return true
}

func json6902Unchanged(oldNodes []any, newArr []any) bool {
	newBytes, err := yaml.Marshal(newArr)
	if err != nil {
		return false
	}
	for _, n := range oldNodes {
		oldArr, ok := n.([]any)
		if !ok {
			continue
		}
		oldBytes, err := yaml.Marshal(oldArr)
		if err == nil && bytes.Equal(oldBytes, newBytes) {
			return true
		}
	}
	return false
}

func json6902TouchesMemory(ops []any) bool {
	for _, item := range ops {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		op := strings.ToLower(asString(m["op"]))
		p := strings.ToLower(asString(m["path"]))
		if op == "test" {
			continue
		}
		if strings.Contains(p, "memory") {
			return true
		}
		if strings.Contains(p, "/resources") || strings.HasSuffix(p, "/limits") || strings.HasSuffix(p, "/requests") {
			if op == "remove" || m["value"] == nil || nodeContainsKey(m["value"], "memory") || nodeContainsKey(m["value"], "limits") || nodeContainsKey(m["value"], "requests") {
				return true
			}
		}
		if op == "remove" && (strings.Contains(p, "/containers") || strings.Contains(p, "/controllers")) {
			return true
		}
	}
	return false
}

func nodeContainsKey(node any, key string) bool {
	switch v := node.(type) {
	case map[string]any:
		for k, val := range v {
			if strings.EqualFold(k, key) {
				return true
			}
			if nodeContainsKey(val, key) {
				return true
			}
		}
	case []any:
		for _, item := range v {
			if nodeContainsKey(item, key) {
				return true
			}
		}
	}
	return false
}

func matchProtectedSelector(filePath string, doc parsedYAMLDoc, selectors []faberv1beta1.ProtectedWorkloadSelector) *faberv1beta1.ProtectedWorkloadSelector {
	pathSegments := strings.Split(strings.ToLower(filePath), "/")
	for i := range selectors {
		sel := &selectors[i]

		// Namespace filter applies when configured and document namespace is known.
		if len(sel.Namespaces) > 0 && doc.namespace != "" && !containsFold(sel.Namespaces, doc.namespace) {
			continue
		}

		if len(sel.PathPatterns) > 0 {
			if matchesAnyGlob(sel.PathPatterns, filePath) {
				return sel
			}
		}

		if len(sel.WorkloadNames) > 0 {
			if containsFold(sel.WorkloadNames, doc.name) {
				return sel
			}
			for _, cname := range doc.containers {
				if containsFold(sel.WorkloadNames, cname) {
					return sel
				}
			}
			for _, seg := range pathSegments {
				if containsFold(sel.WorkloadNames, seg) {
					return sel
				}
			}
		}

		if sel.LabelSelector != nil {
			selector, err := metav1.LabelSelectorAsSelector(sel.LabelSelector)
			if err == nil {
				if len(doc.labels) > 0 && selector.Matches(labels.Set(doc.labels)) {
					return sel
				}
				if len(doc.podLabels) > 0 && selector.Matches(labels.Set(doc.podLabels)) {
					return sel
				}
			}
		}
	}
	return nil
}

func findCorrespondingDoc(oldDoc parsedYAMLDoc, idx int, newDocs []parsedYAMLDoc) (parsedYAMLDoc, bool) {
	if oldDoc.name != "" {
		for _, nd := range newDocs {
			if nd.kind == oldDoc.kind && nd.name == oldDoc.name && nd.namespace == oldDoc.namespace {
				return nd, true
			}
		}
	}
	if idx < len(newDocs) {
		return newDocs[idx], true
	}
	return parsedYAMLDoc{}, false
}

func parseRawYAMLNodes(raw []byte) []any {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}
	var nodes []any
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	for {
		var node any
		err := dec.Decode(&node)
		if errors.Is(err, io.EOF) {
			return nodes
		}
		if err != nil {
			// Fallback to independent per-document parsing so one malformed
			// document cannot hide subsequent valid documents.
			return parseRawYAMLNodesByChunk(raw)
		}
		if node != nil {
			nodes = append(nodes, node)
		}
	}
}

func parseRawYAMLNodesByChunk(raw []byte) []any {
	var nodes []any
	for _, chunk := range splitYAMLDocuments(raw) {
		var node any
		if err := yaml.Unmarshal(chunk, &node); err != nil || node == nil {
			continue
		}
		nodes = append(nodes, node)
	}
	return nodes
}

func parseYAMLDocs(raw []byte) []parsedYAMLDoc {
	var docs []parsedYAMLDoc
	for _, node := range parseRawYAMLNodes(raw) {
		appendDocsFromNode(node, &docs)
	}
	return docs
}

func appendDocsFromNode(node any, out *[]parsedYAMLDoc) {
	switch v := node.(type) {
	case map[string]any:
		if len(v) == 0 {
			return
		}
		kind := asString(v["kind"])
		if strings.EqualFold(kind, "List") || strings.HasSuffix(strings.ToLower(kind), "list") {
			if items, ok := v["items"].([]any); ok {
				for _, item := range items {
					appendDocsFromNode(item, out)
				}
				return
			}
		}
		*out = append(*out, extractDocFromMap(v))
	case []any:
		// Skip pure JSON6902 patch arrays here (handled by checkKustomizePatches),
		// but unpack arrays of Kubernetes manifest objects.
		if isJSON6902Array(v) {
			return
		}
		for _, item := range v {
			appendDocsFromNode(item, out)
		}
	}
}

func extractDocFromMap(m map[string]any) parsedYAMLDoc {
	doc := parsedYAMLDoc{
		kind:      asString(m["kind"]),
		labels:    map[string]string{},
		podLabels: map[string]string{},
		memory:    map[string]string{},
		raw:       m,
	}
	if metaMap, ok := m["metadata"].(map[string]any); ok {
		doc.name = asString(metaMap["name"])
		doc.namespace = asString(metaMap["namespace"])
		doc.labels = toStringMap(metaMap["labels"])
	}
	if specMap, ok := m["spec"].(map[string]any); ok {
		if tmpl, ok := specMap["template"].(map[string]any); ok {
			if tmeta, ok := tmpl["metadata"].(map[string]any); ok {
				doc.podLabels = toStringMap(tmeta["labels"])
			}
		}
	}
	collectMemoryAndNames(m, "", &doc)
	return doc
}

// collectMemoryAndNames recursively walks standard Kubernetes workload specs
// (containers/initContainers) and Flux HelmRelease values (including bjw-s
// app-template controllers.*.containers.*.resources) to extract every
// requests.memory and limits.memory quantity keyed by stable path.
func collectMemoryAndNames(node any, prefix string, doc *parsedYAMLDoc) {
	switch v := node.(type) {
	case map[string]any:
		if resMap, ok := v["resources"].(map[string]any); ok {
			extractResourceMemory(resMap, joinPath(prefix, "resources"), doc.memory)
		}
		for k, val := range v {
			if k == "resources" {
				continue
			}
			nextPrefix := joinPath(prefix, k)
			if k == "controllers" || k == "containers" {
				if subMap, ok := val.(map[string]any); ok {
					for subName := range subMap {
						doc.containers = append(doc.containers, subName)
					}
				}
			}
			collectMemoryAndNames(val, nextPrefix, doc)
		}
	case []any:
		for i, item := range v {
			elemKey := fmt.Sprintf("[%d]", i)
			if itemMap, ok := item.(map[string]any); ok {
				if name := asString(itemMap["name"]); name != "" {
					doc.containers = append(doc.containers, name)
					elemKey = "[" + name + "]"
				}
			}
			collectMemoryAndNames(item, prefix+elemKey, doc)
		}
	}
}

func extractResourceMemory(resMap map[string]any, prefix string, out map[string]string) {
	for _, field := range []string{"requests", "limits"} {
		sub, ok := resMap[field].(map[string]any)
		if !ok {
			continue
		}
		if mem, ok := sub["memory"]; ok {
			s := strings.TrimSpace(fmt.Sprint(mem))
			if s != "" && s != "<nil>" {
				out[prefix+"."+field+".memory"] = s
			}
		}
	}
}

func joinPath(prefix, key string) string {
	if prefix == "" {
		return key
	}
	return prefix + "." + key
}

func docLabel(d parsedYAMLDoc) string {
	if d.name != "" {
		return d.name
	}
	if d.kind != "" {
		return d.kind
	}
	return "workload"
}

func asString(v any) string {
	s, ok := v.(string)
	if !ok {
		return ""
	}
	return strings.TrimSpace(s)
}

func toStringMap(v any) map[string]string {
	m, ok := v.(map[string]any)
	if !ok {
		return nil
	}
	out := make(map[string]string, len(m))
	for k, val := range m {
		out[k] = fmt.Sprint(val)
	}
	return out
}

func containsFold(list []string, target string) bool {
	if target == "" {
		return false
	}
	for _, item := range list {
		if strings.EqualFold(strings.TrimSpace(item), target) {
			return true
		}
	}
	return false
}
