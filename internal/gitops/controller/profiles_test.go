package controller

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	sigsyaml "sigs.k8s.io/yaml"

	faberv1alpha1 "github.com/faberops/faber/api/v1alpha1"
	"github.com/faberops/faber/internal/engine/llm"
	"github.com/faberops/faber/internal/engine/sandbox"
	"github.com/faberops/faber/internal/observability"
	"github.com/faberops/faber/internal/store"
)

func TestModelProfileReconciler(t *testing.T) {
	ctx := context.Background()
	scheme := newControllerScheme(t)

	apiSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "faber-litellm", Namespace: "faber"},
		Data:       map[string][]byte{"apiKey": []byte("sk-test")},
	}
	validProfile := &faberv1alpha1.ModelProfile{
		ObjectMeta: metav1.ObjectMeta{Name: "default-flash", Namespace: "faber", Generation: 1},
		Spec: faberv1alpha1.ModelProfileSpec{
			Endpoint: faberv1alpha1.ModelEndpointConfig{
				BaseURL:         "http://litellm.ai.svc.cluster.local:4000/v1",
				Protocol:        faberv1alpha1.ModelProtocolOpenAI,
				APIKeySecretRef: faberv1alpha1.SecretKeyRef{Name: "faber-litellm", Key: "apiKey"},
			},
			Primary:         "opencode-go/deepseek-v4.1-flash",
			Verifier:        "minimax/MiniMax-M3.1-Flash",
			MaxOutputTokens: 4096,
			DefaultLimits: &faberv1alpha1.RunLimits{
				MaxSteps:   30,
				MaxCostUSD: "0.20",
			},
		},
	}
	missingSecretProfile := &faberv1alpha1.ModelProfile{
		ObjectMeta: metav1.ObjectMeta{Name: "missing-secret", Namespace: "faber", Generation: 1},
		Spec: faberv1alpha1.ModelProfileSpec{
			Endpoint: faberv1alpha1.ModelEndpointConfig{
				BaseURL:         "http://litellm.ai.svc.cluster.local:4000/v1",
				APIKeySecretRef: faberv1alpha1.SecretKeyRef{Name: "does-not-exist", Key: "apiKey"},
			},
			Primary: "opencode-go/deepseek-v4.1-flash",
		},
	}
	invalidURLProfile := &faberv1alpha1.ModelProfile{
		ObjectMeta: metav1.ObjectMeta{Name: "invalid-url", Namespace: "faber", Generation: 1},
		Spec: faberv1alpha1.ModelProfileSpec{
			Endpoint: faberv1alpha1.ModelEndpointConfig{
				BaseURL:         "ftp://bad-scheme.local",
				APIKeySecretRef: faberv1alpha1.SecretKeyRef{Name: "faber-litellm", Key: "apiKey"},
			},
			Primary: "opencode-go/deepseek-v4.1-flash",
		},
	}

	cl := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&faberv1alpha1.ModelProfile{}).
		WithObjects(apiSecret, validProfile, missingSecretProfile, invalidURLProfile).
		Build()

	rec := &ModelProfileReconciler{Client: cl, Scheme: scheme}

	for _, tc := range []struct {
		name      string
		wantReady bool
		wantMsg   string
	}{
		{name: "default-flash", wantReady: true, wantMsg: "verified"},
		{name: "missing-secret", wantReady: false, wantMsg: "does-not-exist"},
		{name: "invalid-url", wantReady: false, wantMsg: "http or https URL"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := rec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "faber", Name: tc.name}}); err != nil {
				t.Fatalf("Reconcile(%s): %v", tc.name, err)
			}
			var got faberv1alpha1.ModelProfile
			if err := cl.Get(ctx, types.NamespacedName{Namespace: "faber", Name: tc.name}, &got); err != nil {
				t.Fatalf("Get(%s): %v", tc.name, err)
			}
			if got.Status.Ready != tc.wantReady {
				t.Fatalf("%s Ready = %t, want %t (conditions=%+v)", tc.name, got.Status.Ready, tc.wantReady, got.Status.Conditions)
			}
			if len(got.Status.Conditions) == 0 || !strings.Contains(got.Status.Conditions[0].Message, tc.wantMsg) {
				t.Fatalf("%s condition message = %+v, want substring %q", tc.name, got.Status.Conditions, tc.wantMsg)
			}
		})
	}
}

func TestToolProfileReconciler(t *testing.T) {
	ctx := context.Background()
	scheme := newControllerScheme(t)

	authSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "mcp-auth", Namespace: "faber"},
		Data:       map[string][]byte{"token": []byte("bearer-xyz")},
	}
	validTP := &faberv1alpha1.ToolProfile{
		ObjectMeta: metav1.ObjectMeta{Name: "obs-readonly", Namespace: "faber", Generation: 1},
		Spec: faberv1alpha1.ToolProfileSpec{
			MCP: []faberv1alpha1.MCPServerConfig{
				{
					Name:          "prometheus",
					URL:           "http://prometheus-mcp.ai:8080/mcp",
					AuthSecretRef: &faberv1alpha1.SecretKeyRef{Name: "mcp-auth", Key: "token"},
					AllowTools:    []string{"execute_query"},
				},
			},
			Kubernetes: []faberv1alpha1.K8sToolScope{
				{APIGroups: []string{""}, Resources: []string{"pods", "events"}, Verbs: []faberv1alpha1.K8sReadVerb{faberv1alpha1.K8sReadVerbGet, faberv1alpha1.K8sReadVerbList}},
			},
		},
	}
	missingAuthTP := &faberv1alpha1.ToolProfile{
		ObjectMeta: metav1.ObjectMeta{Name: "missing-auth", Namespace: "faber", Generation: 1},
		Spec: faberv1alpha1.ToolProfileSpec{
			MCP: []faberv1alpha1.MCPServerConfig{
				{
					Name:          "prometheus",
					URL:           "http://prometheus-mcp.ai:8080/mcp",
					AuthSecretRef: &faberv1alpha1.SecretKeyRef{Name: "missing-mcp-secret", Key: "token"},
				},
			},
		},
	}
	secretScopeTP := &faberv1alpha1.ToolProfile{
		ObjectMeta: metav1.ObjectMeta{Name: "forbidden-secret", Namespace: "faber", Generation: 1},
		Spec: faberv1alpha1.ToolProfileSpec{
			Kubernetes: []faberv1alpha1.K8sToolScope{
				{APIGroups: []string{""}, Resources: []string{"secrets"}, Verbs: []faberv1alpha1.K8sReadVerb{faberv1alpha1.K8sReadVerbGet}},
			},
		},
	}

	cl := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&faberv1alpha1.ToolProfile{}).
		WithObjects(authSecret, validTP, missingAuthTP, secretScopeTP).
		Build()

	rec := &ToolProfileReconciler{Client: cl, Scheme: scheme}

	for _, tc := range []struct {
		name      string
		wantReady bool
		wantMsg   string
	}{
		{name: "obs-readonly", wantReady: true, wantMsg: "verified"},
		{name: "missing-auth", wantReady: false, wantMsg: "missing-mcp-secret"},
		{name: "forbidden-secret", wantReady: false, wantMsg: "Secret"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := rec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "faber", Name: tc.name}}); err != nil {
				t.Fatalf("Reconcile(%s): %v", tc.name, err)
			}
			var got faberv1alpha1.ToolProfile
			if err := cl.Get(ctx, types.NamespacedName{Namespace: "faber", Name: tc.name}, &got); err != nil {
				t.Fatalf("Get(%s): %v", tc.name, err)
			}
			if got.Status.Ready != tc.wantReady {
				t.Fatalf("%s Ready = %t, want %t (conditions=%+v)", tc.name, got.Status.Ready, tc.wantReady, got.Status.Conditions)
			}
			if len(got.Status.Conditions) == 0 || !strings.Contains(got.Status.Conditions[0].Message, tc.wantMsg) {
				t.Fatalf("%s condition message = %+v, want substring %q", tc.name, got.Status.Conditions, tc.wantMsg)
			}
		})
	}
}

func TestMaintenancePolicyProfileResolutionAndWatchFanout(t *testing.T) {
	ctx := context.Background()
	scheme := newControllerScheme(t)

	llmSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "faber-litellm", Namespace: "faber"},
		Data:       map[string][]byte{"apiKey": []byte("sk-key")},
	}
	mpDefault := &faberv1alpha1.ModelProfile{
		ObjectMeta: metav1.ObjectMeta{Name: "default-flash", Namespace: "faber"},
		Spec: faberv1alpha1.ModelProfileSpec{
			Endpoint: faberv1alpha1.ModelEndpointConfig{
				BaseURL:         "http://litellm.ai:4000/v1",
				Protocol:        faberv1alpha1.ModelProtocolOpenAI,
				APIKeySecretRef: faberv1alpha1.SecretKeyRef{Name: "faber-litellm", Key: "apiKey"},
			},
			Primary:  "opencode-go/deepseek-v4.1-flash",
			Verifier: "minimax/MiniMax-M3.1-Flash",
		},
	}
	tpObs := &faberv1alpha1.ToolProfile{
		ObjectMeta: metav1.ObjectMeta{Name: "obs-readonly", Namespace: "faber"},
		Spec: faberv1alpha1.ToolProfileSpec{
			Kubernetes: []faberv1alpha1.K8sToolScope{
				{APIGroups: []string{""}, Resources: []string{"pods"}, Verbs: []faberv1alpha1.K8sReadVerb{faberv1alpha1.K8sReadVerbList}},
			},
		},
	}
	repo := &faberv1alpha1.GitOpsRepository{
		ObjectMeta: metav1.ObjectMeta{Name: "home-ops", Namespace: "faber"},
		Spec: faberv1alpha1.GitOpsRepositorySpec{
			GitHub: &faberv1alpha1.GitHubConfig{
				Owner:               "janpuc",
				Repo:                "home-ops",
				AppID:               1,
				InstallationID:      1,
				PrivateKeySecretRef: faberv1alpha1.SecretKeyRef{Name: "gh-key", Key: "pem"},
			},
			DefaultModelProfileRef: &faberv1alpha1.LocalObjectRef{Name: "default-flash"},
			DefaultToolProfileRefs: []faberv1alpha1.LocalObjectRef{{Name: "obs-readonly"}},
		},
	}
	inheritedPolicy := &faberv1alpha1.MaintenancePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "minimal-pr", Namespace: "faber", Generation: 1},
		Spec: faberv1alpha1.MaintenancePolicySpec{
			RepositoryRef: faberv1alpha1.LocalObjectRef{Name: "home-ops"},
			SystemPrompt:  "Fix Flux errors.",
			Tools: faberv1alpha1.ToolsConfig{
				Sandbox: &faberv1alpha1.SandboxToolConfig{Enabled: true},
			},
		},
	}
	missingProfilePolicy := &faberv1alpha1.MaintenancePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "broken-ref", Namespace: "faber", Generation: 1},
		Spec: faberv1alpha1.MaintenancePolicySpec{
			RepositoryRef: faberv1alpha1.LocalObjectRef{Name: "home-ops"},
			Model: faberv1alpha1.ModelConfig{
				ProfileRef: &faberv1alpha1.LocalObjectRef{Name: "nonexistent-mp"},
			},
			SystemPrompt: "Audit.",
		},
	}

	cl := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&faberv1alpha1.MaintenancePolicy{}).
		WithObjects(llmSecret, mpDefault, tpObs, repo, inheritedPolicy, missingProfilePolicy).
		Build()

	rec := &MaintenancePolicyReconciler{Client: cl, Scheme: scheme}

	if _, err := rec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "faber", Name: "minimal-pr"}}); err != nil {
		t.Fatalf("Reconcile minimal-pr: %v", err)
	}
	var gotMin faberv1alpha1.MaintenancePolicy
	if err := cl.Get(ctx, types.NamespacedName{Namespace: "faber", Name: "minimal-pr"}, &gotMin); err != nil {
		t.Fatalf("Get minimal-pr: %v", err)
	}
	if !gotMin.Status.Ready {
		t.Fatalf("minimal-pr Ready = false, conditions=%+v", gotMin.Status.Conditions)
	}
	if gotMin.Status.EffectiveModel != "opencode-go/deepseek-v4.1-flash" ||
		gotMin.Status.EffectiveVerifier != "minimax/MiniMax-M3.1-Flash" ||
		gotMin.Status.ModelProfile != "default-flash" {
		t.Fatalf("unexpected resolved status: %+v", gotMin.Status)
	}

	if _, err := rec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "faber", Name: "broken-ref"}}); err != nil {
		t.Fatalf("Reconcile broken-ref: %v", err)
	}
	var gotBroken faberv1alpha1.MaintenancePolicy
	if err := cl.Get(ctx, types.NamespacedName{Namespace: "faber", Name: "broken-ref"}, &gotBroken); err != nil {
		t.Fatalf("Get broken-ref: %v", err)
	}
	if gotBroken.Status.Ready {
		t.Fatal("expected broken-ref policy to be Ready=false")
	}

	// Verify watch fan-out enqueues dependent policies for ModelProfile and ToolProfile updates.
	mpReqs := rec.enqueuePoliciesForModelProfile(ctx, mpDefault)
	if len(mpReqs) != 2 {
		t.Fatalf("enqueuePoliciesForModelProfile returned %d requests, want 2: %+v", len(mpReqs), mpReqs)
	}
	tpReqs := rec.enqueuePoliciesForToolProfile(ctx, tpObs)
	if len(tpReqs) != 2 {
		t.Fatalf("enqueuePoliciesForToolProfile returned %d requests, want 2: %+v", len(tpReqs), tpReqs)
	}
}

func TestRemediationRunMinimalPolicyEndToEnd(t *testing.T) {
	ctx := context.Background()
	scheme := newControllerScheme(t)

	// Unmarshal a minimal ~25-line Tier 1 MaintenancePolicy with zero inline model,
	// limits, tools.mcp/kubernetes, outputSchema, or routes.
	minimalPolicyYAML := `
apiVersion: faberops.dev/v1alpha1
kind: MaintenancePolicy
metadata:
  name: minimal-fixer
  namespace: faber
spec:
  repositoryRef:
    name: home-ops
  systemPrompt: |
    Fix failing manifests under kubernetes/apps/.
  tools:
    profileRefs:
      - name: extra-k8s
    sandbox:
      enabled: true
  diffPolicy:
    allowPaths:
      - "kubernetes/apps/**"
`
	var policy faberv1alpha1.MaintenancePolicy
	if err := sigsyaml.UnmarshalStrict([]byte(minimalPolicyYAML), &policy); err != nil {
		t.Fatalf("unmarshal minimal policy YAML: %v", err)
	}

	llmSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "faber-litellm", Namespace: "faber"},
		Data:       map[string][]byte{"apiKey": []byte("sk-live")},
	}
	modelProfile := &faberv1alpha1.ModelProfile{
		ObjectMeta: metav1.ObjectMeta{Name: "default-flash", Namespace: "faber"},
		Spec: faberv1alpha1.ModelProfileSpec{
			Endpoint: faberv1alpha1.ModelEndpointConfig{
				BaseURL:         "http://litellm.ai:4000/v1",
				Protocol:        faberv1alpha1.ModelProtocolOpenAI,
				APIKeySecretRef: faberv1alpha1.SecretKeyRef{Name: "faber-litellm", Key: "apiKey"},
			},
			Primary:         "opencode-go/deepseek-v4.1-flash",
			Verifier:        "minimax/MiniMax-M3.1-Flash",
			ReasoningEffort: "medium",
			MaxOutputTokens: 4096,
			DefaultLimits: &faberv1alpha1.RunLimits{
				MaxSteps:   10,
				MaxCostUSD: "0.20",
			},
		},
	}
	repoToolProfile := &faberv1alpha1.ToolProfile{
		ObjectMeta: metav1.ObjectMeta{Name: "base-k8s", Namespace: "faber"},
		Spec: faberv1alpha1.ToolProfileSpec{
			Kubernetes: []faberv1alpha1.K8sToolScope{
				{APIGroups: []string{""}, Resources: []string{"pods"}, Verbs: []faberv1alpha1.K8sReadVerb{faberv1alpha1.K8sReadVerbList}},
			},
		},
	}
	extraToolProfile := &faberv1alpha1.ToolProfile{
		ObjectMeta: metav1.ObjectMeta{Name: "extra-k8s", Namespace: "faber"},
		Spec: faberv1alpha1.ToolProfileSpec{
			Kubernetes: []faberv1alpha1.K8sToolScope{
				{APIGroups: []string{""}, Resources: []string{"events"}, Verbs: []faberv1alpha1.K8sReadVerb{faberv1alpha1.K8sReadVerbList}},
			},
		},
	}
	repo := &faberv1alpha1.GitOpsRepository{
		ObjectMeta: metav1.ObjectMeta{Name: "home-ops", Namespace: "faber"},
		Spec: faberv1alpha1.GitOpsRepositorySpec{
			GitHub:                 &faberv1alpha1.GitHubConfig{Owner: "janpuc", Repo: "home-ops"},
			Validation:             &faberv1alpha1.ValidationConfig{Commands: []string{"kubeconform -strict kubernetes/apps"}},
			DefaultModelProfileRef: &faberv1alpha1.LocalObjectRef{Name: "default-flash"},
			DefaultToolProfileRefs: []faberv1alpha1.LocalObjectRef{{Name: "base-k8s"}},
		},
	}
	run := &faberv1alpha1.RemediationRun{
		ObjectMeta: metav1.ObjectMeta{Name: "minimal-run-1", Namespace: "faber"},
		Spec: faberv1alpha1.RemediationRunSpec{
			PolicyRef:     faberv1alpha1.LocalObjectRef{Name: "minimal-fixer"},
			TriggerSource: "manual",
			DedupeKey:     "app/demo",
		},
	}

	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&faberv1alpha1.RemediationRun{}).
		WithObjects(llmSecret, modelProfile, repoToolProfile, extraToolProfile, repo, &policy, run).
		Build()

	st, err := store.OpenSQLite(ctx, store.SQLiteOptions{Path: filepath.Join(t.TempDir(), "faber.db")})
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	defer func() {
		if closeErr := st.Close(); closeErr != nil {
			t.Errorf("close sqlite store: %v", closeErr)
		}
	}()

	podObj := &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "v1",
			"kind":       "Pod",
			"metadata":   map[string]any{"name": "demo-0", "namespace": "default"},
			"status":     map[string]any{"phase": "CrashLoopBackOff"},
		},
	}
	dynClient := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(
		runtime.NewScheme(),
		map[schema.GroupVersionResource]string{
			{Group: "", Version: "v1", Resource: "pods"}:   "PodList",
			{Group: "", Version: "v1", Resource: "events"}: "EventList",
		},
		podObj,
	)

	var seenModels []string
	seqLLM := &scriptedSequenceLLM{
		resps: []*llm.Response{
			{
				Model: "opencode-go/deepseek-v4.1-flash",
				ToolCalls: []llm.ToolCall{
					{ID: "tc-1", Name: "k8s_list", Arguments: json.RawMessage(`{"apiGroup":"","version":"v1","resource":"pods","namespace":"default"}`)},
				},
				Usage: llm.Usage{InputTokens: 100, OutputTokens: 30, CostUSD: 0.001},
			},
			{
				Model: "opencode-go/deepseek-v4.1-flash",
				ToolCalls: []llm.ToolCall{
					{ID: "tc-2", Name: "submit_result", Arguments: json.RawMessage(`{"action":"open_pr","prTitle":"fix(demo): patch manifest","summary":"Patched demo manifest."}`)},
				},
				Usage: llm.Usage{InputTokens: 150, OutputTokens: 40, CostUSD: 0.001},
			},
			{
				Model:   "minimax/MiniMax-M3.1-Flash",
				Content: `{"approved":true,"summary":"Minimal and validated diff.","issues":[]}`,
				Usage:   llm.Usage{InputTokens: 200, OutputTokens: 30, CostUSD: 0.002},
			},
		},
	}

	sink := &capturePRSink{}
	rec := &RemediationRunReconciler{
		Client:        k8sClient,
		Scheme:        scheme,
		DynamicClient: dynClient,
		Store:         st,
		Metrics:       observability.NewMetrics(),
		SandboxProvider: &fakeTier1Provider{
			sess: &fakeTier1Session{
				diff: &sandbox.DiffResult{
					Additions: []sandbox.FileChange{
						{Path: "kubernetes/apps/default/demo/ks.yaml", Content: []byte("kind: Kustomization\n")},
					},
					UnifiedDiff:  "--- a/kubernetes/apps/default/demo/ks.yaml\n+++ b/kubernetes/apps/default/demo/ks.yaml\n+kind: Kustomization\n",
					ChangedFiles: 1,
					ChangedLines: 1,
				},
				val: &sandbox.ValidationResult{
					Passed: true,
					Commands: []sandbox.ValidationCommandResult{
						{Command: "kubeconform -strict kubernetes/apps", ExitCode: 0},
					},
					Log: "kubeconform passed",
				},
			},
		},
		RouteExecutor: &RouteExecutor{
			K8sClient: k8sClient,
			Store:     st,
			PRSink:    sink,
		},
		LLMClientFactory: func(cfg llm.ClientConfig) (llm.Client, error) {
			if cfg.BaseURL != "http://litellm.ai:4000/v1" || cfg.APIKey != "sk-live" {
				t.Errorf("unexpected LLMClientConfig from ModelProfile: %+v", cfg)
			}
			return &modelRecordingLLM{inner: seqLLM, models: &seenModels}, nil
		},
		Now: func() time.Time { return time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC) },
	}

	if _, err := rec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "faber", Name: "minimal-run-1"}}); err != nil {
		t.Fatalf("Reconcile minimal-run-1: %v", err)
	}

	var got faberv1alpha1.RemediationRun
	if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: "faber", Name: "minimal-run-1"}, &got); err != nil {
		t.Fatalf("Get minimal-run-1: %v", err)
	}
	if got.Status.Phase != faberv1alpha1.RunPhaseSucceeded {
		t.Fatalf("phase = %q (err=%q), want Succeeded", got.Status.Phase, got.Status.Error)
	}
	if len(sink.reqs) != 1 {
		t.Fatalf("expected built-in default-open-pr route to open 1 PR, got %d", len(sink.reqs))
	}
	if len(seenModels) != 3 || seenModels[0] != "opencode-go/deepseek-v4.1-flash" || seenModels[2] != "minimax/MiniMax-M3.1-Flash" {
		t.Fatalf("unexpected model sequence: %v", seenModels)
	}

	// Verify Tier 0 minimal policy fires built-in default-notify route cleanly.
	tier0Policy := &faberv1alpha1.MaintenancePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "minimal-audit", Namespace: "faber"},
		Spec: faberv1alpha1.MaintenancePolicySpec{
			RepositoryRef: faberv1alpha1.LocalObjectRef{Name: "home-ops"},
			Model:         faberv1alpha1.ModelConfig{DisableVerifier: true},
			SystemPrompt:  "Audit cluster.",
		},
	}
	tier0Run := &faberv1alpha1.RemediationRun{
		ObjectMeta: metav1.ObjectMeta{Name: "minimal-audit-1", Namespace: "faber"},
		Spec: faberv1alpha1.RemediationRunSpec{
			PolicyRef:     faberv1alpha1.LocalObjectRef{Name: "minimal-audit"},
			TriggerSource: "manual",
		},
	}
	if err := k8sClient.Create(ctx, tier0Policy); err != nil {
		t.Fatalf("create tier0Policy: %v", err)
	}
	if err := k8sClient.Create(ctx, tier0Run); err != nil {
		t.Fatalf("create tier0Run: %v", err)
	}

	notifier := &captureNotifier{}
	tier0Rec := &RemediationRunReconciler{
		Client:        k8sClient,
		Scheme:        scheme,
		DynamicClient: dynClient,
		Store:         st,
		RouteExecutor: &RouteExecutor{
			K8sClient: k8sClient,
			Store:     st,
			Notifier:  notifier,
		},
		LLMClientFactory: func(_ llm.ClientConfig) (llm.Client, error) {
			return &stubLLMClient{
				resp: &llm.Response{
					Model: "opencode-go/deepseek-v4.1-flash",
					ToolCalls: []llm.ToolCall{
						{ID: "tc-n", Name: "submit_result", Arguments: json.RawMessage(`{"action":"notify","summary":"1 pod restarting","findings":["default/demo-0"]}`)},
					},
				},
			}, nil
		},
		Now: func() time.Time { return time.Date(2026, 11, 30, 10, 5, 0, 0, time.UTC) },
	}
	if _, err := tier0Rec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "faber", Name: "minimal-audit-1"}}); err != nil {
		t.Fatalf("Reconcile minimal-audit-1: %v", err)
	}
	var gotT0 faberv1alpha1.RemediationRun
	if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: "faber", Name: "minimal-audit-1"}, &gotT0); err != nil {
		t.Fatalf("Get minimal-audit-1: %v", err)
	}
	if gotT0.Status.Phase != faberv1alpha1.RunPhaseSucceeded {
		t.Fatalf("tier0 phase = %q (err=%q), want Succeeded", gotT0.Status.Phase, gotT0.Status.Error)
	}
	if len(notifier.reqs) != 1 || notifier.reqs[0].RuleName != "default-notify" {
		t.Fatalf("expected built-in default-notify route, got %+v", notifier.reqs)
	}
}

type modelRecordingLLM struct {
	inner  llm.Client
	models *[]string
}

func (m *modelRecordingLLM) Generate(ctx context.Context, req llm.Request) (*llm.Response, error) {
	*m.models = append(*m.models, req.Model)
	return m.inner.Generate(ctx, req)
}
