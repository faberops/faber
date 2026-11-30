package codemode

import (
	"fmt"
	"sort"
	"strings"
)

var hardDeniedTools = map[string]bool{
	"submit_result":       true,
	ToolNameRunScript:     true,
	"sandbox_write_file":  true,
	"sandbox_delete_file": true,
	"sandbox_run_cmd":     true,
	"k8s_apply":           true,
	"k8s_patch":           true,
	"k8s_delete":          true,
	"k8s_exec":            true,
	"k8s_scale":           true,
	"k8s_rollout_restart": true,
	"http_post":           true,
	"http_put":            true,
	"http_patch":          true,
	"http_delete":         true,
}

var defaultDeniedPrefixes = []string{
	"sandbox_",
}

var starlarkKeywords = map[string]bool{
	"and":      true,
	"as":       true,
	"assert":   true,
	"break":    true,
	"class":    true,
	"continue": true,
	"def":      true,
	"del":      true,
	"elif":     true,
	"else":     true,
	"except":   true,
	"finally":  true,
	"for":      true,
	"from":     true,
	"global":   true,
	"if":       true,
	"import":   true,
	"in":       true,
	"is":       true,
	"lambda":   true,
	"load":     true,
	"nonlocal": true,
	"not":      true,
	"or":       true,
	"pass":     true,
	"raise":    true,
	"return":   true,
	"try":      true,
	"while":    true,
	"with":     true,
	"yield":    true,
}

type boundTool struct {
	binding      ToolBinding
	namespace    string // e.g. "k8s", "mcp.prometheus", "oci", "http", "tools"
	topModule    string // e.g. "k8s", "mcp", "oci", "http", "tools"
	subModule    string // e.g. "prometheus" for mcp.prometheus, else ""
	attrName     string // e.g. "list", "query", "fetch"
	starlarkName string // e.g. "k8s.list", "mcp.prometheus.query", "http.fetch"
}

func isToolAllowed(name string, allowSet, denySet map[string]bool) bool {
	if name == "" || hardDeniedTools[name] || denySet[name] {
		return false
	}
	if len(allowSet) > 0 {
		return allowSet[name]
	}
	for _, prefix := range defaultDeniedPrefixes {
		if strings.HasPrefix(name, prefix) {
			return false
		}
	}
	return true
}

func buildBoundTools(cfg Config, bindings []ToolBinding) []*boundTool {
	allowSet := make(map[string]bool, len(cfg.AllowedTools))
	for _, name := range cfg.AllowedTools {
		trimmed := strings.TrimSpace(name)
		if trimmed != "" {
			allowSet[trimmed] = true
		}
	}
	denySet := make(map[string]bool, len(cfg.DeniedTools))
	for _, name := range cfg.DeniedTools {
		trimmed := strings.TrimSpace(name)
		if trimmed != "" {
			denySet[trimmed] = true
		}
	}

	sorted := make([]ToolBinding, 0, len(bindings))
	for _, b := range bindings {
		if b.Execute == nil || !isToolAllowed(b.Definition.Name, allowSet, denySet) {
			continue
		}
		sorted = append(sorted, b)
	}
	sort.Slice(sorted, func(i, j int) bool {
		return sorted[i].Definition.Name < sorted[j].Definition.Name
	})

	usedFull := make(map[string]bool, len(sorted))
	out := make([]*boundTool, 0, len(sorted))
	for _, b := range sorted {
		top, sub, attr := mapToolNamespace(b)
		ns := top
		if sub != "" {
			ns = top + "." + sub
		}
		candidateAttr := attr
		fullName := ns + "." + candidateAttr
		for suffix := 2; usedFull[fullName]; suffix++ {
			candidateAttr = fmt.Sprintf("%s_%d", attr, suffix)
			fullName = ns + "." + candidateAttr
		}
		usedFull[fullName] = true
		out = append(out, &boundTool{
			binding:      b,
			namespace:    ns,
			topModule:    top,
			subModule:    sub,
			attrName:     candidateAttr,
			starlarkName: fullName,
		})
	}

	sort.Slice(out, func(i, j int) bool {
		return out[i].starlarkName < out[j].starlarkName
	})
	return out
}

func mapToolNamespace(b ToolBinding) (top, sub, attr string) {
	name := b.Definition.Name

	if b.MCPServer != "" && b.MCPTool != "" {
		return "mcp", toStarlarkIdent(b.MCPServer), toStarlarkIdent(b.MCPTool)
	}

	switch name {
	case "k8s_list":
		return "k8s", "", "list"
	case "k8s_get":
		return "k8s", "", "get"
	case "k8s_pod_logs":
		return "k8s", "", "logs"
	case "k8s_events":
		return "k8s", "", "events"
	}

	if rest, ok := strings.CutPrefix(name, "k8s_"); ok && rest != "" {
		return "k8s", "", toStarlarkIdent(rest)
	}

	if rest, ok := strings.CutPrefix(name, "mcp_"); ok && rest != "" {
		if srv, tool, found := strings.Cut(rest, "_"); found && srv != "" && tool != "" {
			return "mcp", toStarlarkIdent(srv), toStarlarkIdent(tool)
		}
	}

	if rest, ok := strings.CutPrefix(name, "oci_"); ok && rest != "" {
		return "oci", "", toStarlarkIdent(rest)
	}

	if rest, ok := strings.CutPrefix(name, "http_"); ok && rest != "" {
		return "http", "", toStarlarkIdent(rest)
	}

	return "tools", "", toStarlarkIdent(name)
}

func toStarlarkIdent(raw string) string {
	var b strings.Builder
	b.Grow(len(raw))
	for i, r := range raw {
		isAlpha := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || r == '_'
		isDigit := r >= '0' && r <= '9'
		switch {
		case isAlpha:
			b.WriteRune(r)
		case isDigit:
			if i == 0 {
				b.WriteByte('_')
			}
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	ident := b.String()
	if ident == "" {
		return "tool"
	}
	if starlarkKeywords[ident] {
		return ident + "_"
	}
	return ident
}
