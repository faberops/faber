package controller

import (
	"context"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	faberv1alpha1 "github.com/faberops/faber/api/v1alpha1"
	"github.com/faberops/faber/internal/engine/llm"
	"github.com/faberops/faber/internal/engine/runner"
	"github.com/faberops/faber/internal/observability"
	"github.com/faberops/faber/internal/store"
)

type blockingLLMClient struct {
	started chan struct{}
	once    sync.Once
}

func (b *blockingLLMClient) Generate(ctx context.Context, _ llm.Request) (*llm.Response, error) {
	b.once.Do(func() {
		close(b.started)
	})
	<-ctx.Done()
	return nil, ctx.Err()
}

type trackingSandboxSession struct {
	claimName string
	closed    atomic.Bool
}

func (s *trackingSandboxSession) ClaimName() string    { return s.claimName }
func (s *trackingSandboxSession) Tools() []runner.Tool { return nil }
func (s *trackingSandboxSession) Close(_ context.Context) error {
	s.closed.Store(true)
	return nil
}

type trackingSandboxProvider struct {
	session *trackingSandboxSession
}

func (p *trackingSandboxProvider) Acquire(_ context.Context, _ string) (runner.SandboxSession, error) {
	return p.session, nil
}

func TestCancelRegistryThreadSafeAndPreCancelRace(t *testing.T) {
	reg := NewCancelRegistry()

	// Pre-cancel before Register invokes cancelFn immediately upon Register.
	if active := reg.Cancel("pre-run"); active {
		t.Fatal("Cancel before Register should return false")
	}
	if !reg.IsCancelled("pre-run") {
		t.Fatal("expected IsCancelled=true after pre-cancel")
	}

	var preCalled atomic.Bool
	already := reg.Register("pre-run", func() { preCalled.Store(true) })
	if !already || !preCalled.Load() {
		t.Fatalf("Register after Cancel: already=%v called=%v, want true/true", already, preCalled.Load())
	}
	reg.Unregister("pre-run")
	if reg.IsCancelled("pre-run") {
		t.Fatal("expected IsCancelled=false after Unregister")
	}

	// Concurrent Register / Cancel / Unregister under -race.
	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			id := "concurrent-run"
			_, cancel := context.WithCancel(context.Background())
			reg.Register(id, cancel)
			reg.Cancel(id)
			_ = reg.IsCancelled(id)
			reg.Unregister(id)
			cancel()
			_ = idx
		}(i)
	}
	wg.Wait()
}

func TestInteractiveTriggerSkipsSettleAndReusesRunID(t *testing.T) {
	ctx := context.Background()
	scheme := newControllerScheme(t)
	st, err := store.OpenSQLite(ctx, store.SQLiteOptions{Path: filepath.Join(t.TempDir(), "ctrl.db")})
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	defer func() {
		if err := st.Close(); err != nil {
			t.Errorf("close store: %v", err)
		}
	}()

	now := time.Date(2026, 11, 28, 18, 0, 0, 0, time.UTC)
	preID := "preassigned-run-uuid-001"

	if err := st.CreateRun(ctx, &store.Run{
		ID:            preID,
		Namespace:     "faber",
		Name:          "ops-hygiene-gui-1",
		PolicyName:    "ops-hygiene",
		RepoName:      "home-ops",
		TriggerSource: "gui",
		Phase:         string(faberv1alpha1.RunPhasePending),
		StartedAt:     now,
	}); err != nil {
		t.Fatalf("CreateRun: %v", err)
	}

	llmSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "faber-llm", Namespace: "faber"},
		Data:       map[string][]byte{"apiKey": []byte("sk-key")},
	}
	repo := &faberv1alpha1.GitOpsRepository{
		ObjectMeta: metav1.ObjectMeta{Name: "home-ops", Namespace: "faber"},
		Spec: faberv1alpha1.GitOpsRepositorySpec{
			GitHub: &faberv1alpha1.GitHubConfig{
				Owner:               "janpuc",
				Repo:                "home-ops",
				AppID:               1,
				InstallationID:      2,
				PrivateKeySecretRef: faberv1alpha1.SecretKeyRef{Name: "gh", Key: "pem"},
			},
		},
	}
	policy := &faberv1alpha1.MaintenancePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "ops-hygiene", Namespace: "faber"},
		Spec: faberv1alpha1.MaintenancePolicySpec{
			RepositoryRef: faberv1alpha1.LocalObjectRef{Name: "home-ops"},
			Model: faberv1alpha1.ModelConfig{
				Primary: "deepseek-v4.1-flash",
				EndpointRef: &faberv1alpha1.ModelEndpointConfig{
					BaseURL:         "http://litellm/v1",
					APIKeySecretRef: faberv1alpha1.SecretKeyRef{Name: "faber-llm", Key: "apiKey"},
				},
			},
			Policy: faberv1alpha1.ExecutionPolicy{
				SettleWindow: &metav1.Duration{Duration: 15 * time.Minute},
			},
			SystemPrompt: "Audit silences.",
		},
	}
	run := &faberv1alpha1.RemediationRun{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "ops-hygiene-gui-1",
			Namespace:         "faber",
			CreationTimestamp: metav1.NewTime(now),
			Annotations: map[string]string{
				faberv1alpha1.AnnotationRunID: preID,
			},
		},
		Spec: faberv1alpha1.RemediationRunSpec{
			PolicyRef:     faberv1alpha1.LocalObjectRef{Name: "ops-hygiene"},
			TriggerSource: "gui",
			DryRun:        true,
			Input:         &apiextensionsv1.JSON{Raw: []byte(`{"scope":"silences"}`)},
		},
	}

	cl := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&faberv1alpha1.RemediationRun{}).
		WithObjects(llmSecret, repo, policy, run).
		Build()

	reconciler := &RemediationRunReconciler{
		Client: cl,
		Scheme: scheme,
		Store:  st,
		LLMClientFactory: func(_ llm.ClientConfig) (llm.Client, error) {
			return &stubLLMClient{
				resp: &llm.Response{
					Model:        "deepseek-v4.1-flash",
					Content:      `{"action":"noop","summary":"ok"}`,
					FinishReason: "stop",
				},
			}, nil
		},
		Now: func() time.Time { return now },
	}

	res, err := reconciler.Reconcile(ctx, ctrl.Request{
		NamespacedName: types.NamespacedName{Namespace: "faber", Name: "ops-hygiene-gui-1"},
	})
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if res.RequeueAfter != 0 {
		t.Fatalf("expected interactive trigger to skip settleWindow, got RequeueAfter=%v", res.RequeueAfter)
	}

	var gotCR faberv1alpha1.RemediationRun
	if err := cl.Get(ctx, types.NamespacedName{Namespace: "faber", Name: "ops-hygiene-gui-1"}, &gotCR); err != nil {
		t.Fatalf("Get CR: %v", err)
	}
	if gotCR.Status.Phase != faberv1alpha1.RunPhaseSucceeded {
		t.Fatalf("CR phase = %q, want Succeeded", gotCR.Status.Phase)
	}
	if gotCR.Status.TranscriptRef != preID {
		t.Fatalf("CR transcriptRef = %q, want preassigned %q", gotCR.Status.TranscriptRef, preID)
	}

	stored, err := st.GetRun(ctx, preID)
	if err != nil {
		t.Fatalf("GetRun(%s): %v", preID, err)
	}
	if stored.Phase != string(faberv1alpha1.RunPhaseSucceeded) {
		t.Fatalf("store phase = %q, want Succeeded", stored.Phase)
	}
}

func TestRemediationRunCancellationPendingSettlingAndMidRunning(t *testing.T) {
	ctx := context.Background()
	scheme := newControllerScheme(t)
	now := time.Date(2026, 11, 28, 19, 0, 0, 0, time.UTC)

	llmSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "faber-llm", Namespace: "faber"},
		Data:       map[string][]byte{"apiKey": []byte("sk-key")},
	}
	repo := &faberv1alpha1.GitOpsRepository{
		ObjectMeta: metav1.ObjectMeta{Name: "home-ops", Namespace: "faber"},
		Spec: faberv1alpha1.GitOpsRepositorySpec{
			GitHub: &faberv1alpha1.GitHubConfig{
				Owner:               "janpuc",
				Repo:                "home-ops",
				AppID:               1,
				InstallationID:      2,
				PrivateKeySecretRef: faberv1alpha1.SecretKeyRef{Name: "gh", Key: "pem"},
			},
		},
	}
	policy := &faberv1alpha1.MaintenancePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "ops-hygiene", Namespace: "faber"},
		Spec: faberv1alpha1.MaintenancePolicySpec{
			RepositoryRef: faberv1alpha1.LocalObjectRef{Name: "home-ops"},
			Model: faberv1alpha1.ModelConfig{
				Primary: "deepseek-v4.1-flash",
				EndpointRef: &faberv1alpha1.ModelEndpointConfig{
					BaseURL:         "http://litellm/v1",
					APIKeySecretRef: faberv1alpha1.SecretKeyRef{Name: "faber-llm", Key: "apiKey"},
				},
			},
			Policy: faberv1alpha1.ExecutionPolicy{
				SettleWindow: &metav1.Duration{Duration: 10 * time.Minute},
			},
			SystemPrompt: "Audit.",
		},
	}

	// Case 1: Cancel Pending run via annotation before starting.
	t.Run("pending_annotation", func(t *testing.T) {
		st, err := store.OpenSQLite(ctx, store.SQLiteOptions{Path: filepath.Join(t.TempDir(), "pending.db")})
		if err != nil {
			t.Fatalf("OpenSQLite: %v", err)
		}
		defer func() {
			if err := st.Close(); err != nil {
				t.Errorf("close store: %v", err)
			}
		}()

		runID := "cancel-pending-id"
		if err := st.CreateRun(ctx, &store.Run{
			ID:         runID,
			Namespace:  "faber",
			Name:       "run-pending",
			PolicyName: "ops-hygiene",
			RepoName:   "home-ops",
			Phase:      string(faberv1alpha1.RunPhasePending),
			StartedAt:  now,
		}); err != nil {
			t.Fatalf("CreateRun: %v", err)
		}

		run := &faberv1alpha1.RemediationRun{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "run-pending",
				Namespace: "faber",
				Annotations: map[string]string{
					faberv1alpha1.AnnotationRunID:           runID,
					faberv1alpha1.AnnotationCancelRequested: "true",
				},
			},
			Spec: faberv1alpha1.RemediationRunSpec{
				PolicyRef:     faberv1alpha1.LocalObjectRef{Name: "ops-hygiene"},
				TriggerSource: "gui",
			},
		}
		cl := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&faberv1alpha1.RemediationRun{}).WithObjects(llmSecret, repo, policy, run).Build()
		metrics := observability.NewMetrics()
		rec := &RemediationRunReconciler{
			Client:         cl,
			Scheme:         scheme,
			Store:          st,
			Metrics:        metrics,
			CancelRegistry: NewCancelRegistry(),
			Now:            func() time.Time { return now },
		}

		if _, err := rec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "faber", Name: "run-pending"}}); err != nil {
			t.Fatalf("Reconcile: %v", err)
		}
		var got faberv1alpha1.RemediationRun
		if err := cl.Get(ctx, types.NamespacedName{Namespace: "faber", Name: "run-pending"}, &got); err != nil {
			t.Fatalf("Get: %v", err)
		}
		if got.Status.Phase != faberv1alpha1.RunPhaseCancelled || got.Status.FinishedAt == nil {
			t.Fatalf("pending cancel status = %+v, want Cancelled with FinishedAt", got.Status)
		}
		stored, err := st.GetRun(ctx, runID)
		if err != nil {
			t.Fatalf("GetRun: %v", err)
		}
		if stored.Phase != string(faberv1alpha1.RunPhaseCancelled) || stored.FinishedAt == nil {
			t.Fatalf("store pending cancel = %+v, want Cancelled with FinishedAt", stored)
		}
		if gotMetric := testutil.ToFloat64(metrics.RunsTotal.WithLabelValues("ops-hygiene", "Cancelled", "0", "gui")); gotMetric != 1 {
			t.Fatalf("cancelled metric = %v, want 1", gotMetric)
		}
	})

	// Case 2: Cancel Settling run via annotation.
	t.Run("settling_annotation", func(t *testing.T) {
		st, err := store.OpenSQLite(ctx, store.SQLiteOptions{Path: filepath.Join(t.TempDir(), "settling.db")})
		if err != nil {
			t.Fatalf("OpenSQLite: %v", err)
		}
		defer func() {
			if err := st.Close(); err != nil {
				t.Errorf("close store: %v", err)
			}
		}()

		run := &faberv1alpha1.RemediationRun{
			ObjectMeta: metav1.ObjectMeta{
				Name:              "run-settling",
				Namespace:         "faber",
				CreationTimestamp: metav1.NewTime(now),
				Annotations: map[string]string{
					faberv1alpha1.AnnotationRunID: "cancel-settling-id",
				},
			},
			Spec: faberv1alpha1.RemediationRunSpec{
				PolicyRef:     faberv1alpha1.LocalObjectRef{Name: "ops-hygiene"},
				TriggerSource: "webhook",
			},
		}
		cl := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&faberv1alpha1.RemediationRun{}).WithObjects(llmSecret, repo, policy, run).Build()
		rec := &RemediationRunReconciler{
			Client:         cl,
			Scheme:         scheme,
			Store:          st,
			CancelRegistry: NewCancelRegistry(),
			Now:            func() time.Time { return now },
		}

		res, err := rec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "faber", Name: "run-settling"}})
		if err != nil || res.RequeueAfter == 0 {
			t.Fatalf("first reconcile should enter Settling: res=%+v err=%v", res, err)
		}

		var settling faberv1alpha1.RemediationRun
		if err := cl.Get(ctx, types.NamespacedName{Namespace: "faber", Name: "run-settling"}, &settling); err != nil {
			t.Fatalf("Get settling: %v", err)
		}
		if settling.Status.Phase != faberv1alpha1.RunPhaseSettling {
			t.Fatalf("phase = %q, want Settling", settling.Status.Phase)
		}
		settling.Annotations[faberv1alpha1.AnnotationCancelRequested] = "true"
		if err := cl.Update(ctx, &settling); err != nil {
			t.Fatalf("Update cancel annotation: %v", err)
		}

		if _, err := rec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "faber", Name: "run-settling"}}); err != nil {
			t.Fatalf("second Reconcile: %v", err)
		}
		if err := cl.Get(ctx, types.NamespacedName{Namespace: "faber", Name: "run-settling"}, &settling); err != nil {
			t.Fatalf("Get cancelled settling: %v", err)
		}
		if settling.Status.Phase != faberv1alpha1.RunPhaseCancelled {
			t.Fatalf("phase after cancel = %q, want Cancelled", settling.Status.Phase)
		}
	})

	// Case 3: Cancel mid-Running with active sandbox; verify sandbox teardown,
	// CR status, SQLite row, SSE event and Prometheus metrics.
	t.Run("mid_running_sandbox_teardown", func(t *testing.T) {
		st, err := store.OpenSQLite(ctx, store.SQLiteOptions{Path: filepath.Join(t.TempDir(), "running.db")})
		if err != nil {
			t.Fatalf("OpenSQLite: %v", err)
		}
		defer func() {
			if err := st.Close(); err != nil {
				t.Errorf("close store: %v", err)
			}
		}()

		runID := "cancel-running-id"
		if err := st.CreateRun(ctx, &store.Run{
			ID:            runID,
			Namespace:     "faber",
			Name:          "run-active",
			PolicyName:    "ops-hygiene",
			RepoName:      "home-ops",
			TriggerSource: "gui",
			Phase:         string(faberv1alpha1.RunPhasePending),
			StartedAt:     now,
		}); err != nil {
			t.Fatalf("CreateRun: %v", err)
		}

		run := &faberv1alpha1.RemediationRun{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "run-active",
				Namespace: "faber",
				Annotations: map[string]string{
					faberv1alpha1.AnnotationRunID: runID,
				},
			},
			Spec: faberv1alpha1.RemediationRunSpec{
				PolicyRef:     faberv1alpha1.LocalObjectRef{Name: "ops-hygiene"},
				TriggerSource: "gui",
			},
		}

		cl := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&faberv1alpha1.RemediationRun{}).WithObjects(llmSecret, repo, policy, run).Build()
		reg := NewCancelRegistry()
		metrics := observability.NewMetrics()
		blockLLM := &blockingLLMClient{started: make(chan struct{})}
		sbSession := &trackingSandboxSession{claimName: "sandbox-claim-cancel"}

		evCh, unsub := st.Subscribe(ctx, store.EventFilter{RunID: runID})
		defer unsub()

		rec := &RemediationRunReconciler{
			Client:          cl,
			Scheme:          scheme,
			Store:           st,
			Metrics:         metrics,
			CancelRegistry:  reg,
			SandboxProvider: &trackingSandboxProvider{session: sbSession},
			LLMClientFactory: func(_ llm.ClientConfig) (llm.Client, error) {
				return blockLLM, nil
			},
			Now: func() time.Time { return now },
		}

		errCh := make(chan error, 1)
		go func() {
			_, rErr := rec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "faber", Name: "run-active"}})
			errCh <- rErr
		}()

		select {
		case <-blockLLM.started:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for LLM call to start")
		}

		if active := reg.Cancel(runID); !active {
			t.Fatal("expected CancelRegistry.Cancel to cancel active run")
		}

		select {
		case rErr := <-errCh:
			if rErr != nil {
				t.Fatalf("Reconcile returned error after cancel: %v", rErr)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for cancelled Reconcile to return")
		}

		if !sbSession.closed.Load() {
			t.Fatal("expected active sandbox session to be closed cleanly on cancellation")
		}

		var gotCR faberv1alpha1.RemediationRun
		if err := cl.Get(ctx, types.NamespacedName{Namespace: "faber", Name: "run-active"}, &gotCR); err != nil {
			t.Fatalf("Get CR: %v", err)
		}
		if gotCR.Status.Phase != faberv1alpha1.RunPhaseCancelled || gotCR.Status.FinishedAt == nil {
			t.Fatalf("CR status after mid-run cancel = %+v, want Cancelled", gotCR.Status)
		}

		stored, err := st.GetRun(ctx, runID)
		if err != nil {
			t.Fatalf("GetRun: %v", err)
		}
		if stored.Phase != string(faberv1alpha1.RunPhaseCancelled) || stored.FinishedAt == nil {
			t.Fatalf("store row after mid-run cancel = %+v, want Cancelled", stored)
		}

		// Verify run.cancelled SSE event arrived.
		sawCancelEvent := false
		deadline := time.After(2 * time.Second)
		for !sawCancelEvent {
			select {
			case ev := <-evCh:
				if ev.Type == "run.cancelled" {
					sawCancelEvent = true
				}
			case <-deadline:
				t.Fatal("timed out waiting for run.cancelled SSE event")
			}
		}

		if gotMetric := testutil.ToFloat64(metrics.RunsTotal.WithLabelValues("ops-hygiene", "Cancelled", "1", "gui")); gotMetric != 1 {
			t.Fatalf("cancelled tier 1 metric = %v, want 1", gotMetric)
		}
	})
}
