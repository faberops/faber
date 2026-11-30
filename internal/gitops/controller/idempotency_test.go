package controller

import (
	"context"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/event"

	faberv1alpha1 "github.com/faberops/faber/api/v1alpha1"
	"github.com/faberops/faber/internal/engine/llm"
	"github.com/faberops/faber/internal/store"
)

// staleStatusClient simulates a controller-runtime informer cache that returns
// a stale Running status on a subsequent Reconcile right after Status().Update
// wrote Succeeded to the API server.
type staleStatusClient struct {
	client.Client
	stalePhase faberv1alpha1.RunPhase
	forceStale atomic.Bool
}

func (c *staleStatusClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if err := c.Client.Get(ctx, key, obj, opts...); err != nil {
		return err
	}
	if c.forceStale.Load() {
		if run, ok := obj.(*faberv1alpha1.RemediationRun); ok {
			run.Status.Phase = c.stalePhase
		}
	}
	return nil
}

type countingLLMClient struct {
	calls atomic.Int32
}

func (c *countingLLMClient) Generate(_ context.Context, _ llm.Request) (*llm.Response, error) {
	c.calls.Add(1)
	return &llm.Response{
		Content: `{"action":"noop","summary":"nothing to change"}`,
		Usage:   llm.Usage{InputTokens: 10, OutputTokens: 5, CostUSD: 0.0001},
	}, nil
}

func TestRemediationRunStaleCacheDoesNotDoubleExecute(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(ctx, store.SQLiteOptions{Path: filepath.Join(t.TempDir(), "faber.db")})
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Errorf("close store: %v", err)
		}
	})

	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatalf("AddToScheme core: %v", err)
	}
	if err := faberv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("AddToScheme faber: %v", err)
	}

	runID := "11111111-2222-3333-4444-555555555555"
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "faber-litellm", Namespace: "faber"},
		Data:       map[string][]byte{"apiKey": []byte("test-key")},
	}
	repo := &faberv1alpha1.GitOpsRepository{
		ObjectMeta: metav1.ObjectMeta{Name: "home-ops", Namespace: "faber"},
		Spec: faberv1alpha1.GitOpsRepositorySpec{
			GitHub: &faberv1alpha1.GitHubConfig{
				Owner:               "janpuc",
				Repo:                "home-ops",
				DefaultBranch:       "main",
				AppID:               1,
				InstallationID:      1,
				PrivateKeySecretRef: faberv1alpha1.SecretKeyRef{Name: "faber-gh", Key: "privateKey"},
			},
		},
	}
	pol := &faberv1alpha1.MaintenancePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "ops-hygiene", Namespace: "faber"},
		Spec: faberv1alpha1.MaintenancePolicySpec{
			RepositoryRef: faberv1alpha1.LocalObjectRef{Name: repo.Name},
			Model: faberv1alpha1.ModelConfig{
				EndpointRef: &faberv1alpha1.ModelEndpointConfig{
					BaseURL:         "http://litellm.local/v1",
					Protocol:        faberv1alpha1.ModelProtocolOpenAI,
					APIKeySecretRef: faberv1alpha1.SecretKeyRef{Name: secret.Name, Key: "apiKey"},
				},
				Primary: "opencode-go/deepseek-v4.1-flash",
			},
			SystemPrompt: "Audit silences.",
		},
	}
	run := &faberv1alpha1.RemediationRun{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "ops-hygiene-sync-1",
			Namespace: "faber",
			UID:       types.UID("uid-sync-1"),
			Annotations: map[string]string{
				faberv1alpha1.AnnotationRunID: runID,
			},
			CreationTimestamp: metav1.NewTime(time.Now().UTC()),
		},
		Spec: faberv1alpha1.RemediationRunSpec{
			PolicyRef:     faberv1alpha1.LocalObjectRef{Name: pol.Name},
			TriggerSource: "sync_api",
			DedupeKey:     "sync-test",
			DryRun:        true,
		},
	}

	if err := st.CreateRun(ctx, &store.Run{
		ID:            runID,
		Namespace:     run.Namespace,
		Name:          run.Name,
		PolicyName:    pol.Name,
		RepoName:      repo.Name,
		DedupeKey:     run.Spec.DedupeKey,
		TriggerSource: run.Spec.TriggerSource,
		Phase:         string(faberv1alpha1.RunPhasePending),
		DryRun:        true,
		StartedAt:     time.Now().UTC(),
	}); err != nil {
		t.Fatalf("CreateRun: %v", err)
	}

	baseClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&faberv1alpha1.RemediationRun{}).
		WithObjects(repo, pol, secret, run).
		Build()

	staleClient := &staleStatusClient{
		Client:     baseClient,
		stalePhase: faberv1alpha1.RunPhaseRunning,
	}

	llmClient := &countingLLMClient{}
	reconciler := &RemediationRunReconciler{
		Client: staleClient,
		Scheme: scheme,
		Store:  st,
		LLMClientFactory: func(_ llm.ClientConfig) (llm.Client, error) {
			return llmClient, nil
		},
	}

	req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "faber", Name: run.Name}}
	if _, err := reconciler.Reconcile(ctx, req); err != nil {
		t.Fatalf("first Reconcile failed: %v", err)
	}
	if got := llmClient.calls.Load(); got != 1 {
		t.Fatalf("LLM calls after first reconcile = %d, want 1", got)
	}

	// Simulate a stale informer cache still showing Phase=Running on a second
	// reconcile right after Status().Update wrote Succeeded.
	staleClient.forceStale.Store(true)
	if _, err := reconciler.Reconcile(ctx, req); err != nil {
		t.Fatalf("second Reconcile (same reconciler, stale cache) failed: %v", err)
	}
	if got := llmClient.calls.Load(); got != 1 {
		t.Fatalf("LLM calls after stale-cache second reconcile = %d, want 1", got)
	}

	// Simulate a controller restart (fresh in-memory completedKeys) with stale CR
	// cache: authoritative SQLite store must still prevent double execution.
	freshReconciler := &RemediationRunReconciler{
		Client: staleClient,
		Scheme: scheme,
		Store:  st,
		LLMClientFactory: func(_ llm.ClientConfig) (llm.Client, error) {
			return llmClient, nil
		},
	}
	if _, err := freshReconciler.Reconcile(ctx, req); err != nil {
		t.Fatalf("third Reconcile (fresh reconciler, store guard) failed: %v", err)
	}
	if got := llmClient.calls.Load(); got != 1 {
		t.Fatalf("LLM calls after fresh reconciler store guard = %d, want 1", got)
	}
}

func TestRemediationRunEventPredicate(t *testing.T) {
	pred := remediationRunEventPredicate()

	oldRun := &faberv1alpha1.RemediationRun{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "r1",
			Namespace:  "faber",
			Generation: 1,
		},
		Status: faberv1alpha1.RemediationRunStatus{Phase: faberv1alpha1.RunPhasePending},
	}
	statusOnlyUpdate := oldRun.DeepCopy()
	statusOnlyUpdate.Status.Phase = faberv1alpha1.RunPhaseRunning

	if pred.Update(event.UpdateEvent{ObjectOld: oldRun, ObjectNew: statusOnlyUpdate}) {
		t.Fatal("expected status-only update to be filtered out by predicate")
	}

	cancelUpdate := oldRun.DeepCopy()
	cancelUpdate.Annotations = map[string]string{
		faberv1alpha1.AnnotationCancelRequested: "true",
	}
	if !pred.Update(event.UpdateEvent{ObjectOld: oldRun, ObjectNew: cancelUpdate}) {
		t.Fatal("expected cancel-requested annotation update to pass predicate")
	}

	genUpdate := oldRun.DeepCopy()
	genUpdate.Generation = 2
	if !pred.Update(event.UpdateEvent{ObjectOld: oldRun, ObjectNew: genUpdate}) {
		t.Fatal("expected generation update to pass predicate")
	}

	if !pred.Create(event.CreateEvent{Object: oldRun}) {
		t.Fatal("expected Create event to pass predicate")
	}
	if pred.Delete(event.DeleteEvent{Object: oldRun}) {
		t.Fatal("expected Delete event to be ignored by predicate")
	}
}
