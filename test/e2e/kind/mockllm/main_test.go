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
	"time"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	sigsyaml "sigs.k8s.io/yaml"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/engine/llm"
	"github.com/faberops/faber/internal/engine/schema"
	"github.com/faberops/faber/internal/eval"
	"github.com/faberops/faber/internal/operator/action"
	"github.com/faberops/faber/internal/operator/precheck"
	"github.com/faberops/faber/internal/operator/trigger"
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

	pb, err := eval.LoadPlaybook(filepath.Join("..", "..", "..", "..", "config", "samples", "cert-and-secret-watch-policy.yaml"))
	if err != nil {
		t.Fatalf("load cert-and-secret-watch playbook: %v", err)
	}
	submitTool, err := schema.BuildSubmitResultTool(pb.Spec.OutputSchema.Raw)
	if err != nil {
		t.Fatalf("BuildSubmitResultTool: %v", err)
	}
	validator, err := schema.Compile(pb.Spec.OutputSchema.Raw)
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
		SystemPrompt: pb.Spec.Prompt,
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
		SystemPrompt: pb.Spec.Prompt,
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

	tier1Schema := []byte(`{"type":"object","required":["action","summary"],"properties":{"action":{"type":"string","enum":["noop","notify","open_pr"]},"prTitle":{"type":"string"},"summary":{"type":"string"},"rootCause":{"type":"string"},"targetPath":{"type":"string"},"lesson":{"type":"string"},"suggestedRule":{"type":"string"}}}`)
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

	tier0Schema := []byte(`{"type":"object","required":["action","summary"],"properties":{"action":{"type":"string","enum":["noop","notify"]},"summary":{"type":"string"},"rootCause":{"type":"string"},"lesson":{"type":"string"},"suggestedRule":{"type":"string"}}}`)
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

	playbooks := make(map[string]*faberv1beta1.Playbook)
	automations := make(map[string]*faberv1beta1.Automation)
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
			case "TrustPolicy":
				var tp faberv1beta1.TrustPolicy
				if uErr := sigsyaml.UnmarshalStrict(trimmed, &tp); uErr != nil {
					t.Fatalf("%s doc[%d] unmarshal TrustPolicy: %v", file, idx, uErr)
				}
			case "Automation":
				var auto faberv1beta1.Automation
				if uErr := sigsyaml.UnmarshalStrict(trimmed, &auto); uErr != nil {
					t.Fatalf("%s doc[%d] unmarshal Automation: %v", file, idx, uErr)
				}
				automations[auto.Name] = &auto
			case "Playbook":
				var pb faberv1beta1.Playbook
				if uErr := sigsyaml.UnmarshalStrict(trimmed, &pb); uErr != nil {
					t.Fatalf("%s doc[%d] unmarshal Playbook: %v", file, idx, uErr)
				}
				if len(pb.Spec.PreChecks) > 0 {
					if valErr := pcEval.ValidatePreChecks(pb.Spec.PreChecks); valErr != nil {
						t.Fatalf("playbook %s invalid preChecks: %v", pb.Name, valErr)
					}
				}
				for _, trig := range pb.Spec.Triggers {
					if trig.Connector != nil && trig.Connector.SignaturePack != "" {
						if _, patErr := trigger.CompileSignaturePatterns(trig.Connector.SignaturePack, nil); patErr != nil {
							t.Fatalf("playbook %s invalid connector signaturePack: %v", pb.Name, patErr)
						}
					}
				}
				if pb.Spec.OutputSchema != nil {
					if _, scErr := schema.Compile(pb.Spec.OutputSchema.Raw); scErr != nil {
						t.Fatalf("playbook %s invalid outputSchema: %v", pb.Name, scErr)
					}
				}
				for _, r := range pb.Spec.Routes {
					if _, celErr := celEval.EvalRouteWhen(r.When, map[string]any{"action": "k8s_action"}); celErr != nil {
						t.Fatalf("playbook %s route %s invalid CEL: %v", pb.Name, r.Name, celErr)
					}
				}
				playbooks[pb.Name] = &pb
			default:
				t.Fatalf("%s doc[%d] unexpected kind %q", file, idx, meta.Kind)
			}
		}
	}

	if !sawNamespace || !sawRole || !sawRoleBinding {
		t.Fatalf("missing RBAC manifests: ns=%t role=%t rb=%t", sawNamespace, sawRole, sawRoleBinding)
	}
	if len(automations) == 0 {
		t.Fatal("expected Scenario 4 Automations")
	}

	srv := httptest.NewServer(NewHandler(nil))
	defer srv.Close()
	client := llm.NewOpenAIClient(llm.ClientConfig{BaseURL: srv.URL, APIKey: "test-key"})

	rollbackPB := playbooks["e2e-v140-k8s-action-rollback"]
	if rollbackPB == nil || len(rollbackPB.Spec.Actions) == 0 {
		t.Fatalf("missing Scenario 4(c) playbook: %v", rollbackPB)
	}
	rbValidator, err := schema.Compile(rollbackPB.Spec.OutputSchema.Raw)
	if err != nil {
		t.Fatalf("compile rollback outputSchema: %v", err)
	}
	rbRF, err := schema.BuildResponseFormat("s4_rollback", rollbackPB.Spec.OutputSchema.Raw)
	if err != nil {
		t.Fatalf("BuildResponseFormat rollback: %v", err)
	}
	rbResp, err := client.Generate(context.Background(), llm.Request{
		Model:          "mock-primary",
		SystemPrompt:   rollbackPB.Spec.Prompt,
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
	if err := action.ValidateK8sActionRequest(action.K8sActionPolicyFromPlaybookAction(&rollbackPB.Spec.Actions[0]), rbOut.K8sAction); err != nil {
		t.Fatalf("Scenario 4(c) k8sAction rejected by PlaybookAction: %v", err)
	}

	obsPB := playbooks["e2e-v140-shadow-observe"]
	if obsPB == nil || len(obsPB.Spec.Actions) == 0 {
		t.Fatalf("missing Scenario 4(e) playbook: %v", obsPB)
	}
	obsValidator, err := schema.Compile(obsPB.Spec.OutputSchema.Raw)
	if err != nil {
		t.Fatalf("compile observe outputSchema: %v", err)
	}
	obsRF, err := schema.BuildResponseFormat("s4_observe", obsPB.Spec.OutputSchema.Raw)
	if err != nil {
		t.Fatalf("BuildResponseFormat observe: %v", err)
	}
	obsResp, err := client.Generate(context.Background(), llm.Request{
		Model:          "mock-primary",
		SystemPrompt:   obsPB.Spec.Prompt,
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
	if err := action.ValidateK8sActionRequest(action.K8sActionPolicyFromPlaybookAction(&obsPB.Spec.Actions[0]), obsOut.K8sAction); err != nil {
		t.Fatalf("Scenario 4(e) k8sAction rejected by PlaybookAction: %v", err)
	}
}

func TestScenario5ManifestsAndMockLLMRoutes(t *testing.T) {
	t.Parallel()

	raw, err := os.ReadFile(filepath.Join("..", "manifests", "scenario5-policies.yaml"))
	if err != nil {
		t.Fatalf("read scenario5-policies.yaml: %v", err)
	}

	celEval, err := trigger.NewCELEvaluator()
	if err != nil {
		t.Fatalf("NewCELEvaluator: %v", err)
	}

	playbooks := make(map[string]*faberv1beta1.Playbook)
	automations := make(map[string]*faberv1beta1.Automation)

	for idx, doc := range strings.Split(string(raw), "\n---") {
		trimmed := strings.TrimSpace(doc)
		if trimmed == "" {
			continue
		}
		var meta struct {
			Kind string `json:"kind"`
		}
		if unmarshalErr := sigsyaml.Unmarshal([]byte(trimmed), &meta); unmarshalErr != nil {
			t.Fatalf("scenario5-policies.yaml doc[%d] decode kind: %v", idx, unmarshalErr)
		}
		switch meta.Kind {
		case "Automation":
			var auto faberv1beta1.Automation
			if unmarshalErr := sigsyaml.UnmarshalStrict([]byte(trimmed), &auto); unmarshalErr != nil {
				t.Fatalf("scenario5-policies.yaml doc[%d] strict Automation: %v", idx, unmarshalErr)
			}
			automations[auto.Name] = &auto
		case "Playbook":
			var pb faberv1beta1.Playbook
			if unmarshalErr := sigsyaml.UnmarshalStrict([]byte(trimmed), &pb); unmarshalErr != nil {
				t.Fatalf("scenario5-policies.yaml doc[%d] strict Playbook: %v", idx, unmarshalErr)
			}
			if pb.Spec.OutputSchema != nil {
				if _, scErr := schema.Compile(pb.Spec.OutputSchema.Raw); scErr != nil {
					t.Fatalf("playbook %s invalid outputSchema: %v", pb.Name, scErr)
				}
			}
			for _, r := range pb.Spec.Routes {
				if _, celErr := celEval.EvalRouteWhen(r.When, map[string]any{"action": "k8s_action"}); celErr != nil {
					t.Fatalf("playbook %s route %s invalid CEL: %v", pb.Name, r.Name, celErr)
				}
			}
			playbooks[pb.Name] = &pb
		default:
			t.Fatalf("scenario5-policies.yaml doc[%d] unexpected kind %q", idx, meta.Kind)
		}
	}

	hitlPB := playbooks["e2e-v150-learning-hitl"]
	hitlAuto := automations["e2e-v150-learning-hitl"]
	corrPB := playbooks["e2e-v150-correlated-burst"]
	corrAuto := automations["e2e-v150-correlated-burst"]
	if hitlPB == nil || hitlAuto == nil || corrPB == nil || corrAuto == nil {
		t.Fatalf("missing Scenario 5 manifests: hitlPB=%v hitlAuto=%v corrPB=%v corrAuto=%v", hitlPB, hitlAuto, corrPB, corrAuto)
	}
	if len(hitlAuto.Spec.RepositoryRefs) == 0 || hitlAuto.Spec.RepositoryRefs[0].Name != "e2e-forgejo-repo" {
		t.Fatalf("e2e-v150-learning-hitl repositoryRefs = %+v, want e2e-forgejo-repo", hitlAuto.Spec.RepositoryRefs)
	}

	if corrAuto.Spec.Overrides == nil || corrAuto.Spec.Overrides.Correlation == nil {
		t.Fatal("missing correlation override on e2e-v150-correlated-burst")
	}
	corrCfg := corrAuto.Spec.Overrides.Correlation
	if !corrCfg.Enabled || corrCfg.Window == nil || corrCfg.Window.Duration != 5*time.Second || corrCfg.GroupBy != "signature" || corrCfg.MaxGroupSize != 10 {
		t.Fatalf("unexpected correlation config: %+v", corrCfg)
	}
	if len(corrPB.Spec.Triggers) != 1 || corrPB.Spec.Triggers[0].Webhook == nil {
		t.Fatalf("expected 1 webhook trigger on e2e-v150-correlated-burst, got %+v", corrPB.Spec.Triggers)
	}
	sampleCE := map[string]any{
		"specversion": "1.0",
		"id":          "ce-s5-billing-api",
		"source":      "svc/billing-api",
		"type":        "dev.faberops.app.incident",
		"data": map[string]any{
			"signature": "db-pool-exhausted",
			"namespace": "e2e-v140",
			"service":   "billing-api",
			"summary":   "billing-api hit db-pool-exhausted",
		},
	}
	mappedRaw, err := celEval.EvalInput(corrPB.Spec.Triggers[0].Webhook.Input, sampleCE, map[string]string{})
	if err != nil {
		t.Fatalf("EvalInput on Scenario 5(b) webhook CEL: %v", err)
	}
	var mapped map[string]any
	if err := json.Unmarshal(mappedRaw, &mapped); err != nil {
		t.Fatalf("unmarshal mapped CloudEvent input: %v", err)
	}
	if mapped["signature"] != "db-pool-exhausted" || mapped["name"] != "billing-api" || mapped["kind"] != "Deployment" || mapped["namespace"] != "e2e-v140" {
		t.Fatalf("unexpected mapped CloudEvent input: %+v", mapped)
	}

	srv := httptest.NewServer(NewHandler(nil))
	defer srv.Close()
	client := llm.NewOpenAIClient(llm.ClientConfig{BaseURL: srv.URL, APIKey: "test-key"})

	hitlValidator, err := schema.Compile(hitlPB.Spec.OutputSchema.Raw)
	if err != nil {
		t.Fatalf("compile hitl outputSchema: %v", err)
	}
	hitlRF, err := schema.BuildResponseFormat("s5_hitl", hitlPB.Spec.OutputSchema.Raw)
	if err != nil {
		t.Fatalf("BuildResponseFormat s5_hitl: %v", err)
	}
	hitlResp, err := client.Generate(context.Background(), llm.Request{
		Model:          "mock-primary",
		SystemPrompt:   hitlPB.Spec.Prompt,
		Messages:       []llm.Message{{Role: llm.RoleUser, Content: `{"triggerSource":"manual"}`}},
		ResponseFormat: hitlRF,
	})
	if err != nil {
		t.Fatalf("Scenario 5(a) Generate: %v", err)
	}
	if hitlResp.Usage.CostUSD != 0 {
		t.Fatalf("Scenario 5(a) cost = %v, want 0", hitlResp.Usage.CostUSD)
	}
	if err := hitlValidator.Validate([]byte(hitlResp.Content)); err != nil {
		t.Fatalf("Scenario 5(a) response failed schema validation: %v\npayload=%s", err, hitlResp.Content)
	}
	var hitlOut struct {
		Action    string                  `json:"action"`
		K8sAction action.K8sActionRequest `json:"k8sAction"`
	}
	if err := json.Unmarshal([]byte(hitlResp.Content), &hitlOut); err != nil {
		t.Fatalf("decode Scenario 5(a) response: %v", err)
	}
	if err := action.ValidateK8sActionRequest(action.K8sActionPolicyFromPlaybookAction(&hitlPB.Spec.Actions[0]), hitlOut.K8sAction); err != nil {
		t.Fatalf("Scenario 5(a) k8sAction rejected by PlaybookAction: %v", err)
	}

	corrValidator, err := schema.Compile(corrPB.Spec.OutputSchema.Raw)
	if err != nil {
		t.Fatalf("compile corr outputSchema: %v", err)
	}
	corrRF, err := schema.BuildResponseFormat("s5_corr", corrPB.Spec.OutputSchema.Raw)
	if err != nil {
		t.Fatalf("BuildResponseFormat s5_corr: %v", err)
	}
	corrResp, err := client.Generate(context.Background(), llm.Request{
		Model:          "mock-primary",
		SystemPrompt:   corrPB.Spec.Prompt,
		Messages:       []llm.Message{{Role: llm.RoleUser, Content: `{"signature":"db-pool-exhausted","correlation":{"absorbedCount":3}}`}},
		ResponseFormat: corrRF,
	})
	if err != nil {
		t.Fatalf("Scenario 5(b) Generate: %v", err)
	}
	if corrResp.Usage.CostUSD != 0 {
		t.Fatalf("Scenario 5(b) cost = %v, want 0", corrResp.Usage.CostUSD)
	}
	if err := corrValidator.Validate([]byte(corrResp.Content)); err != nil {
		t.Fatalf("Scenario 5(b) response failed schema validation: %v\npayload=%s", err, corrResp.Content)
	}
}

func TestMockLLMScenario6Policies(t *testing.T) {
	hubRaw, err := os.ReadFile(filepath.Join("..", "manifests", "scenario6-policies.yaml"))
	if err != nil {
		t.Fatalf("read scenario6-policies.yaml: %v", err)
	}

	var (
		aclTP   *faberv1beta1.TrustPolicy
		aclPB   *faberv1beta1.Playbook
		aclAuto *faberv1beta1.Automation
	)
	for _, doc := range strings.Split(string(hubRaw), "\n---\n") {
		trimmed := strings.TrimSpace(doc)
		if trimmed == "" {
			continue
		}
		var meta struct {
			Kind string `json:"kind"`
		}
		if err := sigsyaml.Unmarshal([]byte(trimmed), &meta); err != nil {
			t.Fatalf("unmarshal kind: %v", err)
		}
		switch meta.Kind {
		case "TrustPolicy":
			var tp faberv1beta1.TrustPolicy
			if err := sigsyaml.UnmarshalStrict([]byte(trimmed), &tp); err != nil {
				t.Fatalf("unmarshal TrustPolicy: %v", err)
			}
			aclTP = &tp
		case "Playbook":
			var pb faberv1beta1.Playbook
			if err := sigsyaml.UnmarshalStrict([]byte(trimmed), &pb); err != nil {
				t.Fatalf("unmarshal Playbook: %v", err)
			}
			aclPB = &pb
		case "Automation":
			var auto faberv1beta1.Automation
			if err := sigsyaml.UnmarshalStrict([]byte(trimmed), &auto); err != nil {
				t.Fatalf("unmarshal Automation: %v", err)
			}
			aclAuto = &auto
		}
	}
	if aclTP == nil || aclPB == nil || aclAuto == nil {
		t.Fatalf("missing Scenario 6 Hub manifests: tp=%v pb=%v auto=%v", aclTP != nil, aclPB != nil, aclAuto != nil)
	}
	if aclTP.Spec.Approvers == nil || !aclTP.Spec.Approvers.RequireDistinctApprover || aclTP.Spec.Approvers.MinVotes != 2 {
		t.Fatalf("unexpected Scenario 6 Hub TrustPolicy Approvers: %+v", aclTP.Spec.Approvers)
	}

	spokeRaw, err := os.ReadFile(filepath.Join("..", "manifests", "scenario6-spoke-policies.yaml"))
	if err != nil {
		t.Fatalf("read scenario6-spoke-policies.yaml: %v", err)
	}
	var (
		spokeTP *faberv1beta1.TrustPolicy
		spokePB *faberv1beta1.Playbook
	)
	for _, doc := range strings.Split(string(spokeRaw), "\n---\n") {
		trimmed := strings.TrimSpace(doc)
		if trimmed == "" {
			continue
		}
		var meta struct {
			Kind string `json:"kind"`
		}
		if err := sigsyaml.Unmarshal([]byte(trimmed), &meta); err != nil {
			t.Fatalf("unmarshal spoke kind: %v", err)
		}
		switch meta.Kind {
		case "TrustPolicy":
			var tp faberv1beta1.TrustPolicy
			if err := sigsyaml.UnmarshalStrict([]byte(trimmed), &tp); err != nil {
				t.Fatalf("unmarshal spoke TrustPolicy: %v", err)
			}
			spokeTP = &tp
		case "Playbook":
			var pb faberv1beta1.Playbook
			if err := sigsyaml.UnmarshalStrict([]byte(trimmed), &pb); err != nil {
				t.Fatalf("unmarshal spoke Playbook: %v", err)
			}
			spokePB = &pb
		}
	}
	if spokeTP == nil || spokePB == nil || spokeTP.Spec.Approvers == nil || spokeTP.Spec.Approvers.MinVotes != 1 {
		t.Fatalf("unexpected Scenario 6 Spoke manifests: tp=%+v pb=%v", spokeTP, spokePB != nil)
	}

	srv := httptest.NewServer(NewHandler(nil))
	defer srv.Close()
	client := llm.NewOpenAIClient(llm.ClientConfig{BaseURL: srv.URL, APIKey: "test-key"})

	aclValidator, err := schema.Compile(aclPB.Spec.OutputSchema.Raw)
	if err != nil {
		t.Fatalf("compile acl outputSchema: %v", err)
	}
	aclRF, err := schema.BuildResponseFormat("s6_acl", aclPB.Spec.OutputSchema.Raw)
	if err != nil {
		t.Fatalf("BuildResponseFormat s6_acl: %v", err)
	}
	aclResp, err := client.Generate(context.Background(), llm.Request{
		Model:          "mock-primary",
		SystemPrompt:   aclPB.Spec.Prompt,
		Messages:       []llm.Message{{Role: llm.RoleUser, Content: `{"triggerSource":"api"}`}},
		ResponseFormat: aclRF,
	})
	if err != nil {
		t.Fatalf("Scenario 6(b) Generate: %v", err)
	}
	if aclResp.Usage.CostUSD != 0 {
		t.Fatalf("Scenario 6(b) cost = %v, want 0", aclResp.Usage.CostUSD)
	}
	if err := aclValidator.Validate([]byte(aclResp.Content)); err != nil {
		t.Fatalf("Scenario 6(b) response failed schema validation: %v\npayload=%s", err, aclResp.Content)
	}
	var aclOut struct {
		Action    string                  `json:"action"`
		K8sAction action.K8sActionRequest `json:"k8sAction"`
	}
	if err := json.Unmarshal([]byte(aclResp.Content), &aclOut); err != nil {
		t.Fatalf("decode Scenario 6(b) response: %v", err)
	}
	if err := action.ValidateK8sActionRequest(action.K8sActionPolicyFromPlaybookAction(&aclPB.Spec.Actions[0]), aclOut.K8sAction); err != nil {
		t.Fatalf("Scenario 6(b) k8sAction rejected by PlaybookAction: %v", err)
	}

	spokeValidator, err := schema.Compile(spokePB.Spec.OutputSchema.Raw)
	if err != nil {
		t.Fatalf("compile spoke outputSchema: %v", err)
	}
	spokeRF, err := schema.BuildResponseFormat("s6_spoke", spokePB.Spec.OutputSchema.Raw)
	if err != nil {
		t.Fatalf("BuildResponseFormat s6_spoke: %v", err)
	}
	spokeResp, err := client.Generate(context.Background(), llm.Request{
		Model:          "mock-primary",
		SystemPrompt:   spokePB.Spec.Prompt,
		Messages:       []llm.Message{{Role: llm.RoleUser, Content: `{"triggerSource":"manual"}`}},
		ResponseFormat: spokeRF,
	})
	if err != nil {
		t.Fatalf("Scenario 6(c) Generate: %v", err)
	}
	if spokeResp.Usage.CostUSD != 0 {
		t.Fatalf("Scenario 6(c) cost = %v, want 0", spokeResp.Usage.CostUSD)
	}
	if err := spokeValidator.Validate([]byte(spokeResp.Content)); err != nil {
		t.Fatalf("Scenario 6(c) response failed schema validation: %v\npayload=%s", err, spokeResp.Content)
	}
}
