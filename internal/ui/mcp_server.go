package ui

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sort"
	"strings"

	faberv1alpha1 "github.com/faberops/faber/api/v1alpha1"
	"github.com/faberops/faber/internal/operator/presets"
)

const (
	mcpProtocolVersion = "2025-03-26"
	mcpToolPrefix      = "faber_invoke_"

	rpcErrParse          = -32700
	rpcErrInvalidRequest = -32600
	rpcErrMethodNotFound = -32601
	rpcErrInvalidParams  = -32602
	rpcErrInternal       = -32603
)

type mcpRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type mcpResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Result  any             `json:"result,omitempty"`
	Error   *mcpRPCError    `json:"error,omitempty"`
}

type mcpRPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type mcpToolDescriptor struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
}

type mcpPolicyTool struct {
	toolName    string
	policy      faberv1alpha1.MaintenancePolicy
	ambiguousNS bool
}

func (s *Server) handleMCPMethodNotAllowed(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Allow", http.MethodPost)
	s.writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed, use POST for Streamable HTTP MCP"})
}

func (s *Server) handleMCP(w http.ResponseWriter, r *http.Request) {
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxAPIBodyBytes+1))
	if err != nil {
		s.writeMCPError(w, nil, rpcErrParse, "failed to read request body")
		return
	}
	if len(raw) > maxAPIBodyBytes {
		s.writeMCPError(w, nil, rpcErrInvalidRequest, "request body exceeds 1 MiB limit")
		return
	}

	var req mcpRequest
	if err := json.Unmarshal(bytes.TrimSpace(raw), &req); err != nil {
		s.writeMCPError(w, nil, rpcErrParse, "invalid JSON-RPC payload")
		return
	}
	if req.JSONRPC != "2.0" || strings.TrimSpace(req.Method) == "" {
		s.writeMCPError(w, req.ID, rpcErrInvalidRequest, "jsonrpc 2.0 and method are required")
		return
	}

	isNotification := len(bytes.TrimSpace(req.ID)) == 0

	switch req.Method {
	case "initialize":
		ver := strings.TrimSpace(s.version)
		if ver == "" {
			ver = "0.2.0"
		}
		var initParams struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		if len(bytes.TrimSpace(req.Params)) > 0 {
			if err := json.Unmarshal(req.Params, &initParams); err != nil {
				s.writeMCPError(w, req.ID, rpcErrInvalidParams, "invalid initialize params")
				return
			}
		}
		protoVer := mcpProtocolVersion
		if strings.TrimSpace(initParams.ProtocolVersion) != "" {
			protoVer = strings.TrimSpace(initParams.ProtocolVersion)
		}
		s.writeMCPResult(w, req.ID, map[string]any{
			"protocolVersion": protoVer,
			"capabilities": map[string]any{
				"tools": map[string]any{
					"listChanged": true,
				},
			},
			"serverInfo": map[string]any{
				"name":    "faber",
				"version": ver,
			},
		})

	case "notifications/initialized":
		w.WriteHeader(http.StatusAccepted)

	case "ping":
		if isNotification {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		s.writeMCPResult(w, req.ID, map[string]any{})

	case "tools/list":
		if code, msg := s.auth.authorizeRead(r.Context(), "list", "maintenancepolicies", "", ""); code != 0 {
			s.writeJSON(w, code, map[string]string{"error": msg})
			return
		}
		tools, err := s.listMCPPolicyTools(r.Context())
		if err != nil {
			s.logger.Error("mcp tools/list failed", slog.Any("error", err))
			s.writeMCPError(w, req.ID, rpcErrInternal, "failed to list MaintenancePolicies")
			return
		}
		descriptors := make([]mcpToolDescriptor, 0, len(tools))
		for _, pt := range tools {
			if expanded, _, err := presets.ResolvePolicy(r.Context(), s.k8sReader, &pt.policy); err == nil && expanded != nil {
				pt.policy = *expanded
			}
			descriptors = append(descriptors, buildMCPToolDescriptor(pt))
		}
		s.writeMCPResult(w, req.ID, map[string]any{
			"tools": descriptors,
		})

	case "tools/call":
		s.handleMCPToolsCall(w, r, req)

	default:
		if isNotification {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		s.writeMCPError(w, req.ID, rpcErrMethodNotFound, fmt.Sprintf("method %q not found", req.Method))
	}
}

func (s *Server) handleMCPToolsCall(w http.ResponseWriter, r *http.Request, req mcpRequest) {
	var params struct {
		Name      string         `json:"name"`
		Arguments map[string]any `json:"arguments"`
	}
	if len(bytes.TrimSpace(req.Params)) == 0 {
		s.writeMCPError(w, req.ID, rpcErrInvalidParams, "params object is required")
		return
	}
	if err := json.Unmarshal(req.Params, &params); err != nil {
		s.writeMCPError(w, req.ID, rpcErrInvalidParams, "invalid tools/call params")
		return
	}
	toolName := strings.TrimSpace(params.Name)
	if toolName == "" {
		s.writeMCPError(w, req.ID, rpcErrInvalidParams, "tool name is required")
		return
	}

	tools, err := s.listMCPPolicyTools(r.Context())
	if err != nil {
		s.logger.Error("mcp tools/call policy lookup failed", slog.Any("error", err))
		s.writeMCPError(w, req.ID, rpcErrInternal, "failed to list MaintenancePolicies")
		return
	}

	var matched *mcpPolicyTool
	for i := range tools {
		if tools[i].toolName == toolName {
			matched = &tools[i]
			break
		}
	}
	if matched == nil {
		s.writeMCPError(w, req.ID, rpcErrInvalidParams, fmt.Sprintf("unknown tool %q", toolName))
		return
	}

	invokeReq, err := buildInvokeRequestFromMCPArgs(&matched.policy, params.Arguments)
	if err != nil {
		s.writeMCPResult(w, req.ID, buildMCPErrorToolResult(map[string]any{"error": err.Error()}))
		return
	}
	if invokeReq.Namespace == "" {
		invokeReq.Namespace = matched.policy.Namespace
	}

	if code, msg := s.auth.authorizeMutation(r.Context(), "create", matched.policy.Namespace, ""); code != 0 {
		s.writeJSON(w, code, map[string]string{"error": msg})
		return
	}

	origin := parseRequestOrigin(r)
	actor := s.resolveRequestActor(r.Context())
	resp, status, errPayload := s.invokeResolvedPolicySync(r.Context(), &matched.policy, invokeReq, "mcp", origin, actor)
	if errPayload != nil {
		errPayload["httpStatus"] = status
		s.writeMCPResult(w, req.ID, buildMCPErrorToolResult(errPayload))
		return
	}

	isErr := resp.Phase == string(faberv1alpha1.RunPhaseFailed) || resp.Phase == string(faberv1alpha1.RunPhaseCancelled)
	text := marshalJSONOrEmpty(resp)
	s.writeMCPResult(w, req.ID, map[string]any{
		"content": []map[string]any{
			{
				"type": "text",
				"text": text,
			},
		},
		"structuredContent": resp,
		"isError":           isErr,
	})
}

func (s *Server) listMCPPolicyTools(ctx context.Context) ([]mcpPolicyTool, error) {
	if s.k8sReader == nil {
		return nil, nil
	}
	var items []faberv1alpha1.MaintenancePolicy
	if len(s.watchNamespaces) > 0 {
		for _, queryNS := range s.watchNamespaces {
			var list faberv1alpha1.MaintenancePolicyList
			if err := s.k8sReader.List(ctx, &list, listOptionsForNamespace(queryNS)...); err != nil {
				return nil, err
			}
			items = append(items, list.Items...)
		}
	} else {
		var list faberv1alpha1.MaintenancePolicyList
		if err := s.k8sReader.List(ctx, &list); err != nil {
			return nil, err
		}
		items = list.Items
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].Name != items[j].Name {
			return items[i].Name < items[j].Name
		}
		return items[i].Namespace < items[j].Namespace
	})

	sanitizedCounts := map[string]int{}
	for i := range items {
		sanitizedCounts[sanitizeIdentifier(items[i].Name)]++
	}

	out := make([]mcpPolicyTool, 0, len(items))
	for i := range items {
		pol := items[i]
		base := sanitizeIdentifier(pol.Name)
		toolName := mcpToolPrefix + base
		ambiguous := sanitizedCounts[base] > 1
		if ambiguous {
			toolName = mcpToolPrefix + sanitizeIdentifier(pol.Namespace) + "_" + base
		}
		out = append(out, mcpPolicyTool{
			toolName:    toolName,
			policy:      pol,
			ambiguousNS: ambiguous,
		})
	}
	return out, nil
}

func buildMCPToolDescriptor(pt mcpPolicyTool) mcpToolDescriptor {
	pol := &pt.policy
	if expanded, err := presets.ExpandPolicy(pol); err == nil && expanded != nil {
		pol = expanded
	}
	tier := "Tier 0 read-only"
	if pol.Spec.Tools.Sandbox != nil && pol.Spec.Tools.Sandbox.Enabled {
		tier = "Tier 1 sandbox"
	}
	repoLabel := "cluster-only"
	if repoName := strings.TrimSpace(pol.Spec.RepositoryRef.Name); repoName != "" {
		repoLabel = "repo " + repoName
	}
	desc := fmt.Sprintf("Invoke faber MaintenancePolicy %s/%s (%s, %s).", pol.Namespace, pol.Name, tier, repoLabel)
	if prompt := firstSentence(pol.Spec.SystemPrompt, 160); prompt != "" {
		desc += " " + prompt
	}

	return mcpToolDescriptor{
		Name:        pt.toolName,
		Description: desc,
		InputSchema: buildMCPToolInputSchema(pol),
	}
}

func buildMCPToolInputSchema(pol *faberv1alpha1.MaintenancePolicy) map[string]any {
	base := map[string]any{
		"type":       "object",
		"properties": map[string]any{},
	}
	if pol.Spec.InputSchema != nil && len(bytes.TrimSpace(pol.Spec.InputSchema.Raw)) > 0 {
		if parsed := parseOpenAPI31Schema(pol.Spec.InputSchema.Raw); parsed != nil {
			base = parsed
		}
	}
	if _, hasType := base["type"]; !hasType {
		base["type"] = "object"
	}
	props, ok := base["properties"].(map[string]any)
	if !ok || props == nil {
		props = map[string]any{}
		base["properties"] = props
	}
	if _, exists := props["dryRun"]; !exists {
		props["dryRun"] = map[string]any{
			"type":        "boolean",
			"description": "Run investigation, sandbox validation and diff gates without creating or updating a pull request.",
		}
	}
	if _, exists := props["dedupeKey"]; !exists {
		props["dedupeKey"] = map[string]any{
			"type":        "string",
			"description": "Optional deduplication key override. Omit to evaluate the policy CEL expression.",
		}
	}
	if _, exists := props["timeoutSeconds"]; !exists {
		props["timeoutSeconds"] = map[string]any{
			"type":        "integer",
			"minimum":     1,
			"maximum":     600,
			"description": "Optional synchronous wait timeout in seconds (capped at 600).",
		}
	}
	return base
}

func buildInvokeRequestFromMCPArgs(pol *faberv1alpha1.MaintenancePolicy, args map[string]any) (InvokeRequest, error) {
	schemaProps := extractSchemaPropertySet(pol)
	req := InvokeRequest{}
	inputMap := make(map[string]any, len(args))

	for k, v := range args {
		switch k {
		case "dryRun":
			if b, ok := v.(bool); ok {
				req.DryRun = b
			} else if v != nil {
				return InvokeRequest{}, fmt.Errorf("dryRun must be a boolean")
			}
			if schemaProps["dryRun"] {
				inputMap[k] = v
			}
		case "dedupeKey":
			if s, ok := v.(string); ok {
				req.DedupeKey = s
			} else if v != nil {
				return InvokeRequest{}, fmt.Errorf("dedupeKey must be a string")
			}
			if schemaProps["dedupeKey"] {
				inputMap[k] = v
			}
		case "timeoutSeconds":
			switch n := v.(type) {
			case float64:
				req.TimeoutSeconds = int(n)
			case int:
				req.TimeoutSeconds = n
			case nil:
			default:
				return InvokeRequest{}, fmt.Errorf("timeoutSeconds must be an integer")
			}
			if schemaProps["timeoutSeconds"] {
				inputMap[k] = v
			}
		case "namespace":
			if s, ok := v.(string); ok {
				req.Namespace = s
			} else if v != nil {
				return InvokeRequest{}, fmt.Errorf("namespace must be a string")
			}
			if schemaProps["namespace"] {
				inputMap[k] = v
			}
		default:
			inputMap[k] = v
		}
	}

	if len(inputMap) > 0 {
		raw, err := json.Marshal(inputMap)
		if err != nil {
			return InvokeRequest{}, fmt.Errorf("marshal tool input: %w", err)
		}
		req.Input = json.RawMessage(raw)
	}
	return req, nil
}

func extractSchemaPropertySet(pol *faberv1alpha1.MaintenancePolicy) map[string]bool {
	out := map[string]bool{}
	if pol == nil || pol.Spec.InputSchema == nil || len(bytes.TrimSpace(pol.Spec.InputSchema.Raw)) == 0 {
		return out
	}
	var parsed map[string]any
	if err := json.Unmarshal(pol.Spec.InputSchema.Raw, &parsed); err != nil {
		return out
	}
	if props, ok := parsed["properties"].(map[string]any); ok {
		for k := range props {
			out[k] = true
		}
	}
	return out
}

func buildMCPErrorToolResult(payload map[string]any) map[string]any {
	text := marshalJSONOrEmpty(payload)
	return map[string]any{
		"content": []map[string]any{
			{
				"type": "text",
				"text": text,
			},
		},
		"structuredContent": payload,
		"isError":           true,
	}
}

func (s *Server) writeMCPResult(w http.ResponseWriter, id json.RawMessage, result any) {
	s.writeJSON(w, http.StatusOK, mcpResponse{
		JSONRPC: "2.0",
		ID:      id,
		Result:  result,
	})
}

func (s *Server) writeMCPError(w http.ResponseWriter, id json.RawMessage, code int, msg string) {
	s.writeJSON(w, http.StatusOK, mcpResponse{
		JSONRPC: "2.0",
		ID:      id,
		Error: &mcpRPCError{
			Code:    code,
			Message: msg,
		},
	})
}

func firstSentence(raw string, maxLen int) string {
	s := strings.Join(strings.Fields(strings.TrimSpace(raw)), " ")
	if s == "" {
		return ""
	}
	if idx := strings.IndexByte(s, '.'); idx > 0 && idx < maxLen {
		return s[:idx+1]
	}
	if len(s) > maxLen {
		return strings.TrimSpace(s[:maxLen])
	}
	return s
}
