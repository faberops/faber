package policy

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"reflect"
	"sort"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v3"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/engine/sandbox"
	"github.com/faberops/faber/internal/observability"
)

type manifestDoc struct {
	kind      string
	namespace string
	name      string
	raw       map[string]any
}

func (d manifestDoc) identity() string {
	k := d.kind
	if k == "" {
		k = "<unknown>"
	}
	if d.namespace != "" && d.name != "" {
		return fmt.Sprintf("%s %s/%s", k, d.namespace, d.name)
	}
	if d.name != "" {
		return fmt.Sprintf("%s %s", k, d.name)
	}
	return k
}

type pathSeg struct {
	key        string // map key
	isSlice    bool
	selectorK  string // e.g. "name" in [name=app]
	selectorV  string // e.g. "app" in [name=app]
	sliceIndex int    // >= 0 for positional [0]
	wildcard   bool   // * or [*]
}

func checkAllowedFields(changes []sandbox.FileChange, rules []faberv1beta1.FieldAllowRule) []Violation {
	if len(rules) == 0 {
		return nil
	}
	var violations []Violation

	for _, ch := range changes {
		if !isManifestPath(ch.Path) {
			violations = append(violations, Violation{
				Reason:  observability.DenialReasonDisallowedField,
				Path:    ch.Path,
				Message: "non-manifest file cannot be verified against blastRadius.fields",
			})
			continue
		}
		if ch.IsDeleted || len(bytes.TrimSpace(ch.Content)) == 0 {
			violations = append(violations, Violation{
				Reason:  observability.DenialReasonDisallowedField,
				Path:    ch.Path,
				Message: "deleting a manifest file is outside blastRadius.fields",
			})
			continue
		}
		if ch.IsNew || len(bytes.TrimSpace(ch.OldContent)) == 0 {
			violations = append(violations, Violation{
				Reason:  observability.DenialReasonDisallowedField,
				Path:    ch.Path,
				Message: "creating a new manifest file is outside blastRadius.fields",
			})
			continue
		}

		oldDocs, err := parseStrictYAMLDocs(ch.OldContent)
		if err != nil {
			violations = append(violations, Violation{
				Reason:  observability.DenialReasonDisallowedField,
				Path:    ch.Path,
				Message: fmt.Sprintf("failed to parse baseline YAML for field allowlist: %v", err),
			})
			continue
		}
		newDocs, err := parseStrictYAMLDocs(ch.Content)
		if err != nil {
			violations = append(violations, Violation{
				Reason:  observability.DenialReasonDisallowedField,
				Path:    ch.Path,
				Message: fmt.Sprintf("failed to parse modified YAML for field allowlist: %v", err),
			})
			continue
		}

		usedNew := make([]bool, len(newDocs))
		for oldIdx, oldDoc := range oldDocs {
			newIdx := matchManifestDoc(oldDoc, oldIdx, newDocs, usedNew)
			if newIdx < 0 {
				violations = append(violations, Violation{
					Reason:  observability.DenialReasonDisallowedField,
					Path:    ch.Path,
					Message: fmt.Sprintf("object %s removed outside blastRadius.fields", oldDoc.identity()),
				})
				continue
			}
			usedNew[newIdx] = true
			newDoc := newDocs[newIdx]

			if reflect.DeepEqual(oldDoc.raw, newDoc.raw) {
				continue
			}

			allowedPatterns := matchingAllowedPaths(oldDoc, rules)
			if len(allowedPatterns) == 0 {
				violations = append(violations, Violation{
					Reason:  observability.DenialReasonDisallowedField,
					Path:    ch.Path,
					Message: fmt.Sprintf("object %s is not matched by blastRadius.fields", oldDoc.identity()),
				})
				continue
			}

			var changed [][]pathSeg
			collectChangedPaths(oldDoc.raw, newDoc.raw, nil, &changed)
			if len(changed) == 0 {
				continue
			}

			disallowed := make([]string, 0)
			for _, cp := range changed {
				if !pathAllowedByAny(cp, allowedPatterns) {
					disallowed = append(disallowed, formatPathSegs(cp))
				}
			}
			sort.Strings(disallowed)
			for _, fp := range disallowed {
				violations = append(violations, Violation{
					Reason:  observability.DenialReasonDisallowedField,
					Path:    ch.Path,
					Message: fmt.Sprintf("field %q on %s is outside blastRadius.fields", fp, oldDoc.identity()),
				})
			}
		}

		for newIdx, newDoc := range newDocs {
			if usedNew[newIdx] {
				continue
			}
			violations = append(violations, Violation{
				Reason:  observability.DenialReasonDisallowedField,
				Path:    ch.Path,
				Message: fmt.Sprintf("object %s added outside blastRadius.fields", newDoc.identity()),
			})
		}
	}

	return violations
}

func parseStrictYAMLDocs(raw []byte) ([]manifestDoc, error) {
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	var docs []manifestDoc
	for {
		var val any
		err := dec.Decode(&val)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		if val == nil {
			continue
		}
		norm := normalizeYAMLValue(val)
		m, ok := norm.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("expected YAML mapping document, got %T", norm)
		}
		doc := manifestDoc{raw: m}
		if k, ok := m["kind"].(string); ok {
			doc.kind = strings.TrimSpace(k)
		}
		if meta, ok := m["metadata"].(map[string]any); ok {
			if ns, ok := meta["namespace"].(string); ok {
				doc.namespace = strings.TrimSpace(ns)
			}
			if name, ok := meta["name"].(string); ok {
				doc.name = strings.TrimSpace(name)
			}
		}
		docs = append(docs, doc)
	}
	return docs, nil
}

func normalizeYAMLValue(v any) any {
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, val := range x {
			out[k] = normalizeYAMLValue(val)
		}
		return out
	case map[any]any:
		out := make(map[string]any, len(x))
		for k, val := range x {
			out[fmt.Sprint(k)] = normalizeYAMLValue(val)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, val := range x {
			out[i] = normalizeYAMLValue(val)
		}
		return out
	default:
		return v
	}
}

func matchManifestDoc(oldDoc manifestDoc, oldIdx int, newDocs []manifestDoc, used []bool) int {
	if oldDoc.kind != "" && oldDoc.name != "" {
		for i, nd := range newDocs {
			if used[i] {
				continue
			}
			if strings.EqualFold(nd.kind, oldDoc.kind) && nd.namespace == oldDoc.namespace && nd.name == oldDoc.name {
				return i
			}
		}
		return -1
	}
	if oldIdx < len(newDocs) && !used[oldIdx] && strings.EqualFold(newDocs[oldIdx].kind, oldDoc.kind) {
		return oldIdx
	}
	return -1
}

func matchingAllowedPaths(doc manifestDoc, rules []faberv1beta1.FieldAllowRule) []string {
	var allowed []string
	for _, r := range rules {
		if k := strings.TrimSpace(r.Kind); k != "" && !strings.EqualFold(k, doc.kind) {
			continue
		}
		if ns := strings.TrimSpace(r.Namespace); ns != "" && ns != doc.namespace {
			continue
		}
		if n := strings.TrimSpace(r.Name); n != "" && n != doc.name {
			continue
		}
		allowed = append(allowed, r.AllowedPaths...)
	}
	return allowed
}

func collectChangedPaths(oldVal, newVal any, prefix []pathSeg, out *[][]pathSeg) {
	if reflect.DeepEqual(oldVal, newVal) {
		return
	}

	oldMap, oldIsMap := oldVal.(map[string]any)
	newMap, newIsMap := newVal.(map[string]any)
	if oldIsMap && newIsMap {
		keys := make(map[string]struct{}, len(oldMap)+len(newMap))
		for k := range oldMap {
			keys[k] = struct{}{}
		}
		for k := range newMap {
			keys[k] = struct{}{}
		}
		sorted := make([]string, 0, len(keys))
		for k := range keys {
			sorted = append(sorted, k)
		}
		sort.Strings(sorted)
		for _, k := range sorted {
			ov, hasO := oldMap[k]
			nv, hasN := newMap[k]
			next := appendSeg(prefix, pathSeg{key: k})
			if !hasO || !hasN {
				// Collect leaf paths beneath added/removed maps so partial allowlists fail accurately.
				if hasN {
					collectLeafPaths(nv, next, out)
				} else {
					collectLeafPaths(ov, next, out)
				}
				continue
			}
			collectChangedPaths(ov, nv, next, out)
		}
		return
	}

	oldSlice, oldIsSlice := oldVal.([]any)
	newSlice, newIsSlice := newVal.([]any)
	if oldIsSlice && newIsSlice {
		if isNamedMapSlice(oldSlice) && isNamedMapSlice(newSlice) {
			oldByName := indexSliceByName(oldSlice)
			newByName := indexSliceByName(newSlice)
			names := make(map[string]struct{}, len(oldByName)+len(newByName))
			for n := range oldByName {
				names[n] = struct{}{}
			}
			for n := range newByName {
				names[n] = struct{}{}
			}
			sorted := make([]string, 0, len(names))
			for n := range names {
				sorted = append(sorted, n)
			}
			sort.Strings(sorted)
			for _, n := range sorted {
				ov, hasO := oldByName[n]
				nv, hasN := newByName[n]
				next := appendSeg(prefix, pathSeg{isSlice: true, selectorK: "name", selectorV: n, sliceIndex: -1})
				if !hasO || !hasN {
					if hasN {
						collectLeafPaths(nv, next, out)
					} else {
						collectLeafPaths(ov, next, out)
					}
					continue
				}
				collectChangedPaths(ov, nv, next, out)
			}
			return
		}
		maxLen := len(oldSlice)
		if len(newSlice) > maxLen {
			maxLen = len(newSlice)
		}
		for i := 0; i < maxLen; i++ {
			next := appendSeg(prefix, pathSeg{isSlice: true, sliceIndex: i})
			if i >= len(oldSlice) {
				collectLeafPaths(newSlice[i], next, out)
				continue
			}
			if i >= len(newSlice) {
				collectLeafPaths(oldSlice[i], next, out)
				continue
			}
			collectChangedPaths(oldSlice[i], newSlice[i], next, out)
		}
		return
	}

	*out = append(*out, append([]pathSeg(nil), prefix...))
}

func collectLeafPaths(val any, prefix []pathSeg, out *[][]pathSeg) {
	if m, ok := val.(map[string]any); ok && len(m) > 0 {
		keys := make([]string, 0, len(m))
		for k := range m {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			collectLeafPaths(m[k], appendSeg(prefix, pathSeg{key: k}), out)
		}
		return
	}
	if s, ok := val.([]any); ok && len(s) > 0 {
		if isNamedMapSlice(s) {
			for _, item := range s {
				m, ok := item.(map[string]any)
				if !ok {
					continue
				}
				name := strings.TrimSpace(fmt.Sprint(m["name"]))
				collectLeafPaths(m, appendSeg(prefix, pathSeg{isSlice: true, selectorK: "name", selectorV: name, sliceIndex: -1}), out)
			}
			return
		}
		for i, item := range s {
			collectLeafPaths(item, appendSeg(prefix, pathSeg{isSlice: true, sliceIndex: i}), out)
		}
		return
	}
	*out = append(*out, append([]pathSeg(nil), prefix...))
}

func isNamedMapSlice(s []any) bool {
	if len(s) == 0 {
		return false
	}
	seen := make(map[string]struct{}, len(s))
	for _, item := range s {
		m, ok := item.(map[string]any)
		if !ok {
			return false
		}
		rawName, ok := m["name"].(string)
		name := strings.TrimSpace(rawName)
		if !ok || name == "" {
			return false
		}
		if _, dup := seen[name]; dup {
			return false
		}
		seen[name] = struct{}{}
	}
	return true
}

func indexSliceByName(s []any) map[string]any {
	out := make(map[string]any, len(s))
	for _, item := range s {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		rawName, ok := m["name"].(string)
		if !ok {
			continue
		}
		out[strings.TrimSpace(rawName)] = m
	}
	return out
}

func appendSeg(prefix []pathSeg, seg pathSeg) []pathSeg {
	next := make([]pathSeg, len(prefix)+1)
	copy(next, prefix)
	next[len(prefix)] = seg
	return next
}

func formatPathSegs(segs []pathSeg) string {
	var b strings.Builder
	for i, s := range segs {
		if s.isSlice {
			if s.selectorK != "" {
				fmt.Fprintf(&b, "[%s=%s]", s.selectorK, s.selectorV)
			} else {
				fmt.Fprintf(&b, "[%d]", s.sliceIndex)
			}
			continue
		}
		if i > 0 {
			b.WriteByte('.')
		}
		b.WriteString(s.key)
	}
	return b.String()
}

func pathAllowedByAny(changed []pathSeg, patterns []string) bool {
	for _, raw := range patterns {
		pat := strings.TrimSpace(raw)
		if pat == "" {
			continue
		}
		patSegs, ok := parseFieldPattern(pat)
		if !ok || len(patSegs) == 0 {
			continue
		}
		if matchPatternSegs(patSegs, changed) {
			return true
		}
	}
	return false
}

// parseFieldPattern parses field paths such as:
//   - spec.template.spec.containers[name=app].resources.limits.cpu
//   - spec.template.spec.containers[*].resources.limits.cpu
//   - metadata.annotations.cert-manager.io/inject-ca-from
//   - metadata.annotations["cert-manager.io/inject-ca-from"]
func parseFieldPattern(pat string) ([]pathSeg, bool) {
	var segs []pathSeg
	i := 0
	n := len(pat)
	for i < n {
		if pat[i] == '.' {
			i++
			continue
		}
		if pat[i] == '[' {
			end := strings.IndexByte(pat[i:], ']')
			if end < 0 {
				return nil, false
			}
			inner := strings.TrimSpace(pat[i+1 : i+end])
			i += end + 1
			if inner == "" {
				return nil, false
			}
			if (strings.HasPrefix(inner, "\"") && strings.HasSuffix(inner, "\"")) ||
				(strings.HasPrefix(inner, "'") && strings.HasSuffix(inner, "'")) {
				key := inner[1 : len(inner)-1]
				segs = append(segs, pathSeg{key: key})
				continue
			}
			if inner == "*" {
				segs = append(segs, pathSeg{isSlice: true, wildcard: true, sliceIndex: -1})
				continue
			}
			if eq := strings.IndexByte(inner, '='); eq > 0 {
				k := strings.TrimSpace(inner[:eq])
				v := strings.Trim(strings.TrimSpace(inner[eq+1:]), "\"'")
				if k == "" || v == "" {
					return nil, false
				}
				segs = append(segs, pathSeg{isSlice: true, selectorK: k, selectorV: v, sliceIndex: -1})
				continue
			}
			idx, err := strconv.Atoi(inner)
			if err != nil || idx < 0 {
				return nil, false
			}
			segs = append(segs, pathSeg{isSlice: true, sliceIndex: idx})
			continue
		}
		start := i
		for i < n && pat[i] != '.' && pat[i] != '[' {
			i++
		}
		tok := pat[start:i]
		if tok == "" {
			return nil, false
		}
		if tok == "*" {
			segs = append(segs, pathSeg{wildcard: true})
		} else {
			segs = append(segs, pathSeg{key: tok})
		}
	}
	return segs, true
}

// matchPatternSegs checks whether pattern matches changed (or is a prefix of changed).
// It also handles dotted map keys (for example Kubernetes annotation keys such as
// "cert-manager.io/inject-ca-from" written unquoted after metadata.annotations).
func matchPatternSegs(pat, changed []pathSeg) bool {
	return matchAt(pat, 0, changed, 0)
}

func matchAt(pat []pathSeg, pi int, ch []pathSeg, ci int) bool {
	if pi == len(pat) {
		return true
	}
	if ci == len(ch) {
		return false
	}
	p := pat[pi]
	c := ch[ci]

	if p.isSlice {
		if !c.isSlice {
			return false
		}
		if p.wildcard {
			return matchAt(pat, pi+1, ch, ci+1)
		}
		if p.selectorK != "" {
			if c.selectorK == p.selectorK && c.selectorV == p.selectorV {
				return matchAt(pat, pi+1, ch, ci+1)
			}
			return false
		}
		if p.sliceIndex >= 0 && c.sliceIndex == p.sliceIndex {
			return matchAt(pat, pi+1, ch, ci+1)
		}
		return false
	}

	if c.isSlice {
		return false
	}
	if p.wildcard {
		return matchAt(pat, pi+1, ch, ci+1)
	}
	if p.key == c.key {
		return matchAt(pat, pi+1, ch, ci+1)
	}
	// Handle unquoted dotted map keys (for example "cert-manager.io/inject-ca-from"
	// split into "cert-manager" + "io/inject-ca-from" during pattern parsing).
	if strings.Contains(c.key, ".") {
		joined := p.key
		for pj := pi + 1; pj < len(pat); pj++ {
			if pat[pj].isSlice || pat[pj].wildcard {
				break
			}
			joined += "." + pat[pj].key
			if joined == c.key {
				return matchAt(pat, pj+1, ch, ci+1)
			}
			if !strings.HasPrefix(c.key, joined+".") {
				break
			}
		}
	}
	return false
}
