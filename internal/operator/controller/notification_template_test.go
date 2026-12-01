package controller

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	sigsyaml "sigs.k8s.io/yaml"

	faberv1alpha1 "github.com/faberops/faber/api/v1alpha1"
	"github.com/faberops/faber/internal/engine/llm"
	"github.com/faberops/faber/internal/operator/notify"
	"github.com/faberops/faber/internal/operator/trigger"
	"github.com/faberops/faber/internal/store"
)

func TestNotificationProfileReconciler(t *testing.T) {
	ctx := context.Background()
	scheme := newControllerScheme(t)

	webhookSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "wh-secret", Namespace: "faber"},
		Data:       map[string][]byte{"hmac": []byte("super-secret-hmac")},
	}
	matrixSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "mx-secret", Namespace: "faber"},
		Data:       map[string][]byte{"token": []byte("syt_token")},
	}

	valid := &faberv1alpha1.NotificationProfile{
		ObjectMeta: metav1.ObjectMeta{Name: "valid-notifs", Namespace: "faber", Generation: 2},
		Spec: faberv1alpha1.NotificationProfileSpec{
			Targets: []faberv1alpha1.NotificationTarget{
				{
					Name:      "ops-webhook",
					Type:      faberv1alpha1.NotificationTargetWebhook,
					URL:       "https://alerts.example.com/hook",
					AuthMode:  faberv1alpha1.WebhookAuthModeHMAC,
					SecretRef: &faberv1alpha1.SecretKeyRef{Name: "wh-secret", Key: "hmac"},
					Events:    []faberv1alpha1.NotificationEvent{faberv1alpha1.NotificationEventFailed, faberv1alpha1.NotificationEventNotify},
				},
				{
					Name:      "ops-matrix",
					Type:      faberv1alpha1.NotificationTargetMatrix,
					URL:       "https://matrix.example.com",
					RoomID:    "!ops:example.com",
					SecretRef: &faberv1alpha1.SecretKeyRef{Name: "mx-secret", Key: "token"},
					Events:    []faberv1alpha1.NotificationEvent{faberv1alpha1.NotificationEventWaitingApproval},
				},
			},
		},
	}
	missingSecret := &faberv1alpha1.NotificationProfile{
		ObjectMeta: metav1.ObjectMeta{Name: "missing-secret", Namespace: "faber", Generation: 1},
		Spec: faberv1alpha1.NotificationProfileSpec{
			Targets: []faberv1alpha1.NotificationTarget{
				{
					Name:      "ops-matrix",
					Type:      faberv1alpha1.NotificationTargetMatrix,
					URL:       "https://matrix.example.com",
					RoomID:    "!ops:example.com",
					SecretRef: &faberv1alpha1.SecretKeyRef{Name: "does-not-exist", Key: "token"},
				},
			},
		},
	}
	badURL := &faberv1alpha1.NotificationProfile{
		ObjectMeta: metav1.ObjectMeta{Name: "bad-url", Namespace: "faber", Generation: 1},
		Spec: faberv1alpha1.NotificationProfileSpec{
			Targets: []faberv1alpha1.NotificationTarget{
				{
					Name: "ops-webhook",
					Type: faberv1alpha1.NotificationTargetWebhook,
					URL:  "ftp://invalid.example.com",
				},
			},
		},
	}
	dupNames := &faberv1alpha1.NotificationProfile{
		ObjectMeta: metav1.ObjectMeta{Name: "dup-names", Namespace: "faber", Generation: 1},
		Spec: faberv1alpha1.NotificationProfileSpec{
			Targets: []faberv1alpha1.NotificationTarget{
				{Name: "same", Type: faberv1alpha1.NotificationTargetWebhook, URL: "https://a.example.com"},
				{Name: "same", Type: faberv1alpha1.NotificationTargetWebhook, URL: "https://b.example.com"},
			},
		},
	}
	emptyTargets := &faberv1alpha1.NotificationProfile{
		ObjectMeta: metav1.ObjectMeta{Name: "empty-targets", Namespace: "faber", Generation: 1},
	}

	cl := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&faberv1alpha1.NotificationProfile{}).
		WithObjects(webhookSecret, matrixSecret, valid, missingSecret, badURL, dupNames, emptyTargets).
		Build()

	rec := &NotificationProfileReconciler{Client: cl, Scheme: scheme}

	for _, tc := range []struct {
		name        string
		wantReady   bool
		wantTargets int32
		wantErrSub  string
	}{
		{name: "valid-notifs", wantReady: true, wantTargets: 2},
		{name: "missing-secret", wantReady: false, wantTargets: 1, wantErrSub: "secretRef"},
		{name: "bad-url", wantReady: false, wantTargets: 1, wantErrSub: "http or https"},
		{name: "dup-names", wantReady: false, wantTargets: 2, wantErrSub: "duplicated"},
		{name: "empty-targets", wantReady: false, wantTargets: 0, wantErrSub: "at least one"},
	} {
		if _, err := rec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "faber", Name: tc.name}}); err != nil {
			t.Fatalf("Reconcile(%s): %v", tc.name, err)
		}
		var got faberv1alpha1.NotificationProfile
		if err := cl.Get(ctx, types.NamespacedName{Namespace: "faber", Name: tc.name}, &got); err != nil {
			t.Fatalf("Get(%s): %v", tc.name, err)
		}
		if got.Status.Ready != tc.wantReady {
			t.Errorf("%s Ready = %v, want %v (conds=%+v)", tc.name, got.Status.Ready, tc.wantReady, got.Status.Conditions)
		}
		if got.Status.TargetCount != tc.wantTargets {
			t.Errorf("%s TargetCount = %d, want %d", tc.name, got.Status.TargetCount, tc.wantTargets)
		}
		if got.Status.ObservedGeneration != got.Generation {
			t.Errorf("%s ObservedGeneration = %d, want %d", tc.name, got.Status.ObservedGeneration, got.Generation)
		}
		if tc.wantErrSub != "" {
			cond := meta.FindStatusCondition(got.Status.Conditions, conditionTypeReady)
			if cond == nil || !strings.Contains(cond.Message, tc.wantErrSub) {
				t.Errorf("%s condition message = %+v, want substring %q", tc.name, cond, tc.wantErrSub)
			}
		}
	}
}

func TestPolicyTemplateReconciler(t *testing.T) {
	ctx := context.Background()
	scheme := newControllerScheme(t)

	apiSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "faber-litellm", Namespace: "faber"},
		Data:       map[string][]byte{"apiKey": []byte("sk-test")},
	}
	mp := &faberv1alpha1.ModelProfile{
		ObjectMeta: metav1.ObjectMeta{Name: "default-flash", Namespace: "faber"},
		Spec: faberv1alpha1.ModelProfileSpec{
			Endpoint: faberv1alpha1.ModelEndpointConfig{
				BaseURL:         "http://litellm.ai:4000/v1",
				APIKeySecretRef: faberv1alpha1.SecretKeyRef{Name: "faber-litellm", Key: "apiKey"},
			},
			Primary: "deepseek-v4.1-flash",
		},
	}
	np := &faberv1alpha1.NotificationProfile{
		ObjectMeta: metav1.ObjectMeta{Name: "ops-notifs", Namespace: "faber"},
		Spec: faberv1alpha1.NotificationProfileSpec{
			Targets: []faberv1alpha1.NotificationTarget{
				{Name: "ops", Type: faberv1alpha1.NotificationTargetWebhook, URL: "https://alerts.example.com/ops"},
			},
		},
	}

	validPreset := &faberv1alpha1.PolicyTemplate{
		ObjectMeta: metav1.ObjectMeta{Name: "valid-preset", Namespace: "faber", Generation: 1},
		Spec: faberv1alpha1.PolicyTemplateSpec{
			Description:             "Extends cert-and-secret-watch preset",
			Preset:                  faberv1alpha1.PolicyPresetCertAndSecretWatch,
			Model:                   faberv1alpha1.ModelConfig{ProfileRef: &faberv1alpha1.LocalObjectRef{Name: "default-flash"}},
			NotificationProfileRefs: []faberv1alpha1.LocalObjectRef{{Name: "ops-notifs"}},
		},
	}
	badCEL := &faberv1alpha1.PolicyTemplate{
		ObjectMeta: metav1.ObjectMeta{Name: "bad-cel", Namespace: "faber", Generation: 1},
		Spec: faberv1alpha1.PolicyTemplateSpec{
			SystemPrompt: "Audit pods",
			Routes: []faberv1alpha1.RouteRule{
				{Name: "broken", When: "output.action ===", Action: faberv1alpha1.RouteActionNotify},
			},
		},
	}
	badSchema := &faberv1alpha1.PolicyTemplate{
		ObjectMeta: metav1.ObjectMeta{Name: "bad-schema", Namespace: "faber", Generation: 1},
		Spec: faberv1alpha1.PolicyTemplateSpec{
			SystemPrompt: "Audit pods",
			OutputSchema: &apiextensionsv1.JSON{Raw: []byte(`{"type": "invalid-json-type"}`)},
		},
	}
	secretScope := &faberv1alpha1.PolicyTemplate{
		ObjectMeta: metav1.ObjectMeta{Name: "secret-scope", Namespace: "faber", Generation: 1},
		Spec: faberv1alpha1.PolicyTemplateSpec{
			SystemPrompt: "Audit secrets",
			Tools: faberv1alpha1.ToolsConfig{
				Kubernetes: []faberv1alpha1.K8sToolScope{
					{APIGroups: []string{""}, Resources: []string{"secrets"}},
				},
			},
		},
	}
	badDiffBounds := &faberv1alpha1.PolicyTemplate{
		ObjectMeta: metav1.ObjectMeta{Name: "bad-diff", Namespace: "faber", Generation: 1},
		Spec: faberv1alpha1.PolicyTemplateSpec{
			SystemPrompt: "Edit manifests",
			DiffPolicy:   &faberv1alpha1.DiffPolicyConfig{MaxChangedFiles: int32PtrForTest(1001)},
		},
	}
	crossNSSandbox := &faberv1alpha1.PolicyTemplate{
		ObjectMeta: metav1.ObjectMeta{Name: "cross-ns-sandbox", Namespace: "faber", Generation: 1},
		Spec: faberv1alpha1.PolicyTemplateSpec{
			SystemPrompt: "Edit manifests",
			Tools: faberv1alpha1.ToolsConfig{
				Sandbox: &faberv1alpha1.SandboxToolConfig{
					Enabled:     true,
					TemplateRef: &faberv1alpha1.ObjectRef{Name: "other-tmpl", Namespace: "other-ns"},
				},
			},
		},
	}
	missingNP := &faberv1alpha1.PolicyTemplate{
		ObjectMeta: metav1.ObjectMeta{Name: "missing-np", Namespace: "faber", Generation: 1},
		Spec: faberv1alpha1.PolicyTemplateSpec{
			SystemPrompt:            "Audit pods",
			NotificationProfileRefs: []faberv1alpha1.LocalObjectRef{{Name: "does-not-exist"}},
		},
	}

	cl := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&faberv1alpha1.PolicyTemplate{}).
		WithObjects(apiSecret, mp, np, validPreset, badCEL, badSchema, secretScope, badDiffBounds, crossNSSandbox, missingNP).
		Build()

	rec := &PolicyTemplateReconciler{
		Client:                  cl,
		Scheme:                  scheme,
		AllowCrossNamespaceRefs: false,
	}

	for _, tc := range []struct {
		name       string
		wantReady  bool
		wantReason string
	}{
		{name: "valid-preset", wantReady: true, wantReason: "Reconciled"},
		{name: "bad-cel", wantReady: false, wantReason: "ValidationFailed"},
		{name: "bad-schema", wantReady: false, wantReason: "ValidationFailed"},
		{name: "secret-scope", wantReady: false, wantReason: "ValidationFailed"},
		{name: "bad-diff", wantReady: false, wantReason: "ValidationFailed"},
		{name: "cross-ns-sandbox", wantReady: false, wantReason: reasonCrossNamespaceRefDenied},
		{name: "missing-np", wantReady: false, wantReason: "ValidationFailed"},
	} {
		if _, err := rec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "faber", Name: tc.name}}); err != nil {
			t.Fatalf("Reconcile(%s): %v", tc.name, err)
		}
		var got faberv1alpha1.PolicyTemplate
		if err := cl.Get(ctx, types.NamespacedName{Namespace: "faber", Name: tc.name}, &got); err != nil {
			t.Fatalf("Get(%s): %v", tc.name, err)
		}
		if got.Status.Ready != tc.wantReady {
			t.Errorf("%s Ready = %v, want %v (conds=%+v)", tc.name, got.Status.Ready, tc.wantReady, got.Status.Conditions)
		}
		cond := meta.FindStatusCondition(got.Status.Conditions, conditionTypeReady)
		if cond == nil || cond.Reason != tc.wantReason {
			t.Errorf("%s Ready reason = %+v, want %q", tc.name, cond, tc.wantReason)
		}
	}
}

func TestNotificationProfileAndPolicyTemplateEndToEndDispatch(t *testing.T) {
	ctx := context.Background()
	scheme := newControllerScheme(t)

	var (
		mu       sync.Mutex
		received []struct {
			path string
			msg  notify.Notification
		}
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var msg notify.Notification
		if err := json.NewDecoder(r.Body).Decode(&msg); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		mu.Lock()
		received = append(received, struct {
			path string
			msg  notify.Notification
		}{path: r.URL.Path, msg: msg})
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	apiSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "faber-litellm", Namespace: "faber"},
		Data:       map[string][]byte{"apiKey": []byte("sk-test")},
	}
	ghSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "faber-gh", Namespace: "faber"},
		Data:       map[string][]byte{"token": []byte("ghp_test")},
	}
	mp := &faberv1alpha1.ModelProfile{
		ObjectMeta: metav1.ObjectMeta{Name: "default-flash", Namespace: "faber"},
		Spec: faberv1alpha1.ModelProfileSpec{
			Endpoint: faberv1alpha1.ModelEndpointConfig{
				BaseURL:         "http://litellm.ai:4000/v1",
				APIKeySecretRef: faberv1alpha1.SecretKeyRef{Name: "faber-litellm", Key: "apiKey"},
			},
			Primary: "deepseek-v4.1-flash",
		},
	}

	// 5-layer notification hierarchy:
	// L1 repo default -> shared:/l1-shared, audit:/l1-audit
	// L2 tmpl profile -> shared:/l2-shared, sec:/l2-sec
	// L3 tmpl inline  -> shared:/l3-shared
	// L4 policy prof  -> shared:/l4-shared
	// L5 policy inline-> sec:/l5-sec
	repoNP := &faberv1alpha1.NotificationProfile{
		ObjectMeta: metav1.ObjectMeta{Name: "repo-notifs", Namespace: "faber"},
		Spec: faberv1alpha1.NotificationProfileSpec{
			Targets: []faberv1alpha1.NotificationTarget{
				{Name: "shared", Type: faberv1alpha1.NotificationTargetWebhook, URL: srv.URL + "/l1-shared", Events: []faberv1alpha1.NotificationEvent{faberv1alpha1.NotificationEventNotify}},
				{Name: "audit", Type: faberv1alpha1.NotificationTargetWebhook, URL: srv.URL + "/l1-audit", Events: []faberv1alpha1.NotificationEvent{faberv1alpha1.NotificationEventNotify}},
			},
		},
	}
	tmplNP := &faberv1alpha1.NotificationProfile{
		ObjectMeta: metav1.ObjectMeta{Name: "tmpl-notifs", Namespace: "faber"},
		Spec: faberv1alpha1.NotificationProfileSpec{
			Targets: []faberv1alpha1.NotificationTarget{
				{Name: "shared", Type: faberv1alpha1.NotificationTargetWebhook, URL: srv.URL + "/l2-shared", Events: []faberv1alpha1.NotificationEvent{faberv1alpha1.NotificationEventNotify}},
				{Name: "sec", Type: faberv1alpha1.NotificationTargetWebhook, URL: srv.URL + "/l2-sec", Events: []faberv1alpha1.NotificationEvent{faberv1alpha1.NotificationEventNotify}},
			},
		},
	}
	policyNP := &faberv1alpha1.NotificationProfile{
		ObjectMeta: metav1.ObjectMeta{Name: "policy-notifs", Namespace: "faber"},
		Spec: faberv1alpha1.NotificationProfileSpec{
			Targets: []faberv1alpha1.NotificationTarget{
				{Name: "shared", Type: faberv1alpha1.NotificationTargetWebhook, URL: srv.URL + "/l4-shared", Events: []faberv1alpha1.NotificationEvent{faberv1alpha1.NotificationEventNotify, faberv1alpha1.NotificationEventFailed}},
			},
		},
	}

	repo := &faberv1alpha1.GitOpsRepository{
		ObjectMeta: metav1.ObjectMeta{Name: "home-ops", Namespace: "faber"},
		Spec: faberv1alpha1.GitOpsRepositorySpec{
			Forge: &faberv1alpha1.ForgeConfig{
				Provider:       faberv1alpha1.ForgeProviderGitHub,
				Owner:          "faberops",
				Repo:           "home-ops",
				TokenSecretRef: &faberv1alpha1.SecretKeyRef{Name: "faber-gh", Key: "token"},
			},
			DefaultModelProfileRef:         &faberv1alpha1.LocalObjectRef{Name: "default-flash"},
			DefaultNotificationProfileRefs: []faberv1alpha1.LocalObjectRef{{Name: "repo-notifs"}},
		},
	}

	tmpl := &faberv1alpha1.PolicyTemplate{
		ObjectMeta: metav1.ObjectMeta{Name: "audit-template", Namespace: "faber"},
		Spec: faberv1alpha1.PolicyTemplateSpec{
			SystemPrompt: "Audit cluster health and emit summary.",
			Triggers: []faberv1alpha1.TriggerSpec{
				{
					Name: "hourly",
					Cron: &faberv1alpha1.CronTrigger{Schedule: "0 * * * *"},
				},
			},
			Routes: []faberv1alpha1.RouteRule{
				{Name: "notify-shared", When: `output.action == "notify"`, Action: faberv1alpha1.RouteActionNotify, Target: "shared"},
				{Name: "notify-audit", When: `output.action == "notify"`, Action: faberv1alpha1.RouteActionNotify, Target: "audit"},
				{Name: "notify-sec", When: `output.action == "notify"`, Action: faberv1alpha1.RouteActionNotify, Target: "sec"},
			},
			NotificationProfileRefs: []faberv1alpha1.LocalObjectRef{{Name: "tmpl-notifs"}},
			Notifications: []faberv1alpha1.NotificationTarget{
				{Name: "shared", Type: faberv1alpha1.NotificationTargetWebhook, URL: srv.URL + "/l3-shared", Events: []faberv1alpha1.NotificationEvent{faberv1alpha1.NotificationEventNotify}},
			},
		},
	}

	policy := &faberv1alpha1.MaintenancePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "cluster-audit", Namespace: "faber", Generation: 1},
		Spec: faberv1alpha1.MaintenancePolicySpec{
			TemplateRef:             &faberv1alpha1.LocalObjectRef{Name: "audit-template"},
			RepositoryRef:           faberv1alpha1.LocalObjectRef{Name: "home-ops"},
			NotificationProfileRefs: []faberv1alpha1.LocalObjectRef{{Name: "policy-notifs"}},
			Notifications: []faberv1alpha1.NotificationTarget{
				{Name: "sec", Type: faberv1alpha1.NotificationTargetWebhook, URL: srv.URL + "/l5-sec", Events: []faberv1alpha1.NotificationEvent{faberv1alpha1.NotificationEventNotify}},
			},
		},
	}

	run := &faberv1alpha1.RemediationRun{
		ObjectMeta: metav1.ObjectMeta{Name: "audit-run-1", Namespace: "faber", Generation: 1},
		Spec: faberv1alpha1.RemediationRunSpec{
			PolicyRef:     faberv1alpha1.LocalObjectRef{Name: "cluster-audit"},
			TriggerSource: "manual",
		},
	}

	cl := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&faberv1alpha1.MaintenancePolicy{}, &faberv1alpha1.RemediationRun{}, &faberv1alpha1.GitOpsRepository{}).
		WithObjects(apiSecret, ghSecret, mp, repoNP, tmplNP, policyNP, repo, tmpl, policy, run).
		Build()

	// 1. Reconcile MaintenancePolicy -> verifies ActiveTemplate, Ready=True, and cron trigger sync from PolicyTemplate.
	cronSched, err := trigger.NewCronScheduler(trigger.CronSchedulerConfig{K8sClient: cl})
	if err != nil {
		t.Fatalf("NewCronScheduler: %v", err)
	}
	polRec := &MaintenancePolicyReconciler{
		Client: cl,
		Scheme: scheme,
		Cron:   cronSched,
	}
	if _, err := polRec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "faber", Name: "cluster-audit"}}); err != nil {
		t.Fatalf("MaintenancePolicy Reconcile: %v", err)
	}
	var gotPol faberv1alpha1.MaintenancePolicy
	if err := cl.Get(ctx, types.NamespacedName{Namespace: "faber", Name: "cluster-audit"}, &gotPol); err != nil {
		t.Fatalf("Get policy: %v", err)
	}
	if !gotPol.Status.Ready {
		t.Fatalf("expected MaintenancePolicy Ready=true, conds=%+v", gotPol.Status.Conditions)
	}
	if gotPol.Status.ActiveTemplate != "audit-template" {
		t.Fatalf("ActiveTemplate = %q, want audit-template", gotPol.Status.ActiveTemplate)
	}
	if cronSched.EntryCount("faber", "cluster-audit") != 1 {
		t.Fatalf("expected 1 cron trigger synced from PolicyTemplate, got %d", cronSched.EntryCount("faber", "cluster-audit"))
	}

	// 2. Execute RemediationRun -> verifies Notify routes dispatch to layered NotificationProfile endpoints.
	st, err := store.OpenSQLite(ctx, store.SQLiteOptions{Path: filepath.Join(t.TempDir(), "faber.db")})
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	defer func() {
		if closeErr := st.Close(); closeErr != nil {
			t.Errorf("close sqlite store: %v", closeErr)
		}
	}()

	router, err := notify.NewRouter(notify.RouterConfig{K8sReader: cl, HTTPClient: srv.Client()})
	if err != nil {
		t.Fatalf("NewRouter: %v", err)
	}
	runRec := &RemediationRunReconciler{
		Client:   cl,
		Scheme:   scheme,
		Store:    st,
		Notifier: router,
		LLMClientFactory: func(_ llm.ClientConfig) (llm.Client, error) {
			return &stubLLMClient{
				resp: &llm.Response{
					Model:        "deepseek-v4.1-flash",
					Content:      `{"action":"notify","summary":"Two certificates expiring soon","findings":["cert-a"],"recommendedAction":"Renew"}`,
					FinishReason: "stop",
				},
			}, nil
		},
		Now: func() time.Time { return time.Date(2026, 11, 30, 15, 0, 0, 0, time.UTC) },
	}
	if _, err := runRec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "faber", Name: "audit-run-1"}}); err != nil {
		t.Fatalf("RemediationRun Reconcile: %v", err)
	}

	var gotRun faberv1alpha1.RemediationRun
	if err := cl.Get(ctx, types.NamespacedName{Namespace: "faber", Name: "audit-run-1"}, &gotRun); err != nil {
		t.Fatalf("Get run: %v", err)
	}
	if gotRun.Status.Phase != faberv1alpha1.RunPhaseSucceeded {
		t.Fatalf("run phase = %s, want Succeeded (conds=%+v)", gotRun.Status.Phase, gotRun.Status.Conditions)
	}

	mu.Lock()
	defer mu.Unlock()
	gotPaths := make([]string, 0, len(received))
	for _, r := range received {
		gotPaths = append(gotPaths, r.path)
	}
	slices.Sort(gotPaths)
	wantPaths := []string{"/l1-audit", "/l4-shared", "/l5-sec"}
	if !slices.Equal(gotPaths, wantPaths) {
		t.Fatalf("dispatched notification paths = %v, want %v", gotPaths, wantPaths)
	}
}

func TestWatchFanOutForNotificationProfileAndPolicyTemplate(t *testing.T) {
	ctx := context.Background()
	scheme := newControllerScheme(t)

	np := &faberv1alpha1.NotificationProfile{ObjectMeta: metav1.ObjectMeta{Name: "ops-notifs", Namespace: "faber"}}
	repoUsingNP := &faberv1alpha1.GitOpsRepository{
		ObjectMeta: metav1.ObjectMeta{Name: "repo-using-np", Namespace: "faber"},
		Spec: faberv1alpha1.GitOpsRepositorySpec{
			DefaultNotificationProfileRefs: []faberv1alpha1.LocalObjectRef{{Name: "ops-notifs"}},
		},
	}
	repoOther := &faberv1alpha1.GitOpsRepository{
		ObjectMeta: metav1.ObjectMeta{Name: "repo-other", Namespace: "faber"},
	}
	tmplUsingNP := &faberv1alpha1.PolicyTemplate{
		ObjectMeta: metav1.ObjectMeta{Name: "tmpl-using-np", Namespace: "faber"},
		Spec: faberv1alpha1.PolicyTemplateSpec{
			SystemPrompt:            "Template prompt",
			NotificationProfileRefs: []faberv1alpha1.LocalObjectRef{{Name: "ops-notifs"}},
		},
	}
	polDirectNP := &faberv1alpha1.MaintenancePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "pol-direct-np", Namespace: "faber"},
		Spec: faberv1alpha1.MaintenancePolicySpec{
			SystemPrompt:            "Direct",
			NotificationProfileRefs: []faberv1alpha1.LocalObjectRef{{Name: "ops-notifs"}},
		},
	}
	polViaRepoNP := &faberv1alpha1.MaintenancePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "pol-via-repo-np", Namespace: "faber"},
		Spec: faberv1alpha1.MaintenancePolicySpec{
			SystemPrompt:  "Via repo",
			RepositoryRef: faberv1alpha1.LocalObjectRef{Name: "repo-using-np"},
		},
	}
	polViaTmplNP := &faberv1alpha1.MaintenancePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "pol-via-tmpl-np", Namespace: "faber"},
		Spec: faberv1alpha1.MaintenancePolicySpec{
			TemplateRef: &faberv1alpha1.LocalObjectRef{Name: "tmpl-using-np"},
		},
	}
	polUnrelated := &faberv1alpha1.MaintenancePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "pol-unrelated", Namespace: "faber"},
		Spec: faberv1alpha1.MaintenancePolicySpec{
			SystemPrompt:  "Unrelated",
			RepositoryRef: faberv1alpha1.LocalObjectRef{Name: "repo-other"},
		},
	}

	cl := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(np, repoUsingNP, repoOther, tmplUsingNP, polDirectNP, polViaRepoNP, polViaTmplNP, polUnrelated).
		Build()

	repoRec := &GitOpsRepositoryReconciler{Client: cl, Scheme: scheme}
	repoReqs := repoRec.enqueueReposForNotificationProfile(ctx, np)
	if len(repoReqs) != 1 || repoReqs[0].Name != "repo-using-np" {
		t.Fatalf("enqueueReposForNotificationProfile = %+v, want [repo-using-np]", repoReqs)
	}

	tmplRec := &PolicyTemplateReconciler{Client: cl, Scheme: scheme}
	tmplReqs := tmplRec.enqueueTemplatesForNotificationProfile(ctx, np)
	if len(tmplReqs) != 1 || tmplReqs[0].Name != "tmpl-using-np" {
		t.Fatalf("enqueueTemplatesForNotificationProfile = %+v, want [tmpl-using-np]", tmplReqs)
	}

	polRec := &MaintenancePolicyReconciler{Client: cl, Scheme: scheme}
	polNPReqs := polRec.enqueuePoliciesForNotificationProfile(ctx, np)
	var polNPNames []string
	for _, r := range polNPReqs {
		polNPNames = append(polNPNames, r.Name)
	}
	slices.Sort(polNPNames)
	wantNPPolicies := []string{"pol-direct-np", "pol-unrelated", "pol-via-repo-np", "pol-via-tmpl-np"}
	if !slices.Equal(polNPNames, wantNPPolicies) {
		t.Fatalf("enqueuePoliciesForNotificationProfile = %v, want %v", polNPNames, wantNPPolicies)
	}

	polTmplReqs := polRec.enqueuePoliciesForPolicyTemplate(ctx, tmplUsingNP)
	if len(polTmplReqs) != 1 || polTmplReqs[0].Name != "pol-via-tmpl-np" {
		t.Fatalf("enqueuePoliciesForPolicyTemplate = %+v, want [pol-via-tmpl-np]", polTmplReqs)
	}
}

func TestSampleNotificationProfileAndPolicyTemplateValid(t *testing.T) {
	ctx := context.Background()
	scheme := newControllerScheme(t)

	npRaw, err := os.ReadFile(filepath.Join("..", "..", "..", "config", "samples", "default-notification-profile.yaml"))
	if err != nil {
		t.Fatalf("read default-notification-profile.yaml: %v", err)
	}
	var np faberv1alpha1.NotificationProfile
	if err := sigsyaml.Unmarshal(npRaw, &np); err != nil {
		t.Fatalf("unmarshal NotificationProfile sample: %v", err)
	}

	tmplRaw, err := os.ReadFile(filepath.Join("..", "..", "..", "config", "samples", "custom-policy-template.yaml"))
	if err != nil {
		t.Fatalf("read custom-policy-template.yaml: %v", err)
	}
	var tmpl faberv1alpha1.PolicyTemplate
	if err := sigsyaml.Unmarshal(tmplRaw, &tmpl); err != nil {
		t.Fatalf("unmarshal PolicyTemplate sample: %v", err)
	}

	mpRaw, err := os.ReadFile(filepath.Join("..", "..", "..", "config", "samples", "default-model-profile.yaml"))
	if err != nil {
		t.Fatalf("read default-model-profile.yaml: %v", err)
	}
	var mp faberv1alpha1.ModelProfile
	if err := sigsyaml.Unmarshal(mpRaw, &mp); err != nil {
		t.Fatalf("unmarshal ModelProfile sample: %v", err)
	}

	tpRaw, err := os.ReadFile(filepath.Join("..", "..", "..", "config", "samples", "observability-tool-profile.yaml"))
	if err != nil {
		t.Fatalf("read observability-tool-profile.yaml: %v", err)
	}
	var tp faberv1alpha1.ToolProfile
	if err := sigsyaml.Unmarshal(tpRaw, &tp); err != nil {
		t.Fatalf("unmarshal ToolProfile sample: %v", err)
	}

	whSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "faber-notify-webhook", Namespace: "faber"},
		Data:       map[string][]byte{"hmacSecret": []byte("test-hmac")},
	}
	mxSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "faber-notify-matrix", Namespace: "faber"},
		Data:       map[string][]byte{"accessToken": []byte("syt_test")},
	}

	cl := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&faberv1alpha1.NotificationProfile{}, &faberv1alpha1.PolicyTemplate{}).
		WithObjects(&np, &tmpl, &mp, &tp, whSecret, mxSecret).
		Build()

	npRec := &NotificationProfileReconciler{Client: cl, Scheme: scheme}
	if _, err := npRec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: np.Namespace, Name: np.Name}}); err != nil {
		t.Fatalf("reconcile sample NotificationProfile: %v", err)
	}
	var gotNP faberv1alpha1.NotificationProfile
	if err := cl.Get(ctx, types.NamespacedName{Namespace: np.Namespace, Name: np.Name}, &gotNP); err != nil {
		t.Fatalf("get sample NotificationProfile: %v", err)
	}
	if !gotNP.Status.Ready {
		t.Fatalf("sample NotificationProfile not ready: %+v", gotNP.Status.Conditions)
	}

	tmplRec := &PolicyTemplateReconciler{Client: cl, Scheme: scheme}
	if _, err := tmplRec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: tmpl.Namespace, Name: tmpl.Name}}); err != nil {
		t.Fatalf("reconcile sample PolicyTemplate: %v", err)
	}
	var gotTmpl faberv1alpha1.PolicyTemplate
	if err := cl.Get(ctx, types.NamespacedName{Namespace: tmpl.Namespace, Name: tmpl.Name}, &gotTmpl); err != nil {
		t.Fatalf("get sample PolicyTemplate: %v", err)
	}
	if !gotTmpl.Status.Ready {
		t.Fatalf("sample PolicyTemplate not ready: %+v", gotTmpl.Status.Conditions)
	}
}

func int32PtrForTest(v int32) *int32 {
	return &v
}
