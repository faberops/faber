package ui

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"sort"
	"strings"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
)

const openAPIDefaultServerURL = "https://faber.example.com"

type openAPIAutomationEntry struct {
	auto     faberv1beta1.Automation
	playbook *faberv1beta1.Playbook
}

func credentialProbeOperation(id, tag string) map[string]any {
	errorSchema := map[string]any{"$ref": "#/components/schemas/ErrorResponse"}
	return map[string]any{"post": map[string]any{
		"operationId": id,
		"summary":     "Check configured credentials against provider metadata",
		"description": "Requires OIDC or Kubernetes authentication. Does not update resource readiness.",
		"tags":        []string{tag},
		"parameters": []map[string]any{
			pathParam("name", "Resource name"),
			queryParam("namespace", "Resource namespace. Omit only when the controller watches exactly one namespace.", "string"),
		},
		"responses": map[string]any{
			"200": jsonResponse("Sanitized probe result", map[string]any{
				"type": "object",
				"properties": map[string]any{
					"status":  map[string]any{"type": "string", "enum": []string{"ok", "fail", "skipped"}},
					"message": map[string]any{"type": "string"},
				},
			}),
			"400": jsonResponse("Missing or invalid name or namespace", errorSchema),
			"401": jsonResponse("Unauthenticated", errorSchema),
			"403": jsonResponse("Live probes disabled or access denied", errorSchema),
			"404": jsonResponse("Resource not found", errorSchema),
			"429": jsonResponse("Probe rate limit reached", errorSchema),
			"503": jsonResponse("Kubernetes resource access unavailable", errorSchema),
		},
	}}
}

func (s *Server) handleOpenAPI(w http.ResponseWriter, r *http.Request) {
	targetNS, code, msg := s.authorizeAndResolveListNamespaces(r.Context(), "automations", "")
	if code != 0 {
		s.writeJSON(w, code, map[string]string{"error": msg})
		return
	}
	var entries []openAPIAutomationEntry
	if s.k8sReader != nil {
		for _, queryNS := range targetNS {
			var list faberv1beta1.AutomationList
			if err := s.k8sReader.List(r.Context(), &list, listOptionsForNamespace(queryNS)...); err != nil {
				s.logger.Warn("list Automations for openapi.json failed", slog.String("namespace", queryNS), slog.Any("error", err))
				continue
			}
			for i := range list.Items {
				auto := list.Items[i]
				pb := s.resolvePlaybookForAutomation(r.Context(), &auto)
				entries = append(entries, openAPIAutomationEntry{auto: auto, playbook: pb})
			}
		}
	}

	doc := s.buildOpenAPIDocument(entries)
	w.Header().Set("Cache-Control", "no-cache")
	s.writeJSON(w, http.StatusOK, doc)
}

func (s *Server) buildOpenAPIDocument(entries []openAPIAutomationEntry) map[string]any {
	ver := strings.TrimSpace(s.version)
	if ver == "" {
		ver = "0.2.0"
	}

	paths := map[string]any{
		"/api/v1/health": map[string]any{
			"get": map[string]any{
				"operationId": "getHealth",
				"summary":     "Check control plane and SQLite store health",
				"tags":        []string{"System"},
				"responses": map[string]any{
					"200": jsonResponse("Healthy", map[string]any{"$ref": "#/components/schemas/HealthResponse"}),
					"503": jsonResponse("Degraded", map[string]any{"$ref": "#/components/schemas/HealthResponse"}),
				},
			},
		},
		"/api/v1/whoami": map[string]any{
			"get": map[string]any{
				"operationId": "getWhoAmI",
				"summary":     "Return the active auth mode and verified caller principal",
				"tags":        []string{"System", "Auth"},
				"responses": map[string]any{
					"200": jsonResponse("Caller identity", map[string]any{"$ref": "#/components/schemas/WhoAmIResponse"}),
					"401": jsonResponse("Unauthorized", map[string]any{"$ref": "#/components/schemas/ErrorResponse"}),
				},
			},
		},
		"/api/v1/audit": map[string]any{
			"get": map[string]any{
				"operationId": "exportAudit",
				"summary":     "Query or stream immutable governance and lifecycle audit records",
				"tags":        []string{"Audit"},
				"parameters": []map[string]any{
					queryParam("policy", "Filter by MaintenancePolicy name", "string"),
					queryParam("namespace", "Filter by Kubernetes namespace", "string"),
					queryParam("eventType", "Filter by audit event type", "string"),
					queryParam("since", "Relative window (24h, 7d) or RFC3339 timestamp", "string"),
					queryParam("limit", "Maximum audit events to return (1 to 5000)", "integer"),
					queryParam("format", "Output format (json or jsonl)", "string"),
				},
				"responses": map[string]any{
					"200": map[string]any{
						"description": "Audit records as JSON envelope or newline-delimited JSON",
						"content": map[string]any{
							"application/json":     map[string]any{"schema": map[string]any{"$ref": "#/components/schemas/AuditListResponse"}},
							"application/x-ndjson": map[string]any{"schema": map[string]any{"type": "string"}},
						},
					},
					"400": jsonResponse("Invalid query parameter", map[string]any{"$ref": "#/components/schemas/ErrorResponse"}),
				},
			},
		},
		"/api/v1/overview": map[string]any{
			"get": map[string]any{
				"operationId": "getOverview",
				"summary":     "Get fleet KPIs, spend, cache hit ratio and per-policy health",
				"tags":        []string{"Dashboard"},
				"responses": map[string]any{
					"200": jsonResponse("Fleet overview statistics", map[string]any{"type": "object"}),
				},
			},
		},
		"/api/v1/runs": map[string]any{
			"get": map[string]any{
				"operationId": "listRuns",
				"summary":     "List stored RemediationRun records",
				"tags":        []string{"Runs"},
				"parameters": []map[string]any{
					queryParam("namespace", "Filter by Kubernetes namespace", "string"),
					queryParam("policy", "Filter by MaintenancePolicy name", "string"),
					queryParam("phase", "Filter by run phase", "string"),
					queryParam("tier", "Filter by execution tier (0 or 1)", "integer"),
					queryParam("prState", "Filter by pull request state", "string"),
					queryParam("dedupeKey", "Filter by exact deduplication key", "string"),
					queryParam("since", "Relative window (24h, 7d, 30d) or RFC3339 timestamp", "string"),
					queryParam("limit", "Maximum rows to return (1 to 500)", "integer"),
					queryParam("offset", "Row offset for pagination", "integer"),
				},
				"responses": map[string]any{
					"200": jsonResponse("Run list", map[string]any{
						"type": "object",
						"properties": map[string]any{
							"items": map[string]any{"type": "array", "items": map[string]any{"type": "object", "description": "Store run joined with optional trustDecision, evidence and verification from its AutomationRun status"}},
							"count": map[string]any{"type": "integer"},
						},
					}),
					"400": jsonResponse("Invalid query parameter", map[string]any{"$ref": "#/components/schemas/ErrorResponse"}),
				},
			},
		},
		"/api/v1/runs/{id}": map[string]any{
			"get": map[string]any{
				"operationId": "getRun",
				"summary":     "Get a run with its step timeline, artifact metadata and optional approval state",
				"tags":        []string{"Runs"},
				"parameters":  []map[string]any{pathParam("id", "Store run UUID")},
				"responses": map[string]any{
					"200": jsonResponse("Run detail", map[string]any{
						"type": "object",
						"properties": map[string]any{
							"run":           map[string]any{"type": "object"},
							"steps":         map[string]any{"type": "array", "items": map[string]any{"type": "object"}},
							"artifacts":     map[string]any{"type": "array", "items": map[string]any{"type": "object"}},
							"approval":      map[string]any{"$ref": "#/components/schemas/RunApprovalView"},
							"trustDecision": map[string]any{"type": "object", "description": "AutomationRun status.trustDecision when the CR still exists"},
							"evidence":      map[string]any{"type": "object", "description": "AutomationRun status.evidence with the sandbox verdictDigest, egress audit and dry-run result"},
							"verification":  map[string]any{"type": "object", "description": "AutomationRun status.verification post-merge outcome"},
							"actionResults": map[string]any{"type": "array", "items": map[string]any{"type": "object"}},
						},
						"required": []string{"run", "steps", "artifacts"},
					}),
					"404": jsonResponse("Run not found", map[string]any{"$ref": "#/components/schemas/ErrorResponse"}),
				},
			},
		},
		"/api/v1/runs/{id}/cancel": map[string]any{
			"post": map[string]any{
				"operationId": "cancelRun",
				"summary":     "Request cooperative cancellation of an active or queued RemediationRun",
				"tags":        []string{"Runs"},
				"parameters":  []map[string]any{pathParam("id", "Store run UUID")},
				"responses": map[string]any{
					"200": jsonResponse("Cancellation accepted", map[string]any{"$ref": "#/components/schemas/CancelRunResponse"}),
					"404": jsonResponse("Run not found", map[string]any{"$ref": "#/components/schemas/ErrorResponse"}),
					"409": jsonResponse("Run already in terminal phase", map[string]any{"$ref": "#/components/schemas/ErrorResponse"}),
				},
			},
		},
		"/api/v1/runs/{id}/retry": map[string]any{
			"post": map[string]any{
				"operationId": "retryRun",
				"summary":     "Start a new AutomationRun from the same trigger and Automation as a terminal run",
				"tags":        []string{"Runs"},
				"parameters":  []map[string]any{pathParam("id", "Store run UUID")},
				"responses": map[string]any{
					"201": jsonResponse("Retry run created", map[string]any{"$ref": "#/components/schemas/TriggerRunResponse"}),
					"403": jsonResponse("Forbidden by policy ACL or read-only mode", map[string]any{"$ref": "#/components/schemas/ErrorResponse"}),
					"404": jsonResponse("Run or Automation not found", map[string]any{"$ref": "#/components/schemas/ErrorResponse"}),
					"409": jsonResponse("Run is not in a terminal phase", map[string]any{"$ref": "#/components/schemas/ErrorResponse"}),
				},
			},
		},
		"/api/v1/runs/{id}/approve": map[string]any{
			"post": map[string]any{
				"operationId": "approveRun",
				"summary":     "Approve a WaitingApproval RemediationRun and resume route execution from its checkpoint",
				"tags":        []string{"Runs", "Approvals"},
				"parameters":  []map[string]any{pathParam("id", "Store run UUID")},
				"requestBody": map[string]any{
					"required": false,
					"content": map[string]any{
						"application/json": map[string]any{
							"schema": map[string]any{"$ref": "#/components/schemas/ApprovalDecisionRequest"},
						},
					},
				},
				"responses": map[string]any{
					"200": jsonResponse("Approval recorded", map[string]any{"$ref": "#/components/schemas/ApprovalDecisionResponse"}),
					"400": jsonResponse("Invalid JSON body", map[string]any{"$ref": "#/components/schemas/ErrorResponse"}),
					"404": jsonResponse("Run not found", map[string]any{"$ref": "#/components/schemas/ErrorResponse"}),
					"409": jsonResponse("Run is not awaiting approval or already decided", map[string]any{"$ref": "#/components/schemas/ErrorResponse"}),
				},
			},
		},
		"/api/v1/runs/{id}/reject": map[string]any{
			"post": map[string]any{
				"operationId": "rejectRun",
				"summary":     "Reject a WaitingApproval RemediationRun and record Layer 3 lesson feedback",
				"tags":        []string{"Runs", "Approvals"},
				"parameters":  []map[string]any{pathParam("id", "Store run UUID")},
				"requestBody": map[string]any{
					"required": false,
					"content": map[string]any{
						"application/json": map[string]any{
							"schema": map[string]any{"$ref": "#/components/schemas/ApprovalDecisionRequest"},
						},
					},
				},
				"responses": map[string]any{
					"200": jsonResponse("Rejection recorded", map[string]any{"$ref": "#/components/schemas/ApprovalDecisionResponse"}),
					"400": jsonResponse("Invalid JSON body", map[string]any{"$ref": "#/components/schemas/ErrorResponse"}),
					"404": jsonResponse("Run not found", map[string]any{"$ref": "#/components/schemas/ErrorResponse"}),
					"409": jsonResponse("Run is not awaiting approval or already decided", map[string]any{"$ref": "#/components/schemas/ErrorResponse"}),
				},
			},
		},
		"/api/v1/artifacts/{id}": map[string]any{
			"get": map[string]any{
				"operationId": "getArtifact",
				"summary":     "Fetch a decompressed run artifact blob",
				"tags":        []string{"Artifacts"},
				"parameters": []map[string]any{
					pathParam("id", "Artifact UUID"),
					queryParam("download", "Set to 1 to force Content-Disposition attachment", "string"),
				},
				"responses": map[string]any{
					"200": map[string]any{
						"description": "Raw artifact content",
						"content": map[string]any{
							"text/plain": map[string]any{"schema": map[string]any{"type": "string"}},
						},
					},
					"404": jsonResponse("Artifact not found", map[string]any{"$ref": "#/components/schemas/ErrorResponse"}),
				},
			},
		},
		"/api/v1/policies": map[string]any{
			"get": map[string]any{
				"operationId": "listPolicies",
				"summary":     "List MaintenancePolicy resources",
				"tags":        []string{"Policies"},
				"parameters":  []map[string]any{queryParam("namespace", "Optional namespace filter", "string")},
				"responses": map[string]any{
					"200": jsonResponse("Policy list", map[string]any{"type": "object"}),
					"503": jsonResponse("Kubernetes reader unavailable", map[string]any{"$ref": "#/components/schemas/ErrorResponse"}),
				},
			},
		},
		"/api/v1/catalog": map[string]any{
			"get": map[string]any{
				"operationId": "listCatalog",
				"summary":     "Search merged embedded and configured OCI/local catalog packs with source sync status",
				"tags":        []string{"Catalog"},
				"parameters": []map[string]any{
					queryParam("category", "Optional pack category filter (playbooks, connectors, signatures, validators)", "string"),
					queryParam("q", "Optional free-text search query across pack id, title, description, and tags", "string"),
					queryParam("tag", "Optional case-insensitive tag filter", "string"),
					queryParam("tier", "Optional maturity tier filter (verified, community, experimental)", "string"),
					queryParam("source", "Optional catalog source name filter", "string"),
					queryParam("refresh", "Force refresh of all configured catalog sources before returning results", "boolean"),
				},
				"responses": map[string]any{
					"200": jsonResponse("Merged catalog packs and source statuses", map[string]any{"$ref": "#/components/schemas/CatalogListResponse"}),
					"400": jsonResponse("Invalid filter or refresh query parameter", map[string]any{"$ref": "#/components/schemas/ErrorResponse"}),
					"502": jsonResponse("Catalog sources failed to load", map[string]any{"$ref": "#/components/schemas/ErrorResponse"}),
				},
			},
		},
		"/api/v1/catalog/{category}/{name}": map[string]any{
			"get": map[string]any{
				"operationId": "getCatalogPack",
				"summary":     "Fetch full catalog pack detail including parameters, required RBAC, required secrets, and template preview",
				"tags":        []string{"Catalog"},
				"parameters": []map[string]any{
					pathParam("category", "Catalog pack category (playbooks, connectors, signatures, validators)"),
					pathParam("name", "Catalog pack name"),
					queryParam("source", "Optional configured source name filter", "string"),
				},
				"responses": map[string]any{
					"200": jsonResponse("Catalog pack detail", map[string]any{"$ref": "#/components/schemas/CatalogPackDetailResponse"}),
					"400": jsonResponse("Invalid category or pack name", map[string]any{"$ref": "#/components/schemas/ErrorResponse"}),
					"404": jsonResponse("Catalog pack not found", map[string]any{"$ref": "#/components/schemas/ErrorResponse"}),
				},
			},
		},
		"/api/v1/catalog/render": map[string]any{
			"post": map[string]any{
				"operationId": "renderCatalogPack",
				"summary":     "Pure read-only render of a catalog pack into provenance-pinned GitOps YAML and RBAC delta (works in uiReadOnly mode)",
				"tags":        []string{"Catalog"},
				"requestBody": map[string]any{
					"required": true,
					"content": map[string]any{
						"application/json": map[string]any{
							"schema": map[string]any{"$ref": "#/components/schemas/CatalogRenderRequest"},
						},
					},
				},
				"responses": map[string]any{
					"200": jsonResponse("Rendered GitOps YAML with provenance header and RBAC delta", map[string]any{"$ref": "#/components/schemas/CatalogRenderResponse"}),
					"400": jsonResponse("Invalid request payload or parameter validation error", map[string]any{"$ref": "#/components/schemas/ErrorResponse"}),
					"404": jsonResponse("Catalog pack not found", map[string]any{"$ref": "#/components/schemas/ErrorResponse"}),
				},
			},
		},
		"/api/v1/policies/{name}/runs": map[string]any{
			"post": map[string]any{
				"operationId": "triggerPolicyRun",
				"summary":     "Trigger a RemediationRun asynchronously from Proba, faberctl or the API",
				"tags":        []string{"Policies"},
				"parameters":  []map[string]any{pathParam("name", "MaintenancePolicy name")},
				"requestBody": map[string]any{
					"required": false,
					"content": map[string]any{
						"application/json": map[string]any{
							"schema": map[string]any{"$ref": "#/components/schemas/TriggerRunRequest"},
						},
					},
				},
				"responses": map[string]any{
					"201": jsonResponse("RemediationRun created", map[string]any{"$ref": "#/components/schemas/TriggerRunResponse"}),
					"400": jsonResponse("Invalid JSON or input schema mismatch", map[string]any{"$ref": "#/components/schemas/ErrorResponse"}),
					"404": jsonResponse("Policy not found", map[string]any{"$ref": "#/components/schemas/ErrorResponse"}),
					"409": jsonResponse("Policy name ambiguous across namespaces", map[string]any{"$ref": "#/components/schemas/ErrorResponse"}),
				},
			},
		},
		"/api/v1/policies/{name}/circuit/reset": map[string]any{
			"post": map[string]any{
				"operationId": "resetPolicyCircuit",
				"summary":     "Reset an open Automation circuit breaker",
				"tags":        []string{"Policies"},
				"parameters": []map[string]any{
					pathParam("name", "Automation name"),
					queryParam("namespace", "Optional Automation namespace", "string"),
				},
				"requestBody": map[string]any{
					"required": false,
					"content": map[string]any{
						"application/json": map[string]any{
							"schema": map[string]any{"$ref": "#/components/schemas/ResetCircuitRequest"},
						},
					},
				},
				"responses": map[string]any{
					"200": jsonResponse("Circuit breaker reset", map[string]any{"$ref": "#/components/schemas/ResetCircuitResponse"}),
					"403": jsonResponse("Forbidden in read-only mode or missing permission", map[string]any{"$ref": "#/components/schemas/ErrorResponse"}),
					"404": jsonResponse("Automation not found", map[string]any{"$ref": "#/components/schemas/ErrorResponse"}),
					"409": jsonResponse("Automation name ambiguous across namespaces", map[string]any{"$ref": "#/components/schemas/ErrorResponse"}),
				},
			},
		},
		"/api/v1/automations/{name}/circuit/reset": map[string]any{
			"post": map[string]any{
				"operationId": "resetAutomationCircuit",
				"summary":     "Reset an open Automation circuit breaker",
				"tags":        []string{"Policies"},
				"parameters": []map[string]any{
					pathParam("name", "Automation name"),
					queryParam("namespace", "Optional Automation namespace", "string"),
				},
				"requestBody": map[string]any{
					"required": false,
					"content": map[string]any{
						"application/json": map[string]any{
							"schema": map[string]any{"$ref": "#/components/schemas/ResetCircuitRequest"},
						},
					},
				},
				"responses": map[string]any{
					"200": jsonResponse("Circuit breaker reset", map[string]any{"$ref": "#/components/schemas/ResetCircuitResponse"}),
					"403": jsonResponse("Forbidden in read-only mode or missing permission", map[string]any{"$ref": "#/components/schemas/ErrorResponse"}),
					"404": jsonResponse("Automation not found", map[string]any{"$ref": "#/components/schemas/ErrorResponse"}),
					"409": jsonResponse("Automation name ambiguous across namespaces", map[string]any{"$ref": "#/components/schemas/ErrorResponse"}),
				},
			},
		},
		"/api/v1/automations/{name}/trust/promote": map[string]any{
			"post": map[string]any{
				"operationId": "promoteAutomationTrust",
				"summary":     "Promote earned trust for an Automation within Playbook and TrustPolicy ceilings",
				"tags":        []string{"Policies"},
				"parameters": []map[string]any{
					pathParam("name", "Automation name"),
					queryParam("namespace", "Optional Automation namespace", "string"),
				},
				"requestBody": map[string]any{
					"required": false,
					"content": map[string]any{
						"application/json": map[string]any{
							"schema": map[string]any{"$ref": "#/components/schemas/PromoteTrustRequest"},
						},
					},
				},
				"responses": map[string]any{
					"200": jsonResponse("Earned trust promoted", map[string]any{"$ref": "#/components/schemas/PromoteTrustResponse"}),
					"400": jsonResponse("Invalid target trust level", map[string]any{"$ref": "#/components/schemas/ErrorResponse"}),
					"403": jsonResponse("Forbidden in read-only mode or missing permission", map[string]any{"$ref": "#/components/schemas/ErrorResponse"}),
					"404": jsonResponse("Automation or action not found", map[string]any{"$ref": "#/components/schemas/ErrorResponse"}),
					"409": jsonResponse("Promotion blocked by Playbook verification, TrustPolicy ceiling, or kill switch", map[string]any{"$ref": "#/components/schemas/ErrorResponse"}),
				},
			},
		},
		"/api/v1/repositories": map[string]any{
			"get": map[string]any{
				"operationId": "listRepositories",
				"summary":     "List Repository resources with effective guardrails",
				"tags":        []string{"Repositories"},
				"parameters":  []map[string]any{queryParam("namespace", "Optional namespace filter", "string")},
				"responses": map[string]any{
					"200": jsonResponse("Repository list", map[string]any{"type": "object"}),
					"503": jsonResponse("Kubernetes reader unavailable", map[string]any{"$ref": "#/components/schemas/ErrorResponse"}),
				},
			},
		},
		"/api/v1/connectors": map[string]any{
			"get": map[string]any{
				"operationId": "listConnectors",
				"summary":     "List Connector resources",
				"tags":        []string{"Connectors"},
				"parameters":  []map[string]any{queryParam("namespace", "Optional namespace filter", "string")},
				"responses": map[string]any{
					"200": jsonResponse("Connector list", map[string]any{"$ref": "#/components/schemas/ConnectorListResponse"}),
					"503": jsonResponse("Kubernetes reader unavailable", map[string]any{"$ref": "#/components/schemas/ErrorResponse"}),
				},
			},
		},
		"/api/v1/connectors/{name}/probe":   credentialProbeOperation("probeConnector", "Connectors"),
		"/api/v1/repositories/{name}/probe": credentialProbeOperation("probeRepository", "Repositories"),
		"/api/v1/playbooks": map[string]any{
			"get": map[string]any{
				"operationId": "listPlaybooks",
				"summary":     "List Playbook resources",
				"tags":        []string{"Playbooks"},
				"parameters":  []map[string]any{queryParam("namespace", "Optional namespace filter", "string")},
				"responses": map[string]any{
					"200": jsonResponse("Playbook list", map[string]any{"$ref": "#/components/schemas/PlaybookListResponse"}),
					"503": jsonResponse("Kubernetes reader unavailable", map[string]any{"$ref": "#/components/schemas/ErrorResponse"}),
				},
			},
		},
		"/api/v1/trustpolicies": map[string]any{
			"get": map[string]any{
				"operationId": "listTrustPolicies",
				"summary":     "List TrustPolicy resources",
				"tags":        []string{"TrustPolicies"},
				"parameters":  []map[string]any{queryParam("namespace", "Optional namespace filter", "string")},
				"responses": map[string]any{
					"200": jsonResponse("TrustPolicy list", map[string]any{"$ref": "#/components/schemas/TrustPolicyListResponse"}),
					"503": jsonResponse("Kubernetes reader unavailable", map[string]any{"$ref": "#/components/schemas/ErrorResponse"}),
				},
			},
		},
		"/api/v1/scorecard": map[string]any{
			"get": map[string]any{
				"operationId": "getShadowScorecard",
				"summary":     "Aggregate Shadow Mode and Observe scorecard metrics",
				"tags":        []string{"Overview"},
				"parameters": []map[string]any{
					queryParam("days", "Rolling lookback window in days (1 to 365, default 7)", "integer"),
					queryParam("namespace", "Optional namespace filter", "string"),
					queryParam("format", "Output format: json (default) or markdown", "string"),
				},
				"responses": map[string]any{
					"200": jsonResponse("Shadow scorecard", map[string]any{"$ref": "#/components/schemas/ShadowScorecard"}),
					"400": jsonResponse("Invalid query parameter", map[string]any{"$ref": "#/components/schemas/ErrorResponse"}),
				},
			},
		},
		"/api/v1/memory": map[string]any{
			"get": map[string]any{
				"operationId": "listMemoryEntries",
				"summary":     "List or full-text search tenant-partitioned operational memory entries",
				"tags":        []string{"Memory"},
				"parameters": []map[string]any{
					queryParam("namespace", "Optional owning Automation tenant namespace filter", "string"),
					queryParam("q", "Optional FTS5/tsvector full-text search query", "string"),
					queryParam("tier", "Optional tier filter (gold, silver, bronze)", "string"),
					queryParam("automation", "Optional Automation name filter", "string"),
					queryParam("includeBronze", "When false, omit quarantined Bronze entries (default true)", "boolean"),
					queryParam("limit", "Maximum memory entries to return (1 to 500, default 100)", "integer"),
				},
				"responses": map[string]any{
					"200": jsonResponse("Operational memory entries", map[string]any{"$ref": "#/components/schemas/MemoryListResponse"}),
					"400": jsonResponse("Invalid query parameter", map[string]any{"$ref": "#/components/schemas/ErrorResponse"}),
				},
			},
		},
		"/api/v1/memory/{id}/promote": map[string]any{
			"post": map[string]any{
				"operationId": "promoteMemoryEntry",
				"summary":     "Pin an existing operational memory entry to Gold tier",
				"tags":        []string{"Memory"},
				"parameters": []map[string]any{
					pathParam("id", "Memory entry identifier"),
				},
				"responses": map[string]any{
					"200": jsonResponse("Promoted Gold memory entry", map[string]any{"$ref": "#/components/schemas/MemoryEntry"}),
					"403": jsonResponse("Mutation forbidden", map[string]any{"$ref": "#/components/schemas/ErrorResponse"}),
					"404": jsonResponse("Memory entry not found", map[string]any{"$ref": "#/components/schemas/ErrorResponse"}),
				},
			},
		},
		"/api/v1/memory/{id}": map[string]any{
			"delete": map[string]any{
				"operationId": "forgetMemoryEntry",
				"summary":     "Cascading forget of an operational memory entry, reinforcements, derived children, and FTS index",
				"tags":        []string{"Memory"},
				"parameters": []map[string]any{
					pathParam("id", "Memory entry identifier"),
				},
				"responses": map[string]any{
					"200": jsonResponse("Memory entry forgotten", map[string]any{"$ref": "#/components/schemas/MemoryDeleteResponse"}),
					"403": jsonResponse("Mutation forbidden", map[string]any{"$ref": "#/components/schemas/ErrorResponse"}),
					"404": jsonResponse("Memory entry not found", map[string]any{"$ref": "#/components/schemas/ErrorResponse"}),
				},
			},
		},
		"/api/v1/upgrades": map[string]any{
			"get": map[string]any{
				"operationId": "listUpgrades",
				"summary":     "List soaking dependency observations, active upgrade runs, and version quarantines",
				"tags":        []string{"Upgrades"},
				"parameters": []map[string]any{
					queryParam("namespace", "Filter by tenant namespace", "string"),
					queryParam("repo", "Filter by repository slug or name", "string"),
					queryParam("package", "Filter by package name", "string"),
					queryParam("manager", "Filter by dependency manager", "string"),
					queryParam("includeExpired", "Include expired version quarantines", "boolean"),
					queryParam("limit", "Maximum rows per collection (1 to 1000)", "integer"),
				},
				"responses": map[string]any{
					"200": jsonResponse("Upgrades queue, active runs, quarantines, and dependency scan cap holds", map[string]any{"type": "object"}),
					"400": jsonResponse("Invalid query parameter", map[string]any{"$ref": "#/components/schemas/ErrorResponse"}),
				},
			},
		},
		"/api/v1/upgrades/quarantine": map[string]any{
			"post": map[string]any{
				"operationId": "addUpgradeQuarantine",
				"summary":     "Quarantine a package version so dependency scans skip proposing it",
				"tags":        []string{"Upgrades"},
				"responses": map[string]any{
					"201": jsonResponse("Version quarantine created", map[string]any{"type": "object"}),
					"400": jsonResponse("Invalid request body", map[string]any{"$ref": "#/components/schemas/ErrorResponse"}),
					"403": jsonResponse("Mutation forbidden", map[string]any{"$ref": "#/components/schemas/ErrorResponse"}),
				},
			},
		},
		"/api/v1/upgrades/quarantine/{id}": map[string]any{
			"delete": map[string]any{
				"operationId": "deleteUpgradeQuarantine",
				"summary":     "Remove a version quarantine entry by ID",
				"tags":        []string{"Upgrades"},
				"parameters": []map[string]any{
					pathParam("id", "Version quarantine UUID"),
				},
				"responses": map[string]any{
					"200": jsonResponse("Version quarantine deleted", map[string]any{"type": "object"}),
					"403": jsonResponse("Mutation forbidden", map[string]any{"$ref": "#/components/schemas/ErrorResponse"}),
					"404": jsonResponse("Version quarantine not found", map[string]any{"$ref": "#/components/schemas/ErrorResponse"}),
				},
			},
		},
		"/api/v1/upgrades/trigger": map[string]any{
			"post": map[string]any{
				"operationId": "triggerUpgrade",
				"summary":     "Trigger an immediate soak-bypassing upgrade run for a package",
				"tags":        []string{"Upgrades"},
				"responses": map[string]any{
					"201": jsonResponse("Upgrade run triggered", map[string]any{"type": "object"}),
					"400": jsonResponse("Invalid request body", map[string]any{"$ref": "#/components/schemas/ErrorResponse"}),
					"403": jsonResponse("Mutation forbidden", map[string]any{"$ref": "#/components/schemas/ErrorResponse"}),
				},
			},
		},
		"/api/v1/system/pause": map[string]any{
			"get": map[string]any{
				"operationId": "getSystemPauseState",
				"summary":     "Read the global operator kill switch pause state",
				"tags":        []string{"System"},
				"responses": map[string]any{
					"200": jsonResponse("Global pause state", map[string]any{"$ref": "#/components/schemas/SystemPauseState"}),
				},
			},
			"post": map[string]any{
				"operationId": "setSystemPauseState",
				"summary":     "Pause or resume all remediation runs via the global kill switch",
				"tags":        []string{"System"},
				"requestBody": map[string]any{
					"required": true,
					"content": map[string]any{
						"application/json": map[string]any{
							"schema": map[string]any{"$ref": "#/components/schemas/SystemPauseRequest"},
						},
					},
				},
				"responses": map[string]any{
					"200": jsonResponse("Updated global pause state", map[string]any{"$ref": "#/components/schemas/SystemPauseState"}),
					"400": jsonResponse("Invalid request payload", map[string]any{"$ref": "#/components/schemas/ErrorResponse"}),
					"403": jsonResponse("Mutation forbidden", map[string]any{"$ref": "#/components/schemas/ErrorResponse"}),
				},
			},
		},
		"/api/v1/clusters": map[string]any{
			"get": map[string]any{
				"operationId": "listClusters",
				"summary":     "List TargetCluster resources managed by Faber",
				"tags":        []string{"Clusters"},
				"parameters":  []map[string]any{queryParam("namespace", "Optional namespace filter", "string")},
				"responses": map[string]any{
					"200": jsonResponse("TargetCluster list", map[string]any{"type": "array", "items": map[string]any{"$ref": "#/components/schemas/ClusterView"}}),
				},
			},
		},
		"/api/v1/fleet/ingest": map[string]any{
			"post": map[string]any{
				"operationId": "fleetIngest",
				"summary":     "Ingest a spoke cluster heartbeat and run summary batch (Hub mode, spoke Bearer auth)",
				"tags":        []string{"Fleet"},
				"requestBody": map[string]any{
					"required": true,
					"content": map[string]any{
						"application/json": map[string]any{"schema": map[string]any{"$ref": "#/components/schemas/FleetIngestRequest"}},
					},
				},
				"responses": map[string]any{
					"200": jsonResponse("Ingest acknowledgement and pending spoke commands", map[string]any{"$ref": "#/components/schemas/FleetIngestResponse"}),
					"401": jsonResponse("Unauthorized spoke token", map[string]any{"$ref": "#/components/schemas/ErrorResponse"}),
					"501": jsonResponse("Fleet Hub mode disabled", map[string]any{"$ref": "#/components/schemas/ErrorResponse"}),
				},
			},
		},
		"/api/v1/fleet/commands/{id}/ack": map[string]any{
			"post": map[string]any{
				"operationId": "fleetAckCommand",
				"summary":     "Acknowledge execution of a remote fleet command from a spoke (Hub mode, spoke Bearer auth)",
				"tags":        []string{"Fleet"},
				"parameters":  []map[string]any{pathParam("id", "Fleet command ID")},
				"requestBody": map[string]any{
					"required": true,
					"content": map[string]any{
						"application/json": map[string]any{"schema": map[string]any{"$ref": "#/components/schemas/FleetAckRequest"}},
					},
				},
				"responses": map[string]any{
					"200": jsonResponse("Command acknowledgement", map[string]any{"$ref": "#/components/schemas/FleetAckResponse"}),
					"401": jsonResponse("Unauthorized spoke token", map[string]any{"$ref": "#/components/schemas/ErrorResponse"}),
					"404": jsonResponse("Command not found", map[string]any{"$ref": "#/components/schemas/ErrorResponse"}),
					"409": jsonResponse("Command already acknowledged", map[string]any{"$ref": "#/components/schemas/ErrorResponse"}),
					"501": jsonResponse("Fleet Hub mode disabled", map[string]any{"$ref": "#/components/schemas/ErrorResponse"}),
				},
			},
		},
		"/api/v1/fleet/clusters": map[string]any{
			"get": map[string]any{
				"operationId": "listFleetClusters",
				"summary":     "List federated spoke clusters with live online/stale status (Hub mode)",
				"tags":        []string{"Fleet"},
				"responses": map[string]any{
					"200": jsonResponse("Federated fleet cluster list", map[string]any{"type": "array", "items": map[string]any{"$ref": "#/components/schemas/FleetCluster"}}),
					"501": jsonResponse("Fleet Hub mode disabled", map[string]any{"$ref": "#/components/schemas/ErrorResponse"}),
				},
			},
		},
		"/api/v1/fleet/runs": map[string]any{
			"get": map[string]any{
				"operationId": "listFleetRuns",
				"summary":     "List aggregated remediation runs across federated spoke clusters (Hub mode)",
				"tags":        []string{"Fleet"},
				"parameters": []map[string]any{
					queryParam("cluster", "Filter by spoke cluster ID", "string"),
					queryParam("status", "Filter by run phase", "string"),
					queryParam("policy", "Filter by MaintenancePolicy name", "string"),
					queryParam("namespace", "Filter by namespace", "string"),
					queryParam("limit", "Maximum number of runs to return", "integer"),
				},
				"responses": map[string]any{
					"200": jsonResponse("Aggregated fleet runs", map[string]any{"type": "array", "items": map[string]any{"$ref": "#/components/schemas/FleetRunSummary"}}),
					"501": jsonResponse("Fleet Hub mode disabled", map[string]any{"$ref": "#/components/schemas/ErrorResponse"}),
				},
			},
		},
		"/api/v1/fleet/clusters/{clusterId}/runs/{runId}/approve": map[string]any{
			"post": map[string]any{
				"operationId": "fleetApproveRun",
				"summary":     "Queue a remote approval command for a spoke run (Hub mode)",
				"tags":        []string{"Fleet"},
				"parameters": []map[string]any{
					pathParam("clusterId", "Target spoke cluster ID"),
					pathParam("runId", "Target remediation run UUID on the spoke"),
				},
				"requestBody": map[string]any{
					"required": false,
					"content": map[string]any{
						"application/json": map[string]any{"schema": map[string]any{"$ref": "#/components/schemas/FleetDecisionRequest"}},
					},
				},
				"responses": map[string]any{
					"202": jsonResponse("Queued fleet approve command", map[string]any{"$ref": "#/components/schemas/FleetCommand"}),
					"403": jsonResponse("Forbidden", map[string]any{"$ref": "#/components/schemas/ErrorResponse"}),
					"501": jsonResponse("Fleet Hub mode disabled", map[string]any{"$ref": "#/components/schemas/ErrorResponse"}),
				},
			},
		},
		"/api/v1/fleet/clusters/{clusterId}/runs/{runId}/reject": map[string]any{
			"post": map[string]any{
				"operationId": "fleetRejectRun",
				"summary":     "Queue a remote rejection command for a spoke run (Hub mode)",
				"tags":        []string{"Fleet"},
				"parameters": []map[string]any{
					pathParam("clusterId", "Target spoke cluster ID"),
					pathParam("runId", "Target remediation run UUID on the spoke"),
				},
				"requestBody": map[string]any{
					"required": false,
					"content": map[string]any{
						"application/json": map[string]any{"schema": map[string]any{"$ref": "#/components/schemas/FleetDecisionRequest"}},
					},
				},
				"responses": map[string]any{
					"202": jsonResponse("Queued fleet reject command", map[string]any{"$ref": "#/components/schemas/FleetCommand"}),
					"403": jsonResponse("Forbidden", map[string]any{"$ref": "#/components/schemas/ErrorResponse"}),
					"501": jsonResponse("Fleet Hub mode disabled", map[string]any{"$ref": "#/components/schemas/ErrorResponse"}),
				},
			},
		},
		"/api/v1/events": map[string]any{
			"get": map[string]any{
				"operationId": "streamEvents",
				"summary":     "Stream live remediation run events over Server-Sent Events",
				"tags":        []string{"Events"},
				"parameters": []map[string]any{
					queryParam("runId", "Filter events to one run UUID", "string"),
					queryParam("policy", "Filter events to one MaintenancePolicy", "string"),
					queryParam("afterId", "Replay events with ID greater than afterId", "integer"),
				},
				"responses": map[string]any{
					"200": map[string]any{
						"description": "Server-Sent Events stream",
						"content": map[string]any{
							"text/event-stream": map[string]any{"schema": map[string]any{"type": "string"}},
						},
					},
				},
			},
		},
		"/v1/invoke/{policy}": map[string]any{
			"post": map[string]any{
				"operationId": "invokePolicy",
				"summary":     "Invoke a MaintenancePolicy synchronously and wait for terminal completion",
				"tags":        []string{"Invoke"},
				"parameters":  []map[string]any{pathParam("policy", "MaintenancePolicy name")},
				"requestBody": map[string]any{
					"required": false,
					"content": map[string]any{
						"application/json": map[string]any{
							"schema": map[string]any{"$ref": "#/components/schemas/InvokeRequest"},
						},
					},
				},
				"responses": map[string]any{
					"200": jsonResponse("Run reached terminal phase", map[string]any{"$ref": "#/components/schemas/InvokeResponse"}),
					"202": jsonResponse("Run paused in WaitingApproval awaiting human decision", map[string]any{"$ref": "#/components/schemas/InvokeResponse"}),
					"400": jsonResponse("Invalid input or schema validation failed", map[string]any{"$ref": "#/components/schemas/ErrorResponse"}),
					"404": jsonResponse("Policy not found", map[string]any{"$ref": "#/components/schemas/ErrorResponse"}),
					"409": jsonResponse("Policy name ambiguous across namespaces", map[string]any{"$ref": "#/components/schemas/ErrorResponse"}),
					"504": jsonResponse("Timed out waiting for terminal run phase", map[string]any{"$ref": "#/components/schemas/InvokeTimeoutResponse"}),
				},
			},
		},
		"/mcp": map[string]any{
			"post": map[string]any{
				"operationId": "mcpEndpoint",
				"summary":     "Streamable HTTP JSON-RPC 2.0 MCP endpoint advertising live MaintenancePolicy tools",
				"tags":        []string{"MCP"},
				"requestBody": map[string]any{
					"required": true,
					"content": map[string]any{
						"application/json": map[string]any{
							"schema": map[string]any{"$ref": "#/components/schemas/MCPRequest"},
						},
					},
				},
				"responses": map[string]any{
					"200": jsonResponse("JSON-RPC 2.0 response", map[string]any{"$ref": "#/components/schemas/MCPResponse"}),
					"202": map[string]any{"description": "JSON-RPC 2.0 notification accepted"},
				},
			},
		},
	}

	// Emit concrete typed per-automation invoke paths embedding each live
	// Playbook's spec.inputSchema and spec.outputSchema.
	sorted := append([]openAPIAutomationEntry(nil), entries...)
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].auto.Name != sorted[j].auto.Name {
			return sorted[i].auto.Name < sorted[j].auto.Name
		}
		return sorted[i].auto.Namespace < sorted[j].auto.Namespace
	})

	seenPolicyPath := map[string]bool{}
	for i := range sorted {
		entry := &sorted[i]
		if seenPolicyPath[entry.auto.Name] {
			continue
		}
		seenPolicyPath[entry.auto.Name] = true
		pathKey := "/v1/invoke/" + entry.auto.Name
		paths[pathKey] = map[string]any{
			"post": buildPolicyInvokeOperation(&entry.auto, entry.playbook),
		}
	}

	serverURL := strings.TrimRight(strings.TrimSpace(s.publicURL), "/")
	if serverURL == "" {
		serverURL = openAPIDefaultServerURL
	}

	return map[string]any{
		"openapi": "3.1.0",
		"info": map[string]any{
			"title":       "faber Control Plane API",
			"version":     ver,
			"description": "GitOps maintenance operator REST, SSE, synchronous invoke and Streamable HTTP MCP API.",
		},
		"servers": []map[string]any{
			{"url": serverURL, "description": "Default faber control plane"},
			{"url": "/", "description": "Current server"},
		},
		"paths": paths,
		"components": map[string]any{
			"schemas": openAPIComponentSchemas(),
		},
	}
}

func buildPolicyInvokeOperation(auto *faberv1beta1.Automation, pb *faberv1beta1.Playbook) map[string]any {
	inputSchema := map[string]any{"type": "object"}
	if pb != nil && pb.Spec.InputSchema != nil && len(bytes.TrimSpace(pb.Spec.InputSchema.Raw)) > 0 {
		if parsed := parseOpenAPI31Schema(pb.Spec.InputSchema.Raw); parsed != nil {
			inputSchema = parsed
		}
	}
	outputSchema := map[string]any{"type": "object"}
	if pb != nil && pb.Spec.OutputSchema != nil && len(bytes.TrimSpace(pb.Spec.OutputSchema.Raw)) > 0 {
		if parsed := parseOpenAPI31Schema(pb.Spec.OutputSchema.Raw); parsed != nil {
			outputSchema = parsed
		}
	}

	reqSchema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"namespace":      map[string]any{"type": "string", "default": auto.Namespace},
			"input":          inputSchema,
			"dryRun":         map[string]any{"type": "boolean", "default": false},
			"dedupeKey":      map[string]any{"type": "string"},
			"timeoutSeconds": map[string]any{"type": "integer", "minimum": 1, "maximum": 600},
		},
	}

	respSchema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"runId":         map[string]any{"type": "string"},
			"runName":       map[string]any{"type": "string"},
			"namespace":     map[string]any{"type": "string"},
			"policy":        map[string]any{"type": "string", "const": auto.Name},
			"phase":         map[string]any{"type": "string"},
			"tier":          map[string]any{"type": "integer"},
			"dryRun":        map[string]any{"type": "boolean"},
			"steps":         map[string]any{"type": "integer"},
			"output":        outputSchema,
			"pr":            map[string]any{"$ref": "#/components/schemas/InvokePRResponse"},
			"approval":      map[string]any{"$ref": "#/components/schemas/InvokeApprovalResponse"},
			"usage":         map[string]any{"$ref": "#/components/schemas/InvokeUsageResponse"},
			"suggestedRule": map[string]any{"type": "string"},
			"error":         map[string]any{"type": "string"},
			"durationMs":    map[string]any{"type": "integer"},
		},
		"required": []string{"runId", "runName", "namespace", "policy", "phase", "tier", "dryRun", "steps", "usage", "durationMs"},
	}

	tierLabel := "Tier 0 read-only"
	repoName := primaryAutomationRepoName(auto)
	if repoName != "" || (pb != nil && pb.Spec.Requires != nil && pb.Spec.Requires.Validator != nil && (pb.Spec.Requires.Validator.Required == nil || *pb.Spec.Requires.Validator.Required)) {
		tierLabel = "Tier 1 sandbox"
	}

	repoDesc := "Cluster-only (no Repository)"
	if repoName != "" {
		repoDesc = "Repository " + repoName
	}

	return map[string]any{
		"operationId": "invokePolicy_" + sanitizeIdentifier(auto.Name),
		"summary":     "Invoke Automation " + auto.Name + " synchronously",
		"description": repoDesc + " in namespace " + auto.Namespace + " (" + tierLabel + ").",
		"tags":        []string{"Policies", "Invoke"},
		"requestBody": map[string]any{
			"required": false,
			"content": map[string]any{
				"application/json": map[string]any{
					"schema": reqSchema,
				},
			},
		},
		"responses": map[string]any{
			"200": jsonResponse("Run completed", respSchema),
			"202": jsonResponse("Run paused in WaitingApproval awaiting human decision", respSchema),
			"400": jsonResponse("Invalid input or schema validation failed", map[string]any{"$ref": "#/components/schemas/ErrorResponse"}),
			"504": jsonResponse("Timed out waiting for completion", map[string]any{"$ref": "#/components/schemas/InvokeTimeoutResponse"}),
		},
	}
}

func openAPIComponentSchemas() map[string]any {
	return map[string]any{
		"HealthResponse": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"status":  map[string]any{"type": "string"},
				"version": map[string]any{"type": "string"},
				"error":   map[string]any{"type": "string"},
			},
			"required": []string{"status"},
		},
		"WhoAmIResponse": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"authMode":         map[string]any{"type": "string", "enum": []string{"none", "oidc", "k8s", "trusted-proxy"}},
				"authenticated":    map[string]any{"type": "boolean"},
				"trustedProxy":     map[string]any{"type": "boolean"},
				"fleetRole":        map[string]any{"type": "string", "enum": []string{"standalone", "hub", "spoke"}},
				"subject":          map[string]any{"type": "string"},
				"groups":           map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
				"watchNamespaces":  map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
				"catalogSources":   map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
				"uiEnabled":        map[string]any{"type": "boolean"},
				"uiReadOnly":       map[string]any{"type": "boolean"},
				"webhookDedicated": map[string]any{"type": "boolean"},
			},
			"required": []string{"authMode", "authenticated", "trustedProxy", "fleetRole", "watchNamespaces", "catalogSources", "uiEnabled", "uiReadOnly", "webhookDedicated"},
		},
		"AuditEvent": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"timestamp": map[string]any{"type": "string", "format": "date-time"},
				"eventType": map[string]any{"type": "string"},
				"namespace": map[string]any{"type": "string"},
				"policy":    map[string]any{"type": "string"},
				"runId":     map[string]any{"type": "string"},
				"actor":     map[string]any{"type": "string"},
				"outcome":   map[string]any{"type": "string"},
				"reason":    map[string]any{"type": "string"},
				"commitSha": map[string]any{"type": "string"},
				"prUrl":     map[string]any{"type": "string"},
				"costUsd":   map[string]any{"type": "number"},
				"details":   map[string]any{"type": "object"},
			},
			"required": []string{"timestamp", "eventType"},
		},
		"AuditListResponse": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"items": map[string]any{"type": "array", "items": map[string]any{"$ref": "#/components/schemas/AuditEvent"}},
				"count": map[string]any{"type": "integer"},
			},
			"required": []string{"items", "count"},
		},
		"ResetCircuitRequest": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"namespace": map[string]any{"type": "string"},
			},
		},
		"ResetCircuitResponse": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"reset":      map[string]any{"type": "boolean"},
				"automation": map[string]any{"type": "string"},
				"namespace":  map[string]any{"type": "string"},
				"wasOpen":    map[string]any{"type": "boolean"},
			},
			"required": []string{"reset", "automation", "namespace", "wasOpen"},
		},
		"PromoteTrustRequest": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"namespace": map[string]any{"type": "string"},
				"action":    map[string]any{"type": "string"},
				"level":     map[string]any{"type": "string", "enum": []string{"HITL", "AITL", "Auto"}},
				"reason":    map[string]any{"type": "string"},
			},
		},
		"PromoteTrustResponse": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"promoted":   map[string]any{"type": "boolean"},
				"automation": map[string]any{"type": "string"},
				"namespace":  map[string]any{"type": "string"},
				"actions": map[string]any{
					"type": "array",
					"items": map[string]any{
						"type": "object",
						"properties": map[string]any{
							"action":         map[string]any{"type": "string"},
							"previousEarned": map[string]any{"type": "string"},
							"earned":         map[string]any{"type": "string"},
							"effective":      map[string]any{"type": "string"},
							"reason":         map[string]any{"type": "string"},
						},
					},
				},
			},
			"required": []string{"promoted", "automation", "namespace", "actions"},
		},
		"ConnectorView": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"name":              map[string]any{"type": "string"},
				"namespace":         map[string]any{"type": "string"},
				"type":              map[string]any{"type": "string"},
				"default":           map[string]any{"type": "boolean"},
				"ready":             map[string]any{"type": "boolean"},
				"creationTimestamp": map[string]any{"type": "string", "format": "date-time"},
				"spec":              map[string]any{"type": "object"},
				"status":            map[string]any{"type": "object"},
			},
			"required": []string{"name", "namespace", "type", "default", "ready", "spec", "status"},
		},
		"ConnectorListResponse": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"items": map[string]any{"type": "array", "items": map[string]any{"$ref": "#/components/schemas/ConnectorView"}},
				"count": map[string]any{"type": "integer"},
			},
			"required": []string{"items", "count"},
		},
		"PlaybookView": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"name":              map[string]any{"type": "string"},
				"namespace":         map[string]any{"type": "string"},
				"creationTimestamp": map[string]any{"type": "string", "format": "date-time"},
				"spec":              map[string]any{"type": "object"},
				"status":            map[string]any{"type": "object"},
			},
			"required": []string{"name", "namespace", "spec", "status"},
		},
		"PlaybookListResponse": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"items": map[string]any{"type": "array", "items": map[string]any{"$ref": "#/components/schemas/PlaybookView"}},
				"count": map[string]any{"type": "integer"},
			},
			"required": []string{"items", "count"},
		},
		"TrustPolicyView": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"name":              map[string]any{"type": "string"},
				"namespace":         map[string]any{"type": "string"},
				"creationTimestamp": map[string]any{"type": "string", "format": "date-time"},
				"spec":              map[string]any{"type": "object"},
				"status":            map[string]any{"type": "object"},
			},
			"required": []string{"name", "namespace", "spec", "status"},
		},
		"TrustPolicyListResponse": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"items": map[string]any{"type": "array", "items": map[string]any{"$ref": "#/components/schemas/TrustPolicyView"}},
				"count": map[string]any{"type": "integer"},
			},
			"required": []string{"items", "count"},
		},
		"PolicyShadowSummary": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"policyName":      map[string]any{"type": "string"},
				"namespace":       map[string]any{"type": "string"},
				"runs":            map[string]any{"type": "integer"},
				"proposedActions": map[string]any{"type": "integer"},
				"costUsd":         map[string]any{"type": "number"},
			},
			"required": []string{"policyName", "namespace", "runs", "proposedActions", "costUsd"},
		},
		"ShadowScorecard": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"windowDays":               map[string]any{"type": "integer"},
				"totalRuns":                map[string]any{"type": "integer"},
				"shadowRuns":               map[string]any{"type": "integer"},
				"proposedActions":          map[string]any{"type": "integer"},
				"totalCostUsd":             map[string]any{"type": "number"},
				"modelSpendUsd":            map[string]any{"type": "number"},
				"costPerRunUsd":            map[string]any{"type": "number"},
				"saasBenchmarkPerRunUsd":   map[string]any{"type": "number"},
				"saasBenchmarkTotalUsd":    map[string]any{"type": "number"},
				"estimatedSavingsUsd":      map[string]any{"type": "number"},
				"verifiedRuns":             map[string]any{"type": "integer"},
				"verifiedOutcomes":         map[string]any{"type": "integer"},
				"verifiedPrecision":        map[string]any{"type": "number"},
				"medianTimeToBriefSeconds": map[string]any{"type": "number"},
				"humanAckBaselineSeconds":  map[string]any{"type": "number"},
				"timeSavedVsHumanSeconds":  map[string]any{"type": "number"},
				"preCheckSkippedTriggers":  map[string]any{"type": "integer"},
				"preCheckSkipRate":         map[string]any{"type": "number"},
				"byPolicy":                 map[string]any{"type": "array", "items": map[string]any{"$ref": "#/components/schemas/PolicyShadowSummary"}},
			},
			"required": []string{"windowDays", "totalRuns", "shadowRuns", "proposedActions", "totalCostUsd", "byPolicy"},
		},
		"LearningSignal": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"id":                   map[string]any{"type": "string"},
				"repoNamespace":        map[string]any{"type": "string"},
				"repoName":             map[string]any{"type": "string"},
				"policyName":           map[string]any{"type": "string"},
				"runId":                map[string]any{"type": "string"},
				"source":               map[string]any{"type": "string", "enum": []string{"pr_review", "pr_closed", "pr_human_edit", "hitl_rejection", "suggested_rule"}},
				"prNumber":             map[string]any{"type": "integer"},
				"actor":                map[string]any{"type": "string"},
				"summary":              map[string]any{"type": "string"},
				"ruleCandidate":        map[string]any{"type": "string"},
				"fingerprint":          map[string]any{"type": "string"},
				"createdAt":            map[string]any{"type": "string", "format": "date-time"},
				"consumedByProposalId": map[string]any{"type": "string"},
			},
			"required": []string{"id", "repoNamespace", "repoName", "source", "summary", "fingerprint", "createdAt"},
		},
		"LearningProposal": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"id":            map[string]any{"type": "string"},
				"repoNamespace": map[string]any{"type": "string"},
				"repoName":      map[string]any{"type": "string"},
				"rulesFile":     map[string]any{"type": "string"},
				"rulesMarkdown": map[string]any{"type": "string"},
				"signalIds":     map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
				"prNumber":      map[string]any{"type": "integer"},
				"prUrl":         map[string]any{"type": "string"},
				"status":        map[string]any{"type": "string", "enum": []string{"pending", "pr_opened", "merged", "rejected", "superseded"}},
				"createdAt":     map[string]any{"type": "string", "format": "date-time"},
				"updatedAt":     map[string]any{"type": "string", "format": "date-time"},
			},
			"required": []string{"id", "repoNamespace", "repoName", "rulesFile", "rulesMarkdown", "signalIds", "status", "createdAt", "updatedAt"},
		},
		"LearningResponse": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"enabled":   map[string]any{"type": "boolean"},
				"signals":   map[string]any{"type": "array", "items": map[string]any{"$ref": "#/components/schemas/LearningSignal"}},
				"proposals": map[string]any{"type": "array", "items": map[string]any{"$ref": "#/components/schemas/LearningProposal"}},
			},
			"required": []string{"enabled", "signals", "proposals"},
		},
		"MemoryEntry": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"id":                 map[string]any{"type": "string"},
				"tenantNamespace":    map[string]any{"type": "string"},
				"automationName":     map[string]any{"type": "string"},
				"tier":               map[string]any{"type": "string", "enum": []string{"gold", "silver", "bronze"}},
				"source":             map[string]any{"type": "string"},
				"summary":            map[string]any{"type": "string"},
				"content":            map[string]any{"type": "string"},
				"reinforcementCount": map[string]any{"type": "integer"},
				"verifiedRunId":      map[string]any{"type": "string"},
				"parentId":           map[string]any{"type": "string"},
				"fingerprint":        map[string]any{"type": "string"},
				"createdAt":          map[string]any{"type": "string", "format": "date-time"},
				"updatedAt":          map[string]any{"type": "string", "format": "date-time"},
			},
			"required": []string{"id", "tenantNamespace", "tier", "source", "summary", "content", "reinforcementCount", "createdAt", "updatedAt"},
		},
		"MemoryListResponse": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"enabled": map[string]any{"type": "boolean"},
				"entries": map[string]any{"type": "array", "items": map[string]any{"$ref": "#/components/schemas/MemoryEntry"}},
			},
			"required": []string{"enabled", "entries"},
		},
		"MemoryDeleteResponse": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"status": map[string]any{"type": "string"},
				"id":     map[string]any{"type": "string"},
			},
			"required": []string{"status", "id"},
		},
		"LearningProposeRequest": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"namespace": map[string]any{"type": "string"},
				"repo":      map[string]any{"type": "string"},
				"force":     map[string]any{"type": "boolean"},
			},
			"required": []string{"repo"},
		},
		"LearningProposeNoopResponse": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"status": map[string]any{"type": "string", "enum": []string{"noop"}},
				"reason": map[string]any{"type": "string"},
			},
			"required": []string{"status", "reason"},
		},
		"SystemPauseState": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"paused":    map[string]any{"type": "boolean"},
				"reason":    map[string]any{"type": "string"},
				"actor":     map[string]any{"type": "string"},
				"updatedAt": map[string]any{"type": "string", "format": "date-time"},
			},
			"required": []string{"paused"},
		},
		"SystemPauseRequest": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"paused": map[string]any{"type": "boolean"},
				"reason": map[string]any{"type": "string"},
			},
			"required": []string{"paused"},
		},
		"PolicyTemplateView": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"name":              map[string]any{"type": "string"},
				"namespace":         map[string]any{"type": "string"},
				"creationTimestamp": map[string]any{"type": "string", "format": "date-time"},
				"spec":              map[string]any{"type": "object"},
				"status":            map[string]any{"type": "object"},
			},
			"required": []string{"name", "namespace", "spec", "status"},
		},
		"PolicyTemplateListResponse": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"items": map[string]any{"type": "array", "items": map[string]any{"$ref": "#/components/schemas/PolicyTemplateView"}},
				"count": map[string]any{"type": "integer"},
			},
			"required": []string{"items", "count"},
		},
		"EffectiveNotificationView": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"name":         map[string]any{"type": "string"},
				"type":         map[string]any{"type": "string", "enum": []string{"webhook", "matrix", "slack", "discord", "apprise"}},
				"url":          map[string]any{"type": "string"},
				"roomId":       map[string]any{"type": "string"},
				"authMode":     map[string]any{"type": "string", "enum": []string{"hmac", "bearer"}},
				"hasSecretRef": map[string]any{"type": "boolean"},
				"events":       map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
			},
			"required": []string{"name", "type"},
		},
		"CatalogRBACRule": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"apiGroups": map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
				"resources": map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
				"verbs":     map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
			},
			"required": []string{"apiGroups", "resources", "verbs"},
		},
		"CatalogRequiredRBAC": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"read":  map[string]any{"type": "array", "items": map[string]any{"$ref": "#/components/schemas/CatalogRBACRule"}},
				"write": map[string]any{"type": "array", "items": map[string]any{"$ref": "#/components/schemas/CatalogRBACRule"}},
			},
		},
		"CatalogRBACDelta": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"read":           map[string]any{"type": "array", "items": map[string]any{"$ref": "#/components/schemas/CatalogRBACRule"}},
				"write":          map[string]any{"type": "array", "items": map[string]any{"$ref": "#/components/schemas/CatalogRBACRule"}},
				"helmRbacValues": map[string]any{"type": "string"},
			},
		},
		"CatalogPackParameter": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"name":        map[string]any{"type": "string"},
				"description": map[string]any{"type": "string"},
				"required":    map[string]any{"type": "boolean"},
				"default":     map[string]any{"type": "string"},
				"enum":        map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
			},
			"required": []string{"name"},
		},
		"CatalogPackDependency": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"name":    map[string]any{"type": "string"},
				"version": map[string]any{"type": "string"},
			},
			"required": []string{"name"},
		},
		"CatalogPackDependencies": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"connectors": map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
				"signatures": map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
				"validators": map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
			},
		},
		"CatalogSourceStatus": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"name":      map[string]any{"type": "string"},
				"kind":      map[string]any{"type": "string", "enum": []string{"embedded", "local", "oci"}},
				"url":       map[string]any{"type": "string"},
				"packCount": map[string]any{"type": "integer"},
				"lastSync":  map[string]any{"type": "string", "format": "date-time"},
				"digest":    map[string]any{"type": "string"},
				"lastError": map[string]any{"type": "string"},
			},
			"required": []string{"name", "kind", "url", "packCount"},
		},
		"CatalogIndexEntry": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"id":               map[string]any{"type": "string"},
				"name":             map[string]any{"type": "string"},
				"category":         map[string]any{"type": "string", "enum": []string{"playbooks", "connectors", "signatures", "validators"}},
				"version":          map[string]any{"type": "string"},
				"title":            map[string]any{"type": "string"},
				"description":      map[string]any{"type": "string"},
				"tags":             map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
				"maintainers":      map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
				"minFaberVersion":  map[string]any{"type": "string"},
				"tier":             map[string]any{"type": "string", "enum": []string{"verified", "community", "experimental"}},
				"defaultTrustMode": map[string]any{"type": "string", "enum": []string{"Observe", "HITL", "AITL", "Auto"}},
				"parameters":       map[string]any{"type": "array", "items": map[string]any{"$ref": "#/components/schemas/CatalogPackParameter"}},
				"requiredRBAC":     map[string]any{"$ref": "#/components/schemas/CatalogRequiredRBAC"},
				"requiredSecrets":  map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
				"path":             map[string]any{"type": "string"},
				"digest":           map[string]any{"type": "string"},
				"source":           map[string]any{"type": "string"},
				"sourceRef":        map[string]any{"type": "string"},
			},
			"required": []string{"id", "name", "category", "version", "title", "description", "tier"},
		},
		"CatalogListResponse": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"items":       map[string]any{"type": "array", "items": map[string]any{"$ref": "#/components/schemas/CatalogIndexEntry"}},
				"count":       map[string]any{"type": "integer"},
				"categories":  map[string]any{"type": "object", "additionalProperties": map[string]any{"type": "integer"}},
				"sources":     map[string]any{"type": "array", "items": map[string]any{"$ref": "#/components/schemas/CatalogSourceStatus"}},
				"syncWarning": map[string]any{"type": "string"},
			},
			"required": []string{"items", "count", "sources"},
		},
		"CatalogPackDetailResponse": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"id":               map[string]any{"type": "string"},
				"name":             map[string]any{"type": "string"},
				"category":         map[string]any{"type": "string", "enum": []string{"playbooks", "connectors", "signatures", "validators"}},
				"version":          map[string]any{"type": "string"},
				"title":            map[string]any{"type": "string"},
				"description":      map[string]any{"type": "string"},
				"tags":             map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
				"maintainers":      map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
				"minFaberVersion":  map[string]any{"type": "string"},
				"tier":             map[string]any{"type": "string", "enum": []string{"verified", "community", "experimental"}},
				"defaultTrustMode": map[string]any{"type": "string", "enum": []string{"Observe", "HITL", "AITL", "Auto"}},
				"dependsOn":        map[string]any{"$ref": "#/components/schemas/CatalogPackDependencies"},
				"parameters":       map[string]any{"type": "array", "items": map[string]any{"$ref": "#/components/schemas/CatalogPackParameter"}},
				"requiredRBAC":     map[string]any{"$ref": "#/components/schemas/CatalogRequiredRBAC"},
				"requiredSecrets":  map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
				"rbacDelta":        map[string]any{"$ref": "#/components/schemas/CatalogRBACDelta"},
				"templateYaml":     map[string]any{"type": "string"},
				"readmeMd":         map[string]any{"type": "string"},
				"source":           map[string]any{"type": "string"},
				"sourceRef":        map[string]any{"type": "string"},
				"digest":           map[string]any{"type": "string"},
			},
			"required": []string{"id", "name", "category", "version", "title", "description", "tier", "parameters", "requiredRBAC", "requiredSecrets", "rbacDelta", "templateYaml"},
		},
		"CatalogRenderRequest": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"category":  map[string]any{"type": "string", "enum": []string{"playbooks", "connectors", "signatures", "validators"}},
				"name":      map[string]any{"type": "string"},
				"id":        map[string]any{"type": "string"},
				"source":    map[string]any{"type": "string"},
				"namespace": map[string]any{"type": "string"},
				"params":    map[string]any{"type": "object", "additionalProperties": map[string]any{"type": "string"}},
			},
		},
		"CatalogRenderResponse": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"packId":           map[string]any{"type": "string"},
				"name":             map[string]any{"type": "string"},
				"category":         map[string]any{"type": "string", "enum": []string{"playbooks", "connectors", "signatures", "validators"}},
				"version":          map[string]any{"type": "string"},
				"title":            map[string]any{"type": "string"},
				"description":      map[string]any{"type": "string"},
				"tier":             map[string]any{"type": "string", "enum": []string{"verified", "community", "experimental"}},
				"defaultTrustMode": map[string]any{"type": "string"},
				"source":           map[string]any{"type": "string"},
				"sourceRef":        map[string]any{"type": "string"},
				"digest":           map[string]any{"type": "string"},
				"pinnedRef":        map[string]any{"type": "string"},
				"yaml":             map[string]any{"type": "string"},
				"params":           map[string]any{"type": "object", "additionalProperties": map[string]any{"type": "string"}},
				"rbacDelta":        map[string]any{"$ref": "#/components/schemas/CatalogRBACDelta"},
				"requiredSecrets":  map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
			},
			"required": []string{"packId", "name", "category", "version", "title", "description", "tier", "sourceRef", "digest", "pinnedRef", "yaml", "rbacDelta", "requiredSecrets"},
		},
		"ErrorResponse": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"error": map[string]any{"type": "string"},
			},
			"required": []string{"error"},
		},
		"TriggerRunRequest": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"namespace": map[string]any{"type": "string"},
				"input":     map[string]any{"type": "object"},
				"dryRun":    map[string]any{"type": "boolean"},
				"dedupeKey": map[string]any{"type": "string"},
			},
		},
		"TriggerRunResponse": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"runId":      map[string]any{"type": "string"},
				"name":       map[string]any{"type": "string"},
				"namespace":  map[string]any{"type": "string"},
				"policyName": map[string]any{"type": "string"},
				"dedupeKey":  map[string]any{"type": "string"},
				"dryRun":     map[string]any{"type": "boolean"},
				"phase":      map[string]any{"type": "string"},
			},
			"required": []string{"runId", "name", "namespace", "policyName", "dryRun", "phase"},
		},
		"CancelRunResponse": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"runId":           map[string]any{"type": "string"},
				"phase":           map[string]any{"type": "string"},
				"cancelRequested": map[string]any{"type": "boolean"},
			},
			"required": []string{"runId", "phase", "cancelRequested"},
		},
		"ApprovalDecisionRequest": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"actor":   map[string]any{"type": "string", "description": "Optional human actor identifier"},
				"comment": map[string]any{"type": "string", "description": "Optional review note or rejection rationale"},
			},
		},
		"ApprovalVote": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"actor":     map[string]any{"type": "string"},
				"decidedAt": map[string]any{"type": "string", "format": "date-time"},
				"comment":   map[string]any{"type": "string"},
			},
			"required": []string{"actor", "decidedAt"},
		},
		"ApprovalDecisionResponse": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"runId":             map[string]any{"type": "string"},
				"decision":          map[string]any{"type": "string", "enum": []string{"pending", "approved", "rejected", "expired"}},
				"state":             map[string]any{"type": "string", "enum": []string{"Pending", "Approved", "Rejected", "Expired"}},
				"decidedBy":         map[string]any{"type": "string"},
				"decidedAt":         map[string]any{"type": "string", "format": "date-time"},
				"comment":           map[string]any{"type": "string"},
				"expiresAt":         map[string]any{"type": "string", "format": "date-time"},
				"pendingQuorum":     map[string]any{"type": "boolean"},
				"approvals":         map[string]any{"type": "array", "items": map[string]any{"$ref": "#/components/schemas/ApprovalVote"}},
				"requiredApprovals": map[string]any{"type": "integer"},
			},
			"required": []string{"runId", "decision", "state", "decidedBy", "expiresAt"},
		},
		"RunApprovalView": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"required":          map[string]any{"type": "boolean"},
				"state":             map[string]any{"type": "string", "enum": []string{"Pending", "Approved", "Rejected", "Expired"}},
				"decision":          map[string]any{"type": "string", "enum": []string{"pending", "approved", "rejected", "expired"}},
				"decidedBy":         map[string]any{"type": "string"},
				"decidedAt":         map[string]any{"type": "string", "format": "date-time"},
				"comment":           map[string]any{"type": "string"},
				"expiresAt":         map[string]any{"type": "string", "format": "date-time"},
				"approvals":         map[string]any{"type": "array", "items": map[string]any{"$ref": "#/components/schemas/ApprovalVote"}},
				"requiredApprovals": map[string]any{"type": "integer"},
			},
			"required": []string{"required", "state", "decision", "expiresAt"},
		},
		"ClusterView": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"name":              map[string]any{"type": "string"},
				"namespace":         map[string]any{"type": "string"},
				"mode":              map[string]any{"type": "string", "enum": []string{"kubeconfig", "endpoint"}},
				"endpoint":          map[string]any{"type": "string"},
				"readOnly":          map[string]any{"type": "boolean"},
				"defaultNamespace":  map[string]any{"type": "string"},
				"allowedNamespaces": map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
				"ready":             map[string]any{"type": "boolean"},
				"kubernetesVersion": map[string]any{"type": "string"},
				"lastCheckedAt":     map[string]any{"type": "string", "format": "date-time"},
				"labels":            map[string]any{"type": "object", "additionalProperties": map[string]any{"type": "string"}},
				"conditions":        map[string]any{"type": "array", "items": map[string]any{"type": "object"}},
				"creationTimestamp": map[string]any{"type": "string", "format": "date-time"},
			},
			"required": []string{"name", "namespace", "mode", "readOnly", "ready"},
		},
		"FleetCluster": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"clusterId":       map[string]any{"type": "string"},
				"displayName":     map[string]any{"type": "string"},
				"region":          map[string]any{"type": "string"},
				"version":         map[string]any{"type": "string"},
				"status":          map[string]any{"type": "string", "enum": []string{"online", "stale", "offline"}},
				"summaryJson":     map[string]any{"type": "string"},
				"lastHeartbeatAt": map[string]any{"type": "string", "format": "date-time"},
				"createdAt":       map[string]any{"type": "string", "format": "date-time"},
				"updatedAt":       map[string]any{"type": "string", "format": "date-time"},
			},
			"required": []string{"clusterId", "status", "lastHeartbeatAt"},
		},
		"FleetRunSummary": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"clusterId":     map[string]any{"type": "string"},
				"runId":         map[string]any{"type": "string"},
				"namespace":     map[string]any{"type": "string"},
				"policyName":    map[string]any{"type": "string"},
				"phase":         map[string]any{"type": "string"},
				"tier":          map[string]any{"type": "integer"},
				"costUsd":       map[string]any{"type": "number"},
				"prUrl":         map[string]any{"type": "string"},
				"approvalState": map[string]any{"type": "string"},
				"summaryJson":   map[string]any{"type": "string"},
				"startedAt":     map[string]any{"type": "string", "format": "date-time"},
				"updatedAt":     map[string]any{"type": "string", "format": "date-time"},
			},
			"required": []string{"clusterId", "runId", "namespace", "policyName", "phase"},
		},
		"FleetCommand": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"id":            map[string]any{"type": "string"},
				"clusterId":     map[string]any{"type": "string"},
				"runId":         map[string]any{"type": "string"},
				"action":        map[string]any{"type": "string", "enum": []string{"approve", "reject", "pause", "resume"}},
				"actor":         map[string]any{"type": "string"},
				"groupsJson":    map[string]any{"type": "string"},
				"comment":       map[string]any{"type": "string"},
				"reason":        map[string]any{"type": "string"},
				"status":        map[string]any{"type": "string", "enum": []string{"pending", "acked", "failed"}},
				"resultMessage": map[string]any{"type": "string"},
				"createdAt":     map[string]any{"type": "string", "format": "date-time"},
				"ackedAt":       map[string]any{"type": "string", "format": "date-time"},
			},
			"required": []string{"id", "clusterId", "action", "status", "createdAt"},
		},
		"FleetDecisionRequest": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"comment": map[string]any{"type": "string"},
				"reason":  map[string]any{"type": "string"},
			},
		},
		"FleetIngestRequest": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"clusterId":   map[string]any{"type": "string"},
				"displayName": map[string]any{"type": "string"},
				"region":      map[string]any{"type": "string"},
				"version":     map[string]any{"type": "string"},
				"summary":     map[string]any{"type": "object"},
				"runs":        map[string]any{"type": "array", "items": map[string]any{"$ref": "#/components/schemas/FleetRunSummary"}},
				"sentAt":      map[string]any{"type": "string", "format": "date-time"},
			},
			"required": []string{"clusterId"},
		},
		"FleetIngestResponse": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"clusterId":    map[string]any{"type": "string"},
				"acceptedRuns": map[string]any{"type": "integer"},
				"serverTime":   map[string]any{"type": "string", "format": "date-time"},
				"commands":     map[string]any{"type": "array", "items": map[string]any{"$ref": "#/components/schemas/FleetCommand"}},
			},
			"required": []string{"clusterId", "acceptedRuns", "serverTime", "commands"},
		},
		"FleetAckRequest": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"clusterId":     map[string]any{"type": "string"},
				"action":        map[string]any{"type": "string"},
				"status":        map[string]any{"type": "string", "enum": []string{"acked", "failed"}},
				"resultMessage": map[string]any{"type": "string"},
			},
			"required": []string{"clusterId", "status"},
		},
		"FleetAckResponse": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"commandId": map[string]any{"type": "string"},
				"clusterId": map[string]any{"type": "string"},
				"status":    map[string]any{"type": "string"},
			},
			"required": []string{"commandId", "clusterId", "status"},
		},
		"InvokeApprovalResponse": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"required":   map[string]any{"type": "boolean"},
				"state":      map[string]any{"type": "string", "enum": []string{"Pending", "Approved", "Rejected", "Expired"}},
				"decision":   map[string]any{"type": "string", "enum": []string{"pending", "approved", "rejected", "expired"}},
				"decidedBy":  map[string]any{"type": "string"},
				"decidedAt":  map[string]any{"type": "string", "format": "date-time"},
				"comment":    map[string]any{"type": "string"},
				"expiresAt":  map[string]any{"type": "string", "format": "date-time"},
				"approveUrl": map[string]any{"type": "string"},
				"rejectUrl":  map[string]any{"type": "string"},
			},
			"required": []string{"required", "state", "decision"},
		},
		"InvokeRequest": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"namespace":      map[string]any{"type": "string"},
				"input":          map[string]any{"type": "object"},
				"dryRun":         map[string]any{"type": "boolean"},
				"dedupeKey":      map[string]any{"type": "string"},
				"timeoutSeconds": map[string]any{"type": "integer", "minimum": 1, "maximum": 600},
			},
		},
		"InvokePRResponse": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"url":       map[string]any{"type": "string"},
				"number":    map[string]any{"type": "integer"},
				"branch":    map[string]any{"type": "string"},
				"commitSha": map[string]any{"type": "string"},
				"verified":  map[string]any{"type": "boolean"},
				"state":     map[string]any{"type": "string"},
			},
		},
		"InvokeUsageResponse": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"inputTokens":     map[string]any{"type": "integer"},
				"cachedTokens":    map[string]any{"type": "integer"},
				"outputTokens":    map[string]any{"type": "integer"},
				"reasoningTokens": map[string]any{"type": "integer"},
				"costUsd":         map[string]any{"type": "number"},
			},
			"required": []string{"inputTokens", "cachedTokens", "outputTokens", "reasoningTokens", "costUsd"},
		},
		"InvokeResponse": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"runId":         map[string]any{"type": "string"},
				"runName":       map[string]any{"type": "string"},
				"namespace":     map[string]any{"type": "string"},
				"policy":        map[string]any{"type": "string"},
				"phase":         map[string]any{"type": "string"},
				"tier":          map[string]any{"type": "integer"},
				"dryRun":        map[string]any{"type": "boolean"},
				"steps":         map[string]any{"type": "integer"},
				"output":        map[string]any{"type": "object"},
				"pr":            map[string]any{"$ref": "#/components/schemas/InvokePRResponse"},
				"approval":      map[string]any{"$ref": "#/components/schemas/InvokeApprovalResponse"},
				"usage":         map[string]any{"$ref": "#/components/schemas/InvokeUsageResponse"},
				"suggestedRule": map[string]any{"type": "string"},
				"error":         map[string]any{"type": "string"},
				"durationMs":    map[string]any{"type": "integer"},
			},
			"required": []string{"runId", "runName", "namespace", "policy", "phase", "tier", "dryRun", "steps", "usage", "durationMs"},
		},
		"InvokeTimeoutResponse": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"error":     map[string]any{"type": "string"},
				"runId":     map[string]any{"type": "string"},
				"runName":   map[string]any{"type": "string"},
				"namespace": map[string]any{"type": "string"},
				"policy":    map[string]any{"type": "string"},
				"phase":     map[string]any{"type": "string"},
			},
			"required": []string{"error", "runId", "runName"},
		},
		"MCPRequest": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"jsonrpc": map[string]any{"type": "string", "const": "2.0"},
				"id":      map[string]any{"type": []string{"string", "integer", "null"}},
				"method":  map[string]any{"type": "string"},
				"params":  map[string]any{"type": "object"},
			},
			"required": []string{"jsonrpc", "method"},
		},
		"MCPResponse": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"jsonrpc": map[string]any{"type": "string", "const": "2.0"},
				"id":      map[string]any{"type": []string{"string", "integer", "null"}},
				"result":  map[string]any{"type": "object"},
				"error": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"code":    map[string]any{"type": "integer"},
						"message": map[string]any{"type": "string"},
					},
				},
			},
			"required": []string{"jsonrpc"},
		},
	}
}

func jsonResponse(description string, schema map[string]any) map[string]any {
	return map[string]any{
		"description": description,
		"content": map[string]any{
			"application/json": map[string]any{
				"schema": schema,
			},
		},
	}
}

func pathParam(name, description string) map[string]any {
	return map[string]any{
		"name":        name,
		"in":          "path",
		"required":    true,
		"description": description,
		"schema":      map[string]any{"type": "string"},
	}
}

func queryParam(name, description, typ string) map[string]any {
	return map[string]any{
		"name":        name,
		"in":          "query",
		"required":    false,
		"description": description,
		"schema":      map[string]any{"type": typ},
	}
}

// parseOpenAPI31Schema decodes raw JSON Schema and converts OpenAPI 3.0
// "nullable: true" keywords into OpenAPI 3.1 / JSON Schema 2020-12 type unions.
func parseOpenAPI31Schema(raw []byte) map[string]any {
	var doc any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil
	}
	normalized, ok := normalizeNullableTo31(doc).(map[string]any)
	if !ok {
		return nil
	}
	return normalized
}

func normalizeNullableTo31(node any) any {
	switch typed := node.(type) {
	case map[string]any:
		out := make(map[string]any, len(typed))
		for k, v := range typed {
			if k == "nullable" {
				continue
			}
			out[k] = normalizeNullableTo31(v)
		}
		if nullable, ok := typed["nullable"].(bool); ok && nullable {
			switch tv := out["type"].(type) {
			case string:
				if tv != "null" {
					out["type"] = []any{tv, "null"}
				}
			case []any:
				hasNull := false
				for _, item := range tv {
					if s, ok := item.(string); ok && s == "null" {
						hasNull = true
						break
					}
				}
				if !hasNull {
					out["type"] = append(tv, "null")
				}
			}
		}
		return out
	case []any:
		out := make([]any, len(typed))
		for i, v := range typed {
			out[i] = normalizeNullableTo31(v)
		}
		return out
	default:
		return node
	}
}

func sanitizeIdentifier(name string) string {
	var b strings.Builder
	prevUnderscore := false
	for _, c := range strings.ToLower(strings.TrimSpace(name)) {
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') {
			b.WriteRune(c)
			prevUnderscore = false
		} else if !prevUnderscore {
			b.WriteByte('_')
			prevUnderscore = true
		}
	}
	out := strings.Trim(b.String(), "_")
	if out == "" {
		return "policy"
	}
	return out
}
