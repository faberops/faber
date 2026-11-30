package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	sigsyaml "sigs.k8s.io/yaml"

	faberv1alpha1 "github.com/faberops/faber/api/v1alpha1"
	"github.com/faberops/faber/internal/engine/llm"
	"github.com/faberops/faber/internal/engine/schema"
	"github.com/faberops/faber/internal/gitops/action"
	"github.com/faberops/faber/internal/gitops/precheck"
	"github.com/faberops/faber/internal/gitops/presets"
	"github.com/faberops/faber/internal/gitops/trigger"
)

func TestHealthz(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(NewHandler(nil))
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/healthz")
	if err != nil {
		t.Fatalf("GET /healthz: %v", err)
	}
	defer func() {
		if closeErr := resp.Body.Close(); closeErr != nil {
			t.Errorf("close healthz response body: %v", closeErr)
		}
	}()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /healthz status = %d, want 200", resp.StatusCode)
	}
}

func TestScenario1CertAndSecretWatchFlow(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(NewHandler(nil))
	defer srv.Close()

	preset, ok := presets.Get(faberv1alpha1.PolicyPresetCertAndSecretWatch)
	if !ok {
		t.Fatal("preset cert-and-secret-watch not found")
	}
	submitTool, err := schema.BuildSubmitResultTool(preset.DefaultSpec.OutputSchema.Raw)
	if err != nil {
		t.Fatalf("BuildSubmitResultTool: %v", err)
	}
	validator, err := schema.Compile(preset.DefaultSpec.OutputSchema.Raw)
	if err != nil {
		t.Fatalf("compile cert-and-secret-watch schema: %v", err)
	}

	client := llm.NewOpenAIClient(llm.ClientConfig{
		BaseURL: srv.URL,
		APIKey:  "test-key",
	})
	tools := []llm.ToolDefinition{
		{
			Name:        "k8s_list",
			Description: "List Kubernetes resources",
			Parameters:  json.RawMessage(`{"type":"object","required":["resource"],"properties":{"resource":{"type":"string"}}}`),
		},
		submitTool,
	}

	ctx := context.Background()
	resp1, err := client.Generate(ctx, llm.Request{
		Model:        "mock-primary",
		SystemPrompt: preset.DefaultSpec.SystemPrompt,
		Messages:     []llm.Message{{Role: llm.RoleUser, Content: `{"trigger":"manual"}`}},
		Tools:        tools,
	})
	if err != nil {
		t.Fatalf("turn 1 Generate: %v", err)
	}
	if resp1.Usage.CostUSD != 0 {
		t.Fatalf("turn 1 cost = %v, want 0", resp1.Usage.CostUSD)
	}
	if len(resp1.ToolCalls) != 1 || resp1.ToolCalls[0].Name != "k8s_list" {
		t.Fatalf("turn 1 tool calls = %+v, want single k8s_list call", resp1.ToolCalls)
	}

	resp2, err := client.Generate(ctx, llm.Request{
		Model:        "mock-primary",
		SystemPrompt: preset.DefaultSpec.SystemPrompt,
		Messages: []llm.Message{
			{Role: llm.RoleUser, Content: `{"trigger":"manual"}`},
			{Role: llm.RoleAssistant, ToolCalls: resp1.ToolCalls},
			{Role: llm.RoleTool, ToolCallID: resp1.ToolCalls[0].ID, ToolName: "k8s_list", Content: `{"items":[],"hasMore":false}`},
		},
		Tools: tools,
	})
	if err != nil {
		t.Fatalf("turn 2 Generate: %v", err)
	}
	if len(resp2.ToolCalls) != 1 || resp2.ToolCalls[0].Name != schema.SubmitResultToolName {
		t.Fatalf("turn 2 tool calls = %+v, want submit_result", resp2.ToolCalls)
	}
	if err := validator.Validate(resp2.ToolCalls[0].Arguments); err != nil {
		t.Fatalf("cert-and-secret-watch submit_result arguments failed schema validation: %v\npayload=%s", err, string(resp2.ToolCalls[0].Arguments))
	}

	var parsed struct {
		Action string `json:"action"`
	}
	if err := json.Unmarshal(resp2.ToolCalls[0].Arguments, &parsed); err != nil {
		t.Fatalf("unmarshal submit_result arguments: %v", err)
	}
	if parsed.Action != "noop" && parsed.Action != "notify" {
		t.Fatalf("action = %q, want noop or notify", parsed.Action)
	}
}

func TestScenario3Tier1ManifestFixAndVerifierFlow(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(NewHandler(nil))
	defer srv.Close()

	tier1Schema := faberv1alpha1.DefaultTier1OutputSchema()
	submitTool, err := schema.BuildSubmitResultTool(tier1Schema)
	if err != nil {
		t.Fatalf("BuildSubmitResultTool: %v", err)
	}
	tier1Validator, err := schema.Compile(tier1Schema)
	if err != nil {
		t.Fatalf("compile tier1 schema: %v", err)
	}

	client := llm.NewOpenAIClient(llm.ClientConfig{
		BaseURL: srv.URL,
		APIKey:  "test-key",
	})
	tools := []llm.ToolDefinition{
		{Name: "sandbox_read_file", Parameters: json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}}}`)},
		{Name: "sandbox_write_file", Parameters: json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"},"content":{"type":"string"}}}`)},
		{Name: "sandbox_run_cmd", Parameters: json.RawMessage(`{"type":"object","properties":{"command":{"type":"string"}}}`)},
		submitTool,
	}

	ctx := context.Background()
	history := []llm.Message{
		{Role: llm.RoleUser, Content: `{"targetPath":"kubernetes/apps/demo/deployment.yaml"}`},
	}

	wantSequence := []string{"sandbox_read_file", "sandbox_write_file", "sandbox_run_cmd", schema.SubmitResultToolName}
	var finalSubmitArgs json.RawMessage

	for i, wantTool := range wantSequence {
		resp, err := client.Generate(ctx, llm.Request{
			Model:        "mock-primary",
			SystemPrompt: "Reconcile kubernetes/apps/demo/deployment.yaml to replicas 2.",
			Messages:     history,
			Tools:        tools,
		})
		if err != nil {
			t.Fatalf("turn %d Generate: %v", i+1, err)
		}
		if resp.Usage.CostUSD != 0 {
			t.Fatalf("turn %d cost = %v, want 0", i+1, resp.Usage.CostUSD)
		}
		if len(resp.ToolCalls) != 1 || resp.ToolCalls[0].Name != wantTool {
			t.Fatalf("turn %d tool calls = %+v, want %q", i+1, resp.ToolCalls, wantTool)
		}

		tc := resp.ToolCalls[0]
		switch wantTool {
		case "sandbox_read_file":
			var args struct {
				Path string `json:"path"`
			}
			if err := json.Unmarshal(tc.Arguments, &args); err != nil {
				t.Fatalf("decode sandbox_read_file args: %v", err)
			}
			if args.Path != demoManifestPath {
				t.Fatalf("sandbox_read_file path = %q, want %q", args.Path, demoManifestPath)
			}
		case "sandbox_write_file":
			var args struct {
				Path    string `json:"path"`
				Content string `json:"content"`
			}
			if err := json.Unmarshal(tc.Arguments, &args); err != nil {
				t.Fatalf("decode sandbox_write_file args: %v", err)
			}
			if args.Path != demoManifestPath {
				t.Fatalf("sandbox_write_file path = %q, want %q", args.Path, demoManifestPath)
			}
			if !strings.Contains(args.Content, "replicas: 2") {
				t.Fatalf("sandbox_write_file content missing replicas: 2: %s", args.Content)
			}
		case "sandbox_run_cmd":
			var args struct {
				Command string `json:"command"`
			}
			if err := json.Unmarshal(tc.Arguments, &args); err != nil {
				t.Fatalf("decode sandbox_run_cmd args: %v", err)
			}
			if !strings.Contains(args.Command, "kubeconform") {
				t.Fatalf("sandbox_run_cmd command = %q, want kubeconform command", args.Command)
			}
		case schema.SubmitResultToolName:
			finalSubmitArgs = tc.Arguments
		}

		history = append(history,
			llm.Message{Role: llm.RoleAssistant, ToolCalls: resp.ToolCalls},
			llm.Message{Role: llm.RoleTool, ToolCallID: tc.ID, ToolName: tc.Name, Content: "ok"},
		)
	}

	if err := tier1Validator.Validate(finalSubmitArgs); err != nil {
		t.Fatalf("tier1 submit_result failed schema validation: %v\npayload=%s", err, string(finalSubmitArgs))
	}

	var parsed struct {
		Action     string `json:"action"`
		PRTitle    string `json:"prTitle"`
		Summary    string `json:"summary"`
		RootCause  string `json:"rootCause"`
		TargetPath string `json:"targetPath"`
	}
	if err := json.Unmarshal(finalSubmitArgs, &parsed); err != nil {
		t.Fatalf("unmarshal tier1 output: %v", err)
	}
	if parsed.Action != "open_pr" || parsed.PRTitle == "" || parsed.Summary == "" || parsed.RootCause == "" || parsed.TargetPath != demoManifestPath {
		t.Fatalf("unexpected tier1 output: %+v", parsed)
	}

	// Independent verifier turn (toolless strict json_schema).
	verifierSchema := []byte(`{
		"type": "object",
		"required": ["approved", "summary", "issues"],
		"additionalProperties": false,
		"properties": {
			"approved": {"type": "boolean"},
			"summary": {"type": "string"},
			"issues": {"type": "array", "items": {"type": "string"}}
		}
	}`)
	rf, err := schema.BuildResponseFormat("verifier_verdict", verifierSchema)
	if err != nil {
		t.Fatalf("BuildResponseFormat: %v", err)
	}
	verValidator, err := schema.Compile(verifierSchema)
	if err != nil {
		t.Fatalf("compile verifier schema: %v", err)
	}

	verResp, err := client.Generate(ctx, llm.Request{
		Model:          "mock-verifier",
		SystemPrompt:   "You are an independent GitOps change verifier reviewing a proposed diff.",
		Messages:       []llm.Message{{Role: llm.RoleUser, Content: "diff: +replicas: 2"}},
		ResponseFormat: rf,
	})
	if err != nil {
		t.Fatalf("verifier Generate: %v", err)
	}
	if verResp.Usage.CostUSD != 0 {
		t.Fatalf("verifier cost = %v, want 0", verResp.Usage.CostUSD)
	}
	if err := verValidator.Validate([]byte(verResp.Content)); err != nil {
		t.Fatalf("verifier verdict failed schema validation: %v\npayload=%s", err, verResp.Content)
	}

	var verdict VerifierVerdict
	if err := json.Unmarshal([]byte(verResp.Content), &verdict); err != nil {
		t.Fatalf("unmarshal verifier verdict: %v", err)
	}
	if !verdict.Approved || verdict.Summary == "" || len(verdict.Issues) != 0 {
		t.Fatalf("unexpected verifier verdict: %+v", verdict)
	}
}

func TestDefaultTier0Fallback(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(NewHandler(nil))
	defer srv.Close()

	tier0Schema := faberv1alpha1.DefaultTier0OutputSchema()
	validator, err := schema.Compile(tier0Schema)
	if err != nil {
		t.Fatalf("compile tier0 schema: %v", err)
	}
	rf, err := schema.BuildResponseFormat("tier0_output", tier0Schema)
	if err != nil {
		t.Fatalf("BuildResponseFormat: %v", err)
	}

	client := llm.NewOpenAIClient(llm.ClientConfig{
		BaseURL: srv.URL,
		APIKey:  "test-key",
	})
	resp, err := client.Generate(context.Background(), llm.Request{
		Model:          "mock-primary",
		SystemPrompt:   "Inspect pods for drift.",
		Messages:       []llm.Message{{Role: llm.RoleUser, Content: `{}`}},
		ResponseFormat: rf,
	})
	if err != nil {
		t.Fatalf("default tier0 Generate: %v", err)
	}
	if err := validator.Validate([]byte(resp.Content)); err != nil {
		t.Fatalf("default tier0 output failed schema validation: %v\npayload=%s", err, resp.Content)
	}
}

func TestScenario4ManifestsAndMockLLMFlows(t *testing.T) {
	t.Parallel()

	manifestDir := filepath.Join("..", "manifests")
	files, err := filepath.Glob(filepath.Join(manifestDir, "*.yaml"))
	if err != nil {
		t.Fatalf("glob manifests: %v", err)
	}
	if len(files) < 3 {
		t.Fatalf("expected at least 3 Scenario 4 manifest files in %s, got %d", manifestDir, len(files))
	}

	pcEval, err := precheck.NewEvaluator(precheck.EvaluatorConfig{})
	if err != nil {
		t.Fatalf("NewEvaluator: %v", err)
	}
	celEval, err := trigger.NewCELEvaluator()
	if err != nil {
		t.Fatalf("NewCELEvaluator: %v", err)
	}

	policies := make(map[string]*faberv1alpha1.MaintenancePolicy)
	profiles := make(map[string]*faberv1alpha1.ActionProfile)
	var sawRole, sawRoleBinding, sawNamespace bool

	for _, file := range files {
		raw, readErr := os.ReadFile(file)
		if readErr != nil {
			t.Fatalf("read %s: %v", file, readErr)
		}
		docs := bytes.Split(raw, []byte("\n---"))
		for idx, doc := range docs {
			trimmed := bytes.TrimSpace(doc)
			if len(trimmed) == 0 {
				continue
			}
			var meta struct {
				Kind string `json:"kind"`
			}
			if uErr := sigsyaml.Unmarshal(trimmed, &meta); uErr != nil {
				t.Fatalf("%s doc[%d] decode kind: %v", file, idx, uErr)
			}
			switch meta.Kind {
			case "Namespace":
				var ns corev1.Namespace
				if uErr := sigsyaml.UnmarshalStrict(trimmed, &ns); uErr != nil {
					t.Fatalf("%s doc[%d] unmarshal Namespace: %v", file, idx, uErr)
				}
				sawNamespace = true
			case "Role":
				var role rbacv1.Role
				if uErr := sigsyaml.UnmarshalStrict(trimmed, &role); uErr != nil {
					t.Fatalf("%s doc[%d] unmarshal Role: %v", file, idx, uErr)
				}
				if role.Namespace != "e2e-v140" || len(role.Rules) != 1 {
					t.Fatalf("expected narrow Role in e2e-v140 with 1 rule, got ns=%q rules=%+v", role.Namespace, role.Rules)
				}
				rule := role.Rules[0]
				if !slices.Equal(rule.APIGroups, []string{"apps"}) || !slices.Equal(rule.Resources, []string{"deployments"}) {
					t.Fatalf("expected narrow apps/deployments RBAC rule, got %+v", rule)
				}
				sawRole = true
			case "RoleBinding":
				var rb rbacv1.RoleBinding
				if uErr := sigsyaml.UnmarshalStrict(trimmed, &rb); uErr != nil {
					t.Fatalf("%s doc[%d] unmarshal RoleBinding: %v", file, idx, uErr)
				}
				sawRoleBinding = true
			case "ActionProfile":
				var ap faberv1alpha1.ActionProfile
				if uErr := sigsyaml.UnmarshalStrict(trimmed, &ap); uErr != nil {
					t.Fatalf("%s doc[%d] unmarshal ActionProfile: %v", file, idx, uErr)
				}
				if valErr := faberv1alpha1.ValidateK8sActionConfig(ap.Spec.K8sAction, ap.Spec.TrustMode); valErr != nil {
					t.Fatalf("ActionProfile %s invalid k8sAction: %v", ap.Name, valErr)
				}
				profiles[ap.Name] = &ap
			case "MaintenancePolicy":
				var pol faberv1alpha1.MaintenancePolicy
				if uErr := sigsyaml.UnmarshalStrict(trimmed, &pol); uErr != nil {
					t.Fatalf("%s doc[%d] unmarshal MaintenancePolicy: %v", file, idx, uErr)
				}
				if len(pol.Spec.PreChecks) > 0 {
					if valErr := pcEval.ValidatePreChecks(pol.Spec.PreChecks); valErr != nil {
						t.Fatalf("policy %s invalid preChecks: %v", pol.Name, valErr)
					}
				}
				for _, trig := range pol.Spec.Triggers {
					if trig.PodLog != nil {
						if _, patErr := trigger.CompileSignaturePatterns(trig.PodLog.SignaturePack, trig.PodLog.Patterns); patErr != nil {
							t.Fatalf("policy %s invalid podLog signaturePack: %v", pol.Name, patErr)
						}
					}
				}
				if pol.Spec.OutputSchema != nil {
					if _, scErr := schema.Compile(pol.Spec.OutputSchema.Raw); scErr != nil {
						t.Fatalf("policy %s invalid outputSchema: %v", pol.Name, scErr)
					}
				}
				for _, r := range pol.Spec.Routes {
					if _, celErr := celEval.EvalRouteWhen(r.When, map[string]any{"action": "k8s_action"}); celErr != nil {
						t.Fatalf("policy %s route %s invalid CEL: %v", pol.Name, r.Name, celErr)
					}
				}
				policies[pol.Name] = &pol
			default:
				t.Fatalf("%s doc[%d] unexpected kind %q", file, idx, meta.Kind)
			}
		}
	}

	if !sawNamespace || !sawRole || !sawRoleBinding {
		t.Fatalf("missing RBAC manifests: ns=%t role=%t rb=%t", sawNamespace, sawRole, sawRoleBinding)
	}

	srv := httptest.NewServer(NewHandler(nil))
	defer srv.Close()
	client := llm.NewOpenAIClient(llm.ClientConfig{BaseURL: srv.URL, APIKey: "test-key"})

	// Validate Scenario 4(c) K8sAction rollback response against manifest schema and ActionProfile.
	rollbackPol := policies["e2e-v140-k8s-action-rollback"]
	rollbackAP := profiles["e2e-v140-k8s-profile"]
	if rollbackPol == nil || rollbackAP == nil {
		t.Fatalf("missing Scenario 4(c) manifests: pol=%v ap=%v", rollbackPol, rollbackAP)
	}
	rbValidator, err := schema.Compile(rollbackPol.Spec.OutputSchema.Raw)
	if err != nil {
		t.Fatalf("compile rollback outputSchema: %v", err)
	}
	rbRF, err := schema.BuildResponseFormat("s4_rollback", rollbackPol.Spec.OutputSchema.Raw)
	if err != nil {
		t.Fatalf("BuildResponseFormat rollback: %v", err)
	}
	rbResp, err := client.Generate(context.Background(), llm.Request{
		Model:          "mock-primary",
		SystemPrompt:   rollbackPol.Spec.SystemPrompt,
		Messages:       []llm.Message{{Role: llm.RoleUser, Content: `{"triggerSource":"pod_log","name":"e2e-error-app"}`}},
		ResponseFormat: rbRF,
	})
	if err != nil {
		t.Fatalf("Scenario 4(c) Generate: %v", err)
	}
	if rbResp.Usage.CostUSD != 0 {
		t.Fatalf("Scenario 4(c) cost = %v, want 0", rbResp.Usage.CostUSD)
	}
	if err := rbValidator.Validate([]byte(rbResp.Content)); err != nil {
		t.Fatalf("Scenario 4(c) response failed schema validation: %v\npayload=%s", err, rbResp.Content)
	}
	var rbOut struct {
		Action    string                  `json:"action"`
		K8sAction action.K8sActionRequest `json:"k8sAction"`
	}
	if err := json.Unmarshal([]byte(rbResp.Content), &rbOut); err != nil {
		t.Fatalf("decode Scenario 4(c) response: %v", err)
	}
	if rbOut.Action != "k8s_action" {
		t.Fatalf("Scenario 4(c) action = %q, want k8s_action", rbOut.Action)
	}
	if err := action.ValidateK8sActionRequest(rollbackAP.Spec.K8sAction, rbOut.K8sAction); err != nil {
		t.Fatalf("Scenario 4(c) k8sAction rejected by ActionProfile: %v", err)
	}

	// Validate Scenario 4(e) Shadow Observe response against manifest schema and ActionProfile.
	obsPol := policies["e2e-v140-shadow-observe"]
	obsAP := profiles["e2e-v140-observe-profile"]
	if obsPol == nil || obsAP == nil {
		t.Fatalf("missing Scenario 4(e) manifests: pol=%v ap=%v", obsPol, obsAP)
	}
	obsValidator, err := schema.Compile(obsPol.Spec.OutputSchema.Raw)
	if err != nil {
		t.Fatalf("compile observe outputSchema: %v", err)
	}
	obsRF, err := schema.BuildResponseFormat("s4_observe", obsPol.Spec.OutputSchema.Raw)
	if err != nil {
		t.Fatalf("BuildResponseFormat observe: %v", err)
	}
	obsResp, err := client.Generate(context.Background(), llm.Request{
		Model:          "mock-primary",
		SystemPrompt:   obsPol.Spec.SystemPrompt,
		Messages:       []llm.Message{{Role: llm.RoleUser, Content: `{"triggerSource":"manual"}`}},
		ResponseFormat: obsRF,
	})
	if err != nil {
		t.Fatalf("Scenario 4(e) Generate: %v", err)
	}
	if obsResp.Usage.CostUSD != 0 {
		t.Fatalf("Scenario 4(e) cost = %v, want 0", obsResp.Usage.CostUSD)
	}
	if err := obsValidator.Validate([]byte(obsResp.Content)); err != nil {
		t.Fatalf("Scenario 4(e) response failed schema validation: %v\npayload=%s", err, obsResp.Content)
	}
	var obsOut struct {
		Action    string                  `json:"action"`
		K8sAction action.K8sActionRequest `json:"k8sAction"`
	}
	if err := json.Unmarshal([]byte(obsResp.Content), &obsOut); err != nil {
		t.Fatalf("decode Scenario 4(e) response: %v", err)
	}
	if err := action.ValidateK8sActionRequest(obsAP.Spec.K8sAction, obsOut.K8sAction); err != nil {
		t.Fatalf("Scenario 4(e) k8sAction rejected by ActionProfile: %v", err)
	}
}
