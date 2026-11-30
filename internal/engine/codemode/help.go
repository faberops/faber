package codemode

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/faberops/faber/internal/engine/llm"
)

type paramSchema struct {
	Name        string
	Type        string
	Description string
	Required    bool
	KeywordSafe bool
}

type parsedSchema struct {
	Params []paramSchema
}

func parseToolParams(raw json.RawMessage) parsedSchema {
	if len(raw) == 0 {
		return parsedSchema{}
	}
	var obj struct {
		Required   []string `json:"required"`
		Properties map[string]struct {
			Type        any    `json:"type"`
			Description string `json:"description"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(raw, &obj); err != nil || len(obj.Properties) == 0 {
		return parsedSchema{}
	}

	reqSet := make(map[string]bool, len(obj.Required))
	for _, r := range obj.Required {
		reqSet[r] = true
	}

	names := make([]string, 0, len(obj.Properties))
	for name := range obj.Properties {
		names = append(names, name)
	}
	sort.Slice(names, func(i, j int) bool {
		ri, rj := reqSet[names[i]], reqSet[names[j]]
		if ri != rj {
			return ri
		}
		return names[i] < names[j]
	})

	params := make([]paramSchema, 0, len(names))
	for _, name := range names {
		prop := obj.Properties[name]
		typeName := formatSchemaType(prop.Type)
		params = append(params, paramSchema{
			Name:        name,
			Type:        typeName,
			Description: strings.TrimSpace(prop.Description),
			Required:    reqSet[name],
			KeywordSafe: isValidStarlarkKwarg(name),
		})
	}
	return parsedSchema{Params: params}
}

func formatSchemaType(raw any) string {
	switch t := raw.(type) {
	case string:
		if t != "" {
			return t
		}
	case []any:
		parts := make([]string, 0, len(t))
		for _, item := range t {
			if s, ok := item.(string); ok && s != "" {
				parts = append(parts, s)
			}
		}
		if len(parts) > 0 {
			return strings.Join(parts, "|")
		}
	}
	return "any"
}

func isValidStarlarkKwarg(name string) bool {
	if name == "" || starlarkKeywords[name] {
		return false
	}
	for i, r := range name {
		isAlpha := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || r == '_'
		isDigit := r >= '0' && r <= '9'
		if i == 0 && !isAlpha {
			return false
		}
		if !isAlpha && !isDigit {
			return false
		}
	}
	return true
}

func formatSignature(bt *boundTool) string {
	ps := parseToolParams(bt.binding.Definition.Parameters)
	if len(ps.Params) == 0 {
		return bt.starlarkName + "(**kwargs)"
	}
	parts := make([]string, 0, len(ps.Params))
	for _, p := range ps.Params {
		opt := ""
		if !p.Required {
			opt = "?"
		}
		parts = append(parts, fmt.Sprintf("%s%s: %s", p.Name, opt, p.Type))
	}
	return fmt.Sprintf("%s(%s)", bt.starlarkName, strings.Join(parts, ", "))
}

func formatToolDetail(bt *boundTool) string {
	var b strings.Builder
	b.WriteString(formatSignature(bt))
	b.WriteByte('\n')
	desc := strings.TrimSpace(bt.binding.Definition.Description)
	if desc != "" {
		b.WriteString("  ")
		b.WriteString(desc)
		b.WriteByte('\n')
	}
	ps := parseToolParams(bt.binding.Definition.Parameters)
	var reserved []string
	for _, p := range ps.Params {
		reqLabel := "optional"
		if p.Required {
			reqLabel = "required"
		}
		if !p.KeywordSafe {
			reserved = append(reserved, p.Name)
		}
		fmt.Fprintf(&b, "  - %s (%s, %s)", p.Name, p.Type, reqLabel)
		if p.Description != "" {
			b.WriteString(": ")
			b.WriteString(p.Description)
		}
		b.WriteByte('\n')
	}
	if len(reserved) > 0 {
		fmt.Fprintf(&b, "  Note: pass reserved/special keys (%s) via dict arg or **{%q: value}\n",
			strings.Join(reserved, ", "), reserved[0])
	}
	return strings.TrimRight(b.String(), "\n")
}

func firstSentence(s string, maxLen int) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	if idx := strings.IndexByte(s, '\n'); idx >= 0 {
		s = strings.TrimSpace(s[:idx])
	}
	if len(s) > maxLen {
		return strings.TrimSpace(s[:maxLen])
	}
	return s
}

func (rt *Runtime) formatHelp(topic string) string {
	topic = strings.TrimSpace(topic)
	if topic == "" {
		return rt.formatHelpOverview()
	}

	// Exact tool match (by starlarkName or raw tool name).
	for _, bt := range rt.bound {
		if bt.starlarkName == topic || bt.binding.Definition.Name == topic {
			return formatToolDetail(bt)
		}
	}

	// Namespace match (exact namespace such as "k8s", "oci", "http", or
	// "mcp.prometheus", or parent prefix such as "mcp").
	matches := make([]*boundTool, 0)
	for _, bt := range rt.bound {
		if bt.namespace == topic || bt.topModule == topic {
			matches = append(matches, bt)
		}
	}
	if len(matches) > 0 {
		var b strings.Builder
		fmt.Fprintf(&b, "Namespace %s (%d tools):\n\n", topic, len(matches))
		for i, bt := range matches {
			if i > 0 {
				b.WriteString("\n\n")
			}
			b.WriteString(formatToolDetail(bt))
		}
		return b.String()
	}

	available := rt.namespaceNames()
	if len(available) == 0 {
		return fmt.Sprintf("Unknown help topic %q. No tool namespaces are registered.", topic)
	}
	return fmt.Sprintf("Unknown help topic %q. Available namespaces: %s", topic, strings.Join(available, ", "))
}

func (rt *Runtime) formatHelpOverview() string {
	var b strings.Builder
	b.WriteString("Hermetic Starlark Code Mode\n")
	b.WriteString("Built-ins:\n")
	b.WriteString("  result(val)            Record final JSON-serializable output (required)\n")
	b.WriteString("  help(topic=\"\")         Inspect namespaces, signatures, and parameters\n")
	b.WriteString("  call(fn, **kwargs)     Build a declarative tool call for batch()\n")
	b.WriteString("  batch(calls)           Run tool call descriptors concurrently in order\n")
	b.WriteString("  json.encode(v)         Encode a Starlark value to a JSON string\n")
	b.WriteString("  json.decode(s)         Decode a JSON string to Starlark values\n")

	nsList := rt.namespaceNames()
	if len(nsList) == 0 {
		b.WriteString("\nNo tool namespaces are registered.")
		return b.String()
	}

	b.WriteString("\nNamespaces:\n")
	for _, ns := range nsList {
		tools := rt.toolsInNamespace(ns)
		names := make([]string, 0, len(tools))
		for _, bt := range tools {
			names = append(names, bt.starlarkName)
		}
		fmt.Fprintf(&b, "  %s: %s\n", ns, strings.Join(names, ", "))
		for _, bt := range tools {
			summary := firstSentence(bt.binding.Definition.Description, 96)
			if summary != "" {
				fmt.Fprintf(&b, "    - %s: %s\n", bt.starlarkName, summary)
			}
		}
	}
	b.WriteString("\nCall help(\"<namespace>\") or help(\"<namespace>.<tool>\") for exact signatures and parameters.")
	return b.String()
}

// ToolDefinition returns the llm.ToolDefinition for the run_script tool,
// embedding a concise deterministic summary of available namespaces and limits.
func (rt *Runtime) ToolDefinition() llm.ToolDefinition {
	var desc strings.Builder
	desc.WriteString("Execute a hermetic read-only Starlark script to compose multiple read-only tools, filter large results in memory, and return compact JSON via result(val). ")
	desc.WriteString("No filesystem, network, load(), while loops, or recursion are permitted. ")
	desc.WriteString("Call result(help()) or result(help(\"<namespace>\")) to inspect exact tool signatures and parameter descriptions. ")
	desc.WriteString("Use batch([call(fn, **kwargs), ...]) to run independent read-only tool calls concurrently in deterministic order.\n")

	nsList := rt.namespaceNames()
	if len(nsList) > 0 {
		desc.WriteString("Available namespaces:\n")
		for _, ns := range nsList {
			tools := rt.toolsInNamespace(ns)
			attrs := make([]string, 0, len(tools))
			for _, bt := range tools {
				attrs = append(attrs, bt.starlarkName)
			}
			fmt.Fprintf(&desc, "- %s: %s\n", ns, strings.Join(attrs, ", "))
		}
	}
	fmt.Fprintf(&desc, "Budgets: maxSteps=%d, timeout=%s, maxToolCalls=%d, maxOutputBytes=%d, maxBatchConcurrency=%d.",
		rt.cfg.MaxSteps, rt.cfg.Timeout, rt.cfg.MaxToolCalls, rt.cfg.MaxOutputBytes, rt.cfg.MaxBatchConcurrency)

	return llm.ToolDefinition{
		Name:        ToolNameRunScript,
		Description: desc.String(),
		Parameters: json.RawMessage(`{
			"type": "object",
			"required": ["script"],
			"additionalProperties": false,
			"properties": {
				"script": {
					"type": "string",
					"description": "Hermetic Starlark script to execute. Must call result(val) with JSON-serializable output."
				},
				"description": {
					"type": "string",
					"description": "Optional brief description of what this script investigates."
				}
			}
		}`),
	}
}
