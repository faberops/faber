package controller

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	faberv1alpha1 "github.com/janpuc/faber/api/v1alpha1"
	"github.com/janpuc/faber/internal/engine/llm"
	"github.com/janpuc/faber/internal/gitops/trigger"
	"github.com/janpuc/faber/internal/observability"
	"github.com/janpuc/faber/internal/store"
)

type stubLLMClient struct {
	resp *llm.Response
}

func (s *stubLLMClient) Generate(_ context.Context, _ llm.Request) (*llm.Response, error) {
	return s.resp, nil
}

type captureNotifier struct {
	reqs []NotifyRequest
}

func (c *captureNotifier) Notify(_ context.Context, req NotifyRequest) error {
	c.reqs = append(c.reqs, req)
	return nil
}

type captureEmitter struct {
	reqs []EmitCloudEventRequest
}

func (c *captureEmitter) Emit(_ context.Context, req EmitCloudEventRequest) error {
	c.reqs = append(c.reqs, req)
	return nil
}

func newControllerScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	if err := corev1.AddToScheme(s); err != nil {
		t.Fatalf("add corev1: %v", err)
	}
	if err := faberv1alpha1.AddToScheme(s); err != nil {
		t.Fatalf("add faber v1alpha1: %v", err)
	}
	return s
}

func TestGitOpsRepositoryAndPolicyReconcilers(t *testing.T) {
	ctx := context.Background()
	scheme := newControllerScheme(t)

	ghSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "faber-gh", Namespace: "faber"},
		Data:       map[string][]byte{"pem": []byte("fake-key")},
	}
	llmSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "faber-llm", Namespace: "faber"},
		Data:       map[string][]byte{"apiKey": []byte("sk-key")},
	}
	standardsCM := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "home-ops-standards", Namespace: "faber"},
		Data:       map[string]string{"rules.md": "Never touch talos/."},
	}
	repo := &faberv1alpha1.GitOpsRepository{
		ObjectMeta: metav1.ObjectMeta{Name: "home-ops", Namespace: "faber", Generation: 1},
		Spec: faberv1alpha1.GitOpsRepositorySpec{
			GitHub: faberv1alpha1.GitHubConfig{
				Owner:               "janpuc",
				Repo:                "home-ops",
				AppID:               1,
				InstallationID:      2,
				PrivateKeySecretRef: faberv1alpha1.SecretKeyRef{Name: "faber-gh", Key: "pem"},
			},
			Context: &faberv1alpha1.RepoContextConfig{
				ConfigMapRef: &faberv1alpha1.ConfigMapKeyRef{Name: "home-ops-standards", Key: "rules.md"},
			},
		},
	}
	policy := &faberv1alpha1.MaintenancePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "ops-hygiene", Namespace: "faber", Generation: 2},
		Spec: faberv1alpha1.MaintenancePolicySpec{
			RepositoryRef: faberv1alpha1.LocalObjectRef{Name: "home-ops"},
			Model: faberv1alpha1.ModelConfig{
				EndpointRef: faberv1alpha1.ModelEndpointConfig{
					BaseURL:         "http://litellm.local",
					Protocol:        faberv1alpha1.ModelProtocolOpenAI,
					APIKeySecretRef: faberv1alpha1.SecretKeyRef{Name: "faber-llm", Key: "apiKey"},
				},
				Primary: "deepseek-v4.1-flash",
			},
			SystemPrompt: "Inspect silences.",
			Triggers: []faberv1alpha1.TriggerSpec{
				{Name: "weekly", Cron: &faberv1alpha1.CronTrigger{Schedule: "0 6 * * 1", TimeZone: "Europe/Warsaw"}},
				{Name: "wh", Webhook: &faberv1alpha1.WebhookTrigger{Path: "/ops-hygiene", Match: `event.kind == "check"`}},
			},
			Routes: []faberv1alpha1.RouteRule{
				{Name: "notify", When: `output.action == "notify"`, Action: faberv1alpha1.RouteActionNotify, Target: "ops"},
			},
		},
	}

	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&faberv1alpha1.GitOpsRepository{}, &faberv1alpha1.MaintenancePolicy{}, &faberv1alpha1.RemediationRun{}).
		WithObjects(ghSecret, llmSecret, standardsCM, repo, policy).
		Build()

	repoRec := &GitOpsRepositoryReconciler{Client: k8sClient, Scheme: scheme}
	if _, err := repoRec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "faber", Name: "home-ops"}}); err != nil {
		t.Fatalf("GitOpsRepository reconcile: %v", err)
	}
	var gotRepo faberv1alpha1.GitOpsRepository
	if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: "faber", Name: "home-ops"}, &gotRepo); err != nil {
		t.Fatalf("get repo: %v", err)
	}
	if !gotRepo.Status.Ready || gotRepo.Status.ObservedGeneration != 1 {
		t.Fatalf("unexpected repo status: %+v", gotRepo.Status)
	}

	cronSched, err := trigger.NewCronScheduler(trigger.CronSchedulerConfig{K8sClient: k8sClient})
	if err != nil {
		t.Fatalf("NewCronScheduler: %v", err)
	}
	whHandler, err := trigger.NewWebhookHandler(trigger.WebhookHandlerConfig{K8sClient: k8sClient})
	if err != nil {
		t.Fatalf("NewWebhookHandler: %v", err)
	}
	polRec := &MaintenancePolicyReconciler{
		Client:  k8sClient,
		Scheme:  scheme,
		Cron:    cronSched,
		Webhook: whHandler,
	}
	if _, err := polRec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "faber", Name: "ops-hygiene"}}); err != nil {
		t.Fatalf("MaintenancePolicy reconcile: %v", err)
	}
	var gotPol faberv1alpha1.MaintenancePolicy
	if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: "faber", Name: "ops-hygiene"}, &gotPol); err != nil {
		t.Fatalf("get policy: %v", err)
	}
	if !gotPol.Status.Ready || cronSched.EntryCount("faber", "ops-hygiene") != 1 {
		t.Fatalf("expected ready policy with 1 cron entry, status=%+v entries=%d", gotPol.Status, cronSched.EntryCount("faber", "ops-hygiene"))
	}
}

func TestRemediationRunSettleConcurrencyRoutesAndEtcdCap(t *testing.T) {
	ctx := context.Background()
	scheme := newControllerScheme(t)
	st, err := store.OpenSQLite(ctx, store.SQLiteOptions{Path: filepath.Join(t.TempDir(), "ctrl.db")})
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	t.Cleanup(func() {
		if closeErr := st.Close(); closeErr != nil {
			t.Errorf("close store: %v", closeErr)
		}
	})

	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	llmSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "faber-llm", Namespace: "faber"},
		Data:       map[string][]byte{"apiKey": []byte("sk-key")},
	}
	repo := &faberv1alpha1.GitOpsRepository{
		ObjectMeta: metav1.ObjectMeta{Name: "home-ops", Namespace: "faber"},
		Spec:       faberv1alpha1.GitOpsRepositorySpec{GitHub: faberv1alpha1.GitHubConfig{Owner: "janpuc", Repo: "home-ops"}},
	}
	policy := &faberv1alpha1.MaintenancePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "ops-hygiene", Namespace: "faber"},
		Spec: faberv1alpha1.MaintenancePolicySpec{
			RepositoryRef: faberv1alpha1.LocalObjectRef{Name: "home-ops"},
			Model: faberv1alpha1.ModelConfig{
				EndpointRef: faberv1alpha1.ModelEndpointConfig{
					BaseURL:         "http://litellm.local",
					Protocol:        faberv1alpha1.ModelProtocolOpenAI,
					APIKeySecretRef: faberv1alpha1.SecretKeyRef{Name: "faber-llm", Key: "apiKey"},
				},
				Primary: "deepseek-v4.1-flash",
			},
			Policy: faberv1alpha1.ExecutionPolicy{
				SettleWindow:  &metav1.Duration{Duration: 30 * time.Second},
				MaxConcurrent: 1,
			},
			SystemPrompt: "Audit.",
			Routes: []faberv1alpha1.RouteRule{
				{Name: "notify", When: `output.action == "escalate"`, Action: faberv1alpha1.RouteActionNotify, Target: "slack"},
				{Name: "emit", When: `output.action == "escalate"`, Action: faberv1alpha1.RouteActionEmitCloudEvent, Target: "bus"},
				{Name: "followup", When: `output.action == "escalate"`, Action: faberv1alpha1.RouteActionTriggerPolicy, Target: "ops-fixer", MaxDepth: 1},
				{Name: "pr", When: `output.action == "escalate"`, Action: faberv1alpha1.RouteActionOpenPR},
			},
		},
	}

	run := &faberv1alpha1.RemediationRun{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "run-settle",
			Namespace:         "faber",
			CreationTimestamp: metav1.NewTime(now),
		},
		Spec: faberv1alpha1.RemediationRunSpec{
			PolicyRef:     faberv1alpha1.LocalObjectRef{Name: "ops-hygiene"},
			TriggerSource: "webhook",
			DedupeKey:     "silences:main",
			DryRun:        true,
			Input:         &apiextensionsv1.JSON{Raw: []byte(`{"scope":"silences"}`)},
		},
	}
	blockingRun := &faberv1alpha1.RemediationRun{
		ObjectMeta: metav1.ObjectMeta{Name: "run-active", Namespace: "faber"},
		Spec:       faberv1alpha1.RemediationRunSpec{PolicyRef: faberv1alpha1.LocalObjectRef{Name: "ops-hygiene"}, TriggerSource: "cron"},
		Status:     faberv1alpha1.RemediationRunStatus{Phase: faberv1alpha1.RunPhaseRunning},
	}

	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&faberv1alpha1.RemediationRun{}).
		WithObjects(llmSecret, repo, policy, run, blockingRun).
		Build()

	notifier := &captureNotifier{}
	emitter := &captureEmitter{}
	metrics := observability.NewMetrics()

	rec := &RemediationRunReconciler{
		Client:  k8sClient,
		Scheme:  scheme,
		Store:   st,
		Metrics: metrics,
		RouteExecutor: &RouteExecutor{
			K8sClient: k8sClient,
			Store:     st,
			Metrics:   metrics,
			Notifier:  notifier,
			Emitter:   emitter,
		},
		LLMClientFactory: func(_ llm.ClientConfig) (llm.Client, error) {
			return &stubLLMClient{
				resp: &llm.Response{
					Model:   "deepseek-v4.1-flash",
					Content: `{"action":"escalate","suggestedRule":"Tag permanent silences explicitly."}`,
					Usage:   llm.Usage{InputTokens: 200, OutputTokens: 50, CostUSD: 0.001},
				},
			}, nil
		},
		Now: func() time.Time { return now },
	}

	req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "faber", Name: "run-settle"}}

	// Step 1: Within settleWindow -> Settling + RequeueAfter.
	res1, err := rec.Reconcile(ctx, req)
	if err != nil {
		t.Fatalf("reconcile settle: %v", err)
	}
	if res1.RequeueAfter <= 0 {
		t.Fatalf("expected RequeueAfter during settleWindow, got %+v", res1)
	}
	var got faberv1alpha1.RemediationRun
	if err := k8sClient.Get(ctx, req.NamespacedName, &got); err != nil {
		t.Fatalf("get run: %v", err)
	}
	if got.Status.Phase != faberv1alpha1.RunPhaseSettling {
		t.Fatalf("phase = %q, want Settling", got.Status.Phase)
	}

	// Step 2: Advance past settleWindow while blockingRun is Running -> blocked by maxConcurrent.
	now = now.Add(35 * time.Second)
	res2, err := rec.Reconcile(ctx, req)
	if err != nil {
		t.Fatalf("reconcile concurrency check: %v", err)
	}
	if res2.RequeueAfter != concurrencyRequeue {
		t.Fatalf("expected concurrency requeue, got %+v", res2)
	}

	// Step 3: Complete blockingRun, now run-settle runs to Succeeded and fires all routes.
	blockingRun.Status.Phase = faberv1alpha1.RunPhaseSucceeded
	if err := k8sClient.Status().Update(ctx, blockingRun); err != nil {
		t.Fatalf("complete blockingRun: %v", err)
	}
	if _, err := rec.Reconcile(ctx, req); err != nil {
		t.Fatalf("reconcile execution: %v", err)
	}

	if err := k8sClient.Get(ctx, req.NamespacedName, &got); err != nil {
		t.Fatalf("get completed run: %v", err)
	}
	if got.Status.Phase != faberv1alpha1.RunPhaseSucceeded {
		t.Fatalf("phase = %q (err=%q), want Succeeded", got.Status.Phase, got.Status.Error)
	}
	if got.Status.SuggestedRule != "Tag permanent silences explicitly." {
		t.Errorf("SuggestedRule = %q", got.Status.SuggestedRule)
	}
	if got.Status.PR == nil || got.Status.PR.State != faberv1alpha1.PullRequestStateSkipped {
		t.Errorf("expected OpenPR skipped on dryRun, got %+v", got.Status.PR)
	}
	if len(notifier.reqs) != 1 || len(emitter.reqs) != 1 {
		t.Errorf("expected 1 notify and 1 cloudevent, got notify=%d emit=%d", len(notifier.reqs), len(emitter.reqs))
	}

	// Verify TriggerPolicy created exactly 1 follow-up run at depth 1.
	var list faberv1alpha1.RemediationRunList
	if err := k8sClient.List(ctx, &list); err != nil {
		t.Fatalf("list runs: %v", err)
	}
	var followUp *faberv1alpha1.RemediationRun
	for i := range list.Items {
		if list.Items[i].Spec.PolicyRef.Name == "ops-fixer" {
			followUp = &list.Items[i]
		}
	}
	if followUp == nil || followUp.Annotations[AnnotationTriggerDepth] != "1" {
		t.Fatalf("expected follow-up run at depth 1, got %+v", followUp)
	}

	// Verify maxDepth <= 1 prevents depth 2 fan-out.
	if err := rec.RouteExecutor.Execute(ctx, repo, policy, followUp, []byte(`{"action":"escalate"}`)); err != nil {
		t.Fatalf("route execute at depth 1: %v", err)
	}
	var listAfter faberv1alpha1.RemediationRunList
	if err := k8sClient.List(ctx, &listAfter); err != nil {
		t.Fatalf("list runs after depth check: %v", err)
	}
	if len(listAfter.Items) != len(list.Items) {
		t.Fatalf("depth 1 follow-up must not spawn depth 2 run: before=%d after=%d", len(list.Items), len(listAfter.Items))
	}

	// Verify oversized output (> 64 KiB) is compacted to respect etcd budget.
	hugeJSON, err := json.Marshal(map[string]string{"blob": strings.Repeat("x", 70*1024)})
	if err != nil {
		t.Fatalf("marshal huge json: %v", err)
	}
	hugeRun := &faberv1alpha1.RemediationRun{
		ObjectMeta: metav1.ObjectMeta{Name: "run-huge", Namespace: "faber"},
		Spec:       faberv1alpha1.RemediationRunSpec{PolicyRef: faberv1alpha1.LocalObjectRef{Name: "ops-hygiene"}, TriggerSource: "manual"},
	}
	if err := k8sClient.Create(ctx, hugeRun); err != nil {
		t.Fatalf("create huge run: %v", err)
	}
	hugeRun.Status.TranscriptRef = "huge-ref"
	hugeRun.Status.Output = &apiextensionsv1.JSON{Raw: hugeJSON}
	if err := rec.updateRunStatus(ctx, hugeRun); err != nil {
		t.Fatalf("updateRunStatus should compact >64KiB status cleanly: %v", err)
	}
	if err := faberv1alpha1.ValidateStatusSize(&hugeRun.Status); err != nil {
		t.Fatalf("compacted status still violates etcd budget: %v", err)
	}
	if !strings.Contains(string(hugeRun.Status.Output.Raw), `"compacted":true`) {
		t.Errorf("expected compacted marker in status output, got %s", hugeRun.Status.Output.Raw)
	}
}
