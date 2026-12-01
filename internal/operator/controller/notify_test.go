package controller

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	faberv1alpha1 "github.com/faberops/faber/api/v1alpha1"
	"github.com/faberops/faber/internal/engine/llm"
	"github.com/faberops/faber/internal/engine/sandbox"
	"github.com/faberops/faber/internal/observability"
	"github.com/faberops/faber/internal/operator/notify"
	"github.com/faberops/faber/internal/store"
)

func TestWaitingApprovalPauseTriggersNotifierWithDeepLink(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 11, 28, 22, 0, 0, 0, time.UTC)

	const matrixToken = "syt_approval_secret_token"

	var (
		mu          sync.Mutex
		matrixCalls []struct {
			method string
			path   string
			auth   string
			body   map[string]any
		}
		webhookCalls []notify.Notification
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read body: %v", err)
		}
		mu.Lock()
		defer mu.Unlock()
		switch {
		case strings.Contains(r.URL.Path, "/_matrix/client/v3/rooms/"):
			var m map[string]any
			if err := json.Unmarshal(raw, &m); err != nil {
				t.Errorf("unmarshal matrix body: %v", err)
			}
			matrixCalls = append(matrixCalls, struct {
				method string
				path   string
				auth   string
				body   map[string]any
			}{
				method: r.Method,
				path:   r.URL.EscapedPath(),
				auth:   r.Header.Get("Authorization"),
				body:   m,
			})
		case r.URL.Path == "/default-webhook":
			var n notify.Notification
			if err := json.Unmarshal(raw, &n); err != nil {
				t.Errorf("unmarshal webhook body: %v", err)
			}
			webhookCalls = append(webhookCalls, n)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	st, err := store.OpenSQLite(ctx, store.SQLiteOptions{Path: filepath.Join(t.TempDir(), "notify-approval.db")})
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Errorf("close sqlite: %v", err)
		}
	})

	scheme := newControllerScheme(t)
	runID := "11111111-2222-3333-4444-555555555555"
	repo := &faberv1alpha1.GitOpsRepository{
		ObjectMeta: metav1.ObjectMeta{Name: "home-ops", Namespace: "faber"},
		Spec: faberv1alpha1.GitOpsRepositorySpec{
			GitHub: &faberv1alpha1.GitHubConfig{Owner: "janpuc", Repo: "home-ops", DefaultBranch: "main"},
		},
	}
	policy := &faberv1alpha1.MaintenancePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "flux-fixer", Namespace: "faber"},
		Spec: faberv1alpha1.MaintenancePolicySpec{
			RepositoryRef: faberv1alpha1.LocalObjectRef{Name: "home-ops"},
			Model: faberv1alpha1.ModelConfig{
				EndpointRef: &faberv1alpha1.ModelEndpointConfig{
					BaseURL:         "http://litellm.local/v1",
					APIKeySecretRef: faberv1alpha1.SecretKeyRef{Name: "litellm", Key: "apiKey"},
				},
				Primary: "deepseek-v4.1-flash",
			},
			Policy: faberv1alpha1.ExecutionPolicy{
				ApprovalTimeout: &metav1.Duration{Duration: 12 * time.Hour},
			},
			Tools: faberv1alpha1.ToolsConfig{
				Sandbox: &faberv1alpha1.SandboxToolConfig{Enabled: true},
			},
			DiffPolicy: &faberv1alpha1.DiffPolicyConfig{
				AllowPaths: []string{"kubernetes/apps/**"},
			},
			SystemPrompt: "Fix broken manifests.",
			Routes: []faberv1alpha1.RouteRule{
				{
					Name:            "open-pr",
					When:            `output.action == "open_pr"`,
					Action:          faberv1alpha1.RouteActionOpenPR,
					RequireApproval: true,
				},
			},
			Notifications: []faberv1alpha1.NotificationTarget{
				{
					Name:      "reviewers-matrix",
					Type:      faberv1alpha1.NotificationTargetMatrix,
					URL:       srv.URL,
					RoomID:    "!reviewers:janpuc.com",
					SecretRef: &faberv1alpha1.SecretKeyRef{Name: "matrix-auth", Key: "token"},
					Events:    []faberv1alpha1.NotificationEvent{faberv1alpha1.NotificationEventWaitingApproval},
				},
			},
		},
	}
	run := &faberv1alpha1.RemediationRun{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "flux-fixer-run-1",
			Namespace: "faber",
			UID:       types.UID("uid-notify-approval-1"),
			Annotations: map[string]string{
				faberv1alpha1.AnnotationRunID: runID,
			},
			CreationTimestamp: metav1.NewTime(now),
		},
		Spec: faberv1alpha1.RemediationRunSpec{
			PolicyRef:     faberv1alpha1.LocalObjectRef{Name: "flux-fixer"},
			TriggerSource: "manual",
		},
	}

	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&faberv1alpha1.MaintenancePolicy{}, &faberv1alpha1.RemediationRun{}).
		WithObjects(
			repo,
			policy,
			run,
			&corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "litellm", Namespace: "faber"},
				Data:       map[string][]byte{"apiKey": []byte("test-key")},
			},
			&corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "matrix-auth", Namespace: "faber"},
				Data:       map[string][]byte{"token": []byte(matrixToken)},
			},
		).
		Build()

	metrics := observability.NewMetrics()
	router, err := notify.NewRouter(notify.RouterConfig{
		K8sReader:  k8sClient,
		HTTPClient: srv.Client(),
		PublicURL:  "https://faber.example.com",
		Defaults: notify.DefaultSinksConfig{
			WebhookURL: srv.URL + "/default-webhook",
		},
		Metrics: metrics,
		Now:     func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewRouter: %v", err)
	}

	sbProv := &approvalTestSandboxProvider{
		diff: &sandbox.DiffResult{
			Additions: []sandbox.FileChange{
				{Path: "kubernetes/apps/media/plex/ks.yaml", Content: []byte("kind: Kustomization\n")},
			},
			UnifiedDiff:  "--- a/kubernetes/apps/media/plex/ks.yaml\n+++ b/kubernetes/apps/media/plex/ks.yaml\n+kind: Kustomization\n",
			ChangedFiles: 1,
			ChangedLines: 2,
		},
	}

	rec := &RemediationRunReconciler{
		Client:          k8sClient,
		Scheme:          scheme,
		Store:           st,
		Metrics:         metrics,
		Notifier:        router,
		SandboxProvider: sbProv,
		LLMClientFactory: func(_ llm.ClientConfig) (llm.Client, error) {
			return &approvalTestLLM{
				content: `{"action":"open_pr","summary":"Updated stale kustomization path","rootCause":"stale kustomization path"}`,
			}, nil
		},
		Now: func() time.Time { return now },
	}

	if _, err := rec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "faber", Name: run.Name}}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	var updated faberv1alpha1.RemediationRun
	if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: "faber", Name: run.Name}, &updated); err != nil {
		t.Fatalf("get updated run: %v", err)
	}
	if updated.Status.Phase != faberv1alpha1.RunPhaseWaitingApproval {
		t.Fatalf("phase = %q, want WaitingApproval", updated.Status.Phase)
	}

	wantURL := "https://faber.example.com/runs/" + runID
	wantExpiry := now.Add(12 * time.Hour).UTC().Format(time.RFC3339)

	mu.Lock()
	defer mu.Unlock()
	if len(matrixCalls) != 1 {
		t.Fatalf("expected 1 Matrix call, got %d", len(matrixCalls))
	}
	if matrixCalls[0].method != http.MethodPut || matrixCalls[0].auth != "Bearer "+matrixToken {
		t.Errorf("unexpected Matrix request meta: method=%q auth=%q", matrixCalls[0].method, matrixCalls[0].auth)
	}
	htmlBody, ok := matrixCalls[0].body["formatted_body"].(string)
	if !ok {
		t.Fatalf("Matrix formatted_body is not a string: %T", matrixCalls[0].body["formatted_body"])
	}
	if !strings.Contains(htmlBody, wantURL) || !strings.Contains(htmlBody, "1 file(s), 2 line(s) changed") || !strings.Contains(htmlBody, wantExpiry) {
		t.Errorf("Matrix HTML missing expected deep link, diff summary or expiry:\n%s", htmlBody)
	}

	if len(webhookCalls) != 1 {
		t.Fatalf("expected 1 default webhook call, got %d", len(webhookCalls))
	}
	wh := webhookCalls[0]
	if wh.Event != notify.EventWaitingApproval || wh.RunURL != wantURL || wh.RunID != runID {
		t.Errorf("unexpected webhook payload: %+v", wh)
	}
	if wh.Details["expiresAt"] != wantExpiry {
		t.Errorf("webhook expiresAt = %v, want %q", wh.Details["expiresAt"], wantExpiry)
	}
	if wh.Details["diffSummary"] != "1 file(s), 2 line(s) changed" {
		t.Errorf("webhook diffSummary = %v", wh.Details["diffSummary"])
	}

	if got := testutil.ToFloat64(metrics.NotificationsTotal.WithLabelValues("flux-fixer", "reviewers-matrix", notify.EventWaitingApproval, observability.NotificationStatusSent)); got != 1 {
		t.Errorf("matrix metric = %v, want 1", got)
	}
	if got := testutil.ToFloat64(metrics.NotificationsTotal.WithLabelValues("flux-fixer", notify.DefaultWebhookSinkName, notify.EventWaitingApproval, observability.NotificationStatusSent)); got != 1 {
		t.Errorf("default webhook metric = %v, want 1", got)
	}
}

func TestCircuitBreakerTripsTriggerNotifierRateLimited(t *testing.T) {
	ctx := context.Background()
	curTime := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)

	var (
		mu       sync.Mutex
		received []notify.Notification
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read notification body: %v", err)
		}
		var n notify.Notification
		if err := json.Unmarshal(raw, &n); err != nil {
			t.Errorf("unmarshal notification: %v", err)
		}
		mu.Lock()
		received = append(received, n)
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	policy := &faberv1alpha1.MaintenancePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "ops-hygiene", Namespace: "faber"},
		Spec: faberv1alpha1.MaintenancePolicySpec{
			RepositoryRef: faberv1alpha1.LocalObjectRef{Name: "home-ops"},
			Model: faberv1alpha1.ModelConfig{
				EndpointRef: &faberv1alpha1.ModelEndpointConfig{
					BaseURL:         "http://litellm.local",
					APIKeySecretRef: faberv1alpha1.SecretKeyRef{Name: "litellm", Key: "api-key"},
				},
				Primary: "deepseek-v4.1-flash",
			},
			Policy: faberv1alpha1.ExecutionPolicy{
				MaxConsecutiveFailures: 2,
				CircuitOpenCooldown:    &metav1.Duration{Duration: 2 * time.Hour},
			},
			SystemPrompt: "Check hygiene.",
		},
	}
	run1 := &faberv1alpha1.RemediationRun{
		ObjectMeta: metav1.ObjectMeta{Name: "cb-run-1", Namespace: "faber"},
		Spec:       faberv1alpha1.RemediationRunSpec{PolicyRef: faberv1alpha1.LocalObjectRef{Name: "ops-hygiene"}, TriggerSource: "cron"},
	}
	run2 := &faberv1alpha1.RemediationRun{
		ObjectMeta: metav1.ObjectMeta{Name: "cb-run-2", Namespace: "faber"},
		Spec:       faberv1alpha1.RemediationRunSpec{PolicyRef: faberv1alpha1.LocalObjectRef{Name: "ops-hygiene"}, TriggerSource: "cron"},
	}
	run3 := &faberv1alpha1.RemediationRun{
		ObjectMeta: metav1.ObjectMeta{Name: "cb-run-3", Namespace: "faber"},
		Spec:       faberv1alpha1.RemediationRunSpec{PolicyRef: faberv1alpha1.LocalObjectRef{Name: "ops-hygiene"}, TriggerSource: "cron"},
	}

	builder, st := newCircuitBreakerFixture(t, policy, run1)
	k8sClient := builder.WithObjects(run2, run3).Build()

	// Seed 2 consecutive failures for per-policy breaker.
	for i, name := range []string{"prev-fail-1", "prev-fail-2"} {
		fin := curTime.Add(-time.Duration(20-i*10) * time.Minute)
		if err := st.CreateRun(ctx, &store.Run{
			ID:         name,
			Namespace:  "faber",
			Name:       name,
			PolicyName: "ops-hygiene",
			RepoName:   "home-ops",
			Phase:      string(faberv1alpha1.RunPhaseFailed),
			CostUSD:    0.10,
			StartedAt:  fin.Add(-time.Minute),
			FinishedAt: &fin,
		}); err != nil {
			t.Fatalf("seed failed run %s: %v", name, err)
		}
	}

	metrics := observability.NewMetrics()
	router, err := notify.NewRouter(notify.RouterConfig{
		K8sReader:  k8sClient,
		HTTPClient: srv.Client(),
		PublicURL:  "https://faber.example.com",
		Defaults:   notify.DefaultSinksConfig{WebhookURL: srv.URL},
		Metrics:    metrics,
		Now:        func() time.Time { return curTime },
	})
	if err != nil {
		t.Fatalf("NewRouter: %v", err)
	}

	rec := &RemediationRunReconciler{
		Client:                     k8sClient,
		Scheme:                     newControllerScheme(t),
		Store:                      st,
		Metrics:                    metrics,
		Notifier:                   router,
		GlobalCircuitAlertCooldown: 2 * time.Hour,
		Now:                        func() time.Time { return curTime },
	}

	// 1. First per-policy circuit trip notifies operator.
	if _, err := rec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "faber", Name: "cb-run-1"}}); err != nil {
		t.Fatalf("Reconcile cb-run-1: %v", err)
	}
	// 2. Second trip 5 minutes later (within 2h cooldown) is rate-limited (no spam).
	curTime = curTime.Add(5 * time.Minute)
	if _, err := rec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "faber", Name: "cb-run-2"}}); err != nil {
		t.Fatalf("Reconcile cb-run-2: %v", err)
	}

	mu.Lock()
	if len(received) != 1 {
		t.Fatalf("expected 1 rate-limited per-policy circuit_open notification, got %d", len(received))
	}
	if received[0].Event != notify.EventCircuitOpen || received[0].Details["scope"] != observability.CircuitBreakerScopePolicy {
		t.Errorf("unexpected per-policy notification: %+v", received[0])
	}
	mu.Unlock()

	// 3. Global 24h spend cap trip uses its own scope rate-limit key and notifies immediately.
	rec.GlobalMaxCostUSD24h = 0.15
	if _, err := rec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "faber", Name: "cb-run-3"}}); err != nil {
		t.Fatalf("Reconcile cb-run-3: %v", err)
	}

	mu.Lock()
	if len(received) != 2 {
		t.Fatalf("expected 2 total notifications after global trip, got %d", len(received))
	}
	if received[1].Event != notify.EventCircuitOpen || received[1].Details["scope"] != observability.CircuitBreakerScopeGlobal {
		t.Errorf("unexpected global circuit_open notification: %+v", received[1])
	}
	mu.Unlock()

	if got := testutil.ToFloat64(metrics.NotificationsTotal.WithLabelValues("ops-hygiene", notify.DefaultWebhookSinkName, notify.EventCircuitOpen, observability.NotificationStatusSent)); got != 2 {
		t.Errorf("circuit_open notification metric = %v, want 2", got)
	}
}

func TestRouteActionNotifyDispatchesToNamedNotificationTarget(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 11, 28, 22, 15, 0, 0, time.UTC)

	const hmacSecret = "whsec_route_target_secret"

	var (
		mu       sync.Mutex
		gotSig   string
		gotBody  []byte
		gotEvent notify.Notification
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read route notify body: %v", err)
		}
		var n notify.Notification
		if err := json.Unmarshal(raw, &n); err != nil {
			t.Errorf("unmarshal route notify payload: %v", err)
		}
		mu.Lock()
		gotSig = r.Header.Get(notify.SignatureHeader256)
		gotBody = raw
		gotEvent = n
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	st, err := store.OpenSQLite(ctx, store.SQLiteOptions{Path: filepath.Join(t.TempDir(), "route-notify.db")})
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Errorf("close sqlite: %v", err)
		}
	})

	scheme := newControllerScheme(t)
	runID := "99999999-8888-7777-6666-555555555555"
	repo := &faberv1alpha1.GitOpsRepository{
		ObjectMeta: metav1.ObjectMeta{Name: "home-ops", Namespace: "faber"},
		Spec: faberv1alpha1.GitOpsRepositorySpec{
			GitHub: &faberv1alpha1.GitHubConfig{Owner: "janpuc", Repo: "home-ops"},
		},
	}
	policy := &faberv1alpha1.MaintenancePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "alert-triage", Namespace: "faber"},
		Spec: faberv1alpha1.MaintenancePolicySpec{
			RepositoryRef: faberv1alpha1.LocalObjectRef{Name: "home-ops"},
			Model: faberv1alpha1.ModelConfig{
				EndpointRef: &faberv1alpha1.ModelEndpointConfig{
					BaseURL:         "http://litellm.local/v1",
					APIKeySecretRef: faberv1alpha1.SecretKeyRef{Name: "litellm", Key: "apiKey"},
				},
				Primary: "deepseek-v4.1-flash",
			},
			SystemPrompt: "Triage alert.",
			Routes: []faberv1alpha1.RouteRule{
				{
					Name:   "notify-ops",
					When:   `output.action == "notify"`,
					Action: faberv1alpha1.RouteActionNotify,
					Target: "ops-webhook",
				},
			},
			Notifications: []faberv1alpha1.NotificationTarget{
				{
					Name:      "ops-webhook",
					Type:      faberv1alpha1.NotificationTargetWebhook,
					URL:       srv.URL + "/ops",
					SecretRef: &faberv1alpha1.SecretKeyRef{Name: "ops-secret", Key: "hmac"},
					AuthMode:  faberv1alpha1.WebhookAuthModeHMAC,
					Events:    []faberv1alpha1.NotificationEvent{faberv1alpha1.NotificationEventNotify},
				},
			},
		},
	}
	run := &faberv1alpha1.RemediationRun{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "alert-triage-1",
			Namespace: "faber",
			UID:       types.UID("uid-route-notify-1"),
			Annotations: map[string]string{
				faberv1alpha1.AnnotationRunID: runID,
			},
		},
		Spec: faberv1alpha1.RemediationRunSpec{
			PolicyRef:     faberv1alpha1.LocalObjectRef{Name: "alert-triage"},
			TriggerSource: "webhook",
		},
	}

	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&faberv1alpha1.MaintenancePolicy{}, &faberv1alpha1.RemediationRun{}).
		WithObjects(
			repo,
			policy,
			run,
			&corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "litellm", Namespace: "faber"},
				Data:       map[string][]byte{"apiKey": []byte("test-key")},
			},
			&corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "ops-secret", Namespace: "faber"},
				Data:       map[string][]byte{"hmac": []byte(hmacSecret)},
			},
		).
		Build()

	metrics := observability.NewMetrics()
	router, err := notify.NewRouter(notify.RouterConfig{
		K8sReader:  k8sClient,
		HTTPClient: srv.Client(),
		PublicURL:  "https://faber.example.com",
		Metrics:    metrics,
		Now:        func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewRouter: %v", err)
	}

	rec := &RemediationRunReconciler{
		Client:   k8sClient,
		Scheme:   scheme,
		Store:    st,
		Metrics:  metrics,
		Notifier: router,
		LLMClientFactory: func(_ llm.ClientConfig) (llm.Client, error) {
			return &approvalTestLLM{
				content: `{"action":"notify","summary":"Certificate expires in 5 days"}`,
			}, nil
		},
		Now: func() time.Time { return now },
	}

	if _, err := rec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "faber", Name: run.Name}}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if !notify.VerifyHMACSHA256(hmacSecret, gotBody, gotSig) {
		t.Fatalf("HMAC signature mismatch on route notify: sig=%q", gotSig)
	}
	if gotEvent.Event != notify.EventNotify || gotEvent.Policy != "alert-triage" || gotEvent.RunID != runID {
		t.Errorf("unexpected route notification payload: %+v", gotEvent)
	}
	if gotEvent.RunURL != "https://faber.example.com/runs/"+runID {
		t.Errorf("RunURL = %q, want deep link", gotEvent.RunURL)
	}
	if gotEvent.Summary != "Certificate expires in 5 days" {
		t.Errorf("Summary = %q, want output summary", gotEvent.Summary)
	}
	if got := testutil.ToFloat64(metrics.NotificationsTotal.WithLabelValues("alert-triage", "ops-webhook", notify.EventNotify, observability.NotificationStatusSent)); got != 1 {
		t.Errorf("route notify metric = %v, want 1", got)
	}
}

func TestMaintenancePolicyValidationNotifications(t *testing.T) {
	ctx := context.Background()
	scheme := newControllerScheme(t)

	repo := &faberv1alpha1.GitOpsRepository{
		ObjectMeta: metav1.ObjectMeta{Name: "home-ops", Namespace: "faber"},
		Spec:       faberv1alpha1.GitOpsRepositorySpec{GitHub: &faberv1alpha1.GitHubConfig{Owner: "janpuc", Repo: "home-ops"}},
	}
	apiSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "litellm", Namespace: "faber"},
		Data:       map[string][]byte{"apiKey": []byte("k")},
	}
	matrixSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "matrix", Namespace: "faber"},
		Data:       map[string][]byte{"token": []byte("syt_abc")},
	}

	basePolicy := func(notifs []faberv1alpha1.NotificationTarget) *faberv1alpha1.MaintenancePolicy {
		return &faberv1alpha1.MaintenancePolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "test-pol", Namespace: "faber"},
			Spec: faberv1alpha1.MaintenancePolicySpec{
				RepositoryRef: faberv1alpha1.LocalObjectRef{Name: "home-ops"},
				Model: faberv1alpha1.ModelConfig{
					EndpointRef: &faberv1alpha1.ModelEndpointConfig{
						BaseURL:         "http://litellm.local",
						APIKeySecretRef: faberv1alpha1.SecretKeyRef{Name: "litellm", Key: "apiKey"},
					},
					Primary: "deepseek-v4.1-flash",
				},
				SystemPrompt:  "Check cluster.",
				Notifications: notifs,
			},
		}
	}

	cases := []struct {
		name      string
		notifs    []faberv1alpha1.NotificationTarget
		wantReady bool
	}{
		{
			name: "valid matrix and webhook",
			notifs: []faberv1alpha1.NotificationTarget{
				{
					Name:      "ops-matrix",
					Type:      faberv1alpha1.NotificationTargetMatrix,
					URL:       "https://matrix.example.com",
					RoomID:    "!ops:example.com",
					SecretRef: &faberv1alpha1.SecretKeyRef{Name: "matrix", Key: "token"},
					Events:    []faberv1alpha1.NotificationEvent{faberv1alpha1.NotificationEventWaitingApproval},
				},
				{
					Name: "ops-webhook",
					Type: faberv1alpha1.NotificationTargetWebhook,
					URL:  "https://hooks.example.com/faber",
				},
			},
			wantReady: true,
		},
		{
			name: "duplicate target name",
			notifs: []faberv1alpha1.NotificationTarget{
				{Name: "dup", Type: faberv1alpha1.NotificationTargetWebhook, URL: "https://a.example.com"},
				{Name: "dup", Type: faberv1alpha1.NotificationTargetWebhook, URL: "https://b.example.com"},
			},
			wantReady: false,
		},
		{
			name: "matrix missing roomId",
			notifs: []faberv1alpha1.NotificationTarget{
				{
					Name:      "bad-matrix",
					Type:      faberv1alpha1.NotificationTargetMatrix,
					URL:       "https://matrix.example.com",
					SecretRef: &faberv1alpha1.SecretKeyRef{Name: "matrix", Key: "token"},
				},
			},
			wantReady: false,
		},
		{
			name: "missing secretRef key",
			notifs: []faberv1alpha1.NotificationTarget{
				{
					Name:      "bad-secret",
					Type:      faberv1alpha1.NotificationTargetWebhook,
					URL:       "https://hooks.example.com",
					SecretRef: &faberv1alpha1.SecretKeyRef{Name: "matrix", Key: "nonexistent"},
				},
			},
			wantReady: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pol := basePolicy(tc.notifs)
			k8sClient := fake.NewClientBuilder().
				WithScheme(scheme).
				WithStatusSubresource(&faberv1alpha1.MaintenancePolicy{}).
				WithObjects(repo, apiSecret, matrixSecret, pol).
				Build()
			reconciler := &MaintenancePolicyReconciler{
				Client: k8sClient,
				Scheme: scheme,
			}
			if _, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "faber", Name: pol.Name}}); err != nil {
				t.Fatalf("Reconcile: %v", err)
			}
			var got faberv1alpha1.MaintenancePolicy
			if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: "faber", Name: pol.Name}, &got); err != nil {
				t.Fatalf("get policy: %v", err)
			}
			if got.Status.Ready != tc.wantReady {
				t.Errorf("Ready = %v, want %v (conditions=%+v)", got.Status.Ready, tc.wantReady, got.Status.Conditions)
			}
		})
	}
}
