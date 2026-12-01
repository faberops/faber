package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"

	dto "github.com/prometheus/client_model/go"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	faberv1alpha1 "github.com/faberops/faber/api/v1alpha1"
	"github.com/faberops/faber/internal/engine/llm"
	"github.com/faberops/faber/internal/engine/sandbox"
	"github.com/faberops/faber/internal/observability"
	"github.com/faberops/faber/internal/store"
)

type scriptedErrOrRespLLM struct {
	calls int
	steps []struct {
		resp *llm.Response
		err  error
	}
}

func (s *scriptedErrOrRespLLM) Generate(_ context.Context, _ llm.Request) (*llm.Response, error) {
	idx := s.calls
	s.calls++
	if idx >= len(s.steps) {
		idx = len(s.steps) - 1
	}
	return s.steps[idx].resp, s.steps[idx].err
}

func TestExtractDiffAndVerifierObservabilityStepsAndMetrics(t *testing.T) {
	cases := []struct {
		name             string
		verifierResp     *llm.Response
		verifierErr      error
		wantVerdict      string
		wantPhase        faberv1alpha1.RunPhase
		wantReasonSubstr string
	}{
		{
			name: "approved",
			verifierResp: &llm.Response{
				Model:   "deepseek-v4-pro",
				Content: `{"approved":true,"summary":"Minimal verified change.","issues":[]}`,
				Usage:   llm.Usage{InputTokens: 200, OutputTokens: 30, CostUSD: 0.0015},
			},
			wantVerdict:      observability.VerifierVerdictApproved,
			wantPhase:        faberv1alpha1.RunPhaseSucceeded,
			wantReasonSubstr: "Minimal verified change.",
		},
		{
			name: "rejected",
			verifierResp: &llm.Response{
				Model:   "deepseek-v4-pro",
				Content: `{"approved":false,"summary":"Touches protected rule.","issues":["protected rule"]}`,
				Usage:   llm.Usage{InputTokens: 200, OutputTokens: 30, CostUSD: 0.0015},
			},
			wantVerdict:      observability.VerifierVerdictRejected,
			wantPhase:        faberv1alpha1.RunPhaseFailed,
			wantReasonSubstr: "Touches protected rule.",
		},
		{
			name:             "error",
			verifierErr:      errors.New("litellm verifier 502"),
			wantVerdict:      observability.VerifierVerdictError,
			wantPhase:        faberv1alpha1.RunPhaseFailed,
			wantReasonSubstr: "litellm verifier 502",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			scheme := newControllerScheme(t)
			st, err := store.OpenSQLite(ctx, store.SQLiteOptions{Path: filepath.Join(t.TempDir(), "polish.db")})
			if err != nil {
				t.Fatalf("OpenSQLite: %v", err)
			}
			t.Cleanup(func() {
				if closeErr := st.Close(); closeErr != nil {
					t.Errorf("close store: %v", closeErr)
				}
			})

			llmSecret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "faber-llm", Namespace: "faber"},
				Data:       map[string][]byte{"apiKey": []byte("sk-key")},
			}
			repo := &faberv1alpha1.GitOpsRepository{
				ObjectMeta: metav1.ObjectMeta{Name: "home-ops", Namespace: "faber"},
				Spec:       faberv1alpha1.GitOpsRepositorySpec{GitHub: &faberv1alpha1.GitHubConfig{Owner: "janpuc", Repo: "home-ops"}},
			}
			pol := &faberv1alpha1.MaintenancePolicy{
				ObjectMeta: metav1.ObjectMeta{Name: "ops-hygiene", Namespace: "faber"},
				Spec: faberv1alpha1.MaintenancePolicySpec{
					RepositoryRef: faberv1alpha1.LocalObjectRef{Name: "home-ops"},
					Model: faberv1alpha1.ModelConfig{
						EndpointRef: &faberv1alpha1.ModelEndpointConfig{
							BaseURL:         "http://litellm.local",
							Protocol:        faberv1alpha1.ModelProtocolOpenAI,
							APIKeySecretRef: faberv1alpha1.SecretKeyRef{Name: "faber-llm", Key: "apiKey"},
						},
						Primary:  "deepseek-v4.1-flash",
						Verifier: "deepseek-v4-pro",
					},
					SystemPrompt: "Clean expired silences.",
					Tools: faberv1alpha1.ToolsConfig{
						Sandbox: &faberv1alpha1.SandboxToolConfig{Enabled: true},
					},
					DiffPolicy: &faberv1alpha1.DiffPolicyConfig{
						AllowPaths: []string{"kubernetes/apps/**"},
					},
					Routes: []faberv1alpha1.RouteRule{
						{
							Name:   "open-pr",
							When:   `output.action == "open_pr"`,
							Action: faberv1alpha1.RouteActionOpenPR,
						},
					},
				},
			}
			run := &faberv1alpha1.RemediationRun{
				ObjectMeta: metav1.ObjectMeta{Name: "run-polish", Namespace: "faber"},
				Spec: faberv1alpha1.RemediationRunSpec{
					PolicyRef:     faberv1alpha1.LocalObjectRef{Name: "ops-hygiene"},
					TriggerSource: "manual",
					DedupeKey:     "observability/silences",
				},
			}

			k8sClient := fake.NewClientBuilder().
				WithScheme(scheme).
				WithStatusSubresource(&faberv1alpha1.RemediationRun{}).
				WithObjects(llmSecret, repo, pol, run).
				Build()

			seqLLM := &scriptedErrOrRespLLM{
				steps: []struct {
					resp *llm.Response
					err  error
				}{
					{
						resp: &llm.Response{
							Model:   "deepseek-v4.1-flash",
							Content: `{"action":"open_pr","summary":"Cleaned expired silence."}`,
							Usage:   llm.Usage{InputTokens: 150, OutputTokens: 30, CostUSD: 0.0005},
						},
					},
					{
						resp: tc.verifierResp,
						err:  tc.verifierErr,
					},
				},
			}

			var logBuf bytes.Buffer
			logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelInfo}))
			metrics := observability.NewMetrics()
			rec := &RemediationRunReconciler{
				Client:  k8sClient,
				Scheme:  scheme,
				Store:   st,
				Metrics: metrics,
				Logger:  logger,
				SandboxProvider: &fakeTier1Provider{
					sess: &fakeTier1Session{
						diff: &sandbox.DiffResult{
							Additions: []sandbox.FileChange{
								{Path: "kubernetes/apps/observability/silences.yaml", Content: []byte("silences: []\n")},
							},
							UnifiedDiff:  "--- a/kubernetes/apps/observability/silences.yaml\n+++ b/kubernetes/apps/observability/silences.yaml\n-old\n+new\n",
							ChangedFiles: 1,
							ChangedLines: 2,
						},
						val: &sandbox.ValidationResult{
							Passed:   true,
							Commands: []sandbox.ValidationCommandResult{{Command: "kubeconform", ExitCode: 0}},
							Log:      "kubeconform: ok",
						},
					},
				},
				RouteExecutor: &RouteExecutor{
					K8sClient: k8sClient,
					Store:     st,
					Metrics:   metrics,
					PRSink:    &capturePRSink{},
				},
				LLMClientFactory: func(_ llm.ClientConfig) (llm.Client, error) {
					return seqLLM, nil
				},
			}

			if _, err := rec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "faber", Name: "run-polish"}}); err != nil {
				t.Fatalf("Reconcile: %v", err)
			}

			var got faberv1alpha1.RemediationRun
			if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: "faber", Name: "run-polish"}, &got); err != nil {
				t.Fatalf("Get run: %v", err)
			}
			if got.Status.Phase != tc.wantPhase {
				t.Fatalf("phase = %q (err=%q), want %q", got.Status.Phase, got.Status.Error, tc.wantPhase)
			}

			steps, err := st.ListSteps(ctx, got.Status.TranscriptRef)
			if err != nil {
				t.Fatalf("ListSteps: %v", err)
			}

			var extractStep, verifierStep *store.RunStep
			for i := range steps {
				switch steps[i].Kind {
				case store.StepKindExtractDiff:
					extractStep = &steps[i]
				case store.StepKindVerifier:
					verifierStep = &steps[i]
				}
			}
			if extractStep == nil {
				t.Fatalf("missing StepKindExtractDiff in run_steps: %+v", steps)
			}
			var extractPayload map[string]any
			if err := json.Unmarshal([]byte(extractStep.PayloadJSON), &extractPayload); err != nil {
				t.Fatalf("unmarshal extract_diff payload: %v", err)
			}
			if extractPayload["filesChanged"] != float64(1) || extractPayload["linesChanged"] != float64(2) {
				t.Fatalf("unexpected extract_diff payload: %+v", extractPayload)
			}

			if verifierStep == nil {
				t.Fatalf("missing StepKindVerifier in run_steps: %+v", steps)
			}
			var verifierPayload map[string]any
			if err := json.Unmarshal([]byte(verifierStep.PayloadJSON), &verifierPayload); err != nil {
				t.Fatalf("unmarshal verifier payload: %v", err)
			}
			if verifierPayload["verdict"] != tc.wantVerdict {
				t.Fatalf("verifier step verdict = %v, want %q (payload=%+v)", verifierPayload["verdict"], tc.wantVerdict, verifierPayload)
			}
			if verifierPayload["model"] != "deepseek-v4-pro" {
				t.Fatalf("verifier step model = %v, want deepseek-v4-pro", verifierPayload["model"])
			}
			reason, ok := verifierPayload["reason"].(string)
			if !ok || !strings.Contains(reason, tc.wantReasonSubstr) {
				t.Fatalf("verifier step reason = %q (ok=%v), want substring %q", reason, ok, tc.wantReasonSubstr)
			}
			if _, ok := verifierPayload["costUsd"]; !ok {
				t.Fatalf("verifier step payload missing costUsd: %+v", verifierPayload)
			}

			// Verify Prometheus metrics.
			mfs, err := metrics.Registry().Gather()
			if err != nil {
				t.Fatalf("Gather metrics: %v", err)
			}
			if count := readHistogramSampleCount(mfs, "faber_extract_diff_duration_seconds", map[string]string{"policy": "ops-hygiene"}); count != 1 {
				t.Fatalf("faber_extract_diff_duration_seconds sample count = %d, want 1", count)
			}
			if v := readPolishCounterValue(mfs, "faber_verifier_verdicts_total", map[string]string{
				"policy":  "ops-hygiene",
				"verdict": tc.wantVerdict,
			}); v != 1 {
				t.Fatalf("faber_verifier_verdicts_total{verdict=%q} = %v, want 1", tc.wantVerdict, v)
			}

			// Verify INFO logs include both extracted sandbox diff and verifier completed.
			logs := logBuf.String()
			if !strings.Contains(logs, `"msg":"extracted sandbox diff"`) || !strings.Contains(logs, `"filesChanged":1`) {
				t.Fatalf("expected extracted sandbox diff INFO log, got:\n%s", logs)
			}
			if !strings.Contains(logs, `"msg":"verifier completed"`) || !strings.Contains(logs, `"verdict":"`+tc.wantVerdict+`"`) {
				t.Fatalf("expected verifier completed INFO log with verdict=%q, got:\n%s", tc.wantVerdict, logs)
			}
		})
	}
}

func readPolishCounterValue(mfs []*dto.MetricFamily, name string, labels map[string]string) float64 {
	for _, mf := range mfs {
		if mf.GetName() != name {
			continue
		}
		for _, m := range mf.GetMetric() {
			if labelsMatch(m.GetLabel(), labels) {
				return m.GetCounter().GetValue()
			}
		}
	}
	return 0
}

func readHistogramSampleCount(mfs []*dto.MetricFamily, name string, labels map[string]string) uint64 {
	for _, mf := range mfs {
		if mf.GetName() != name {
			continue
		}
		for _, m := range mf.GetMetric() {
			if labelsMatch(m.GetLabel(), labels) {
				return m.GetHistogram().GetSampleCount()
			}
		}
	}
	return 0
}

func labelsMatch(pairs []*dto.LabelPair, want map[string]string) bool {
	for k, v := range want {
		matched := false
		for _, lp := range pairs {
			if lp.GetName() == k && lp.GetValue() == v {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	return true
}

type statusErrorClient struct {
	client.Client
	statusErr error
}

func (c *statusErrorClient) Status() client.SubResourceWriter {
	return &statusErrorWriter{
		SubResourceWriter: c.Client.Status(),
		err:               c.statusErr,
	}
}

type statusErrorWriter struct {
	client.SubResourceWriter
	err error
}

func (w *statusErrorWriter) Update(_ context.Context, _ client.Object, _ ...client.SubResourceUpdateOption) error {
	return w.err
}

func TestStatusUpdateConflictRequeuesQuietly(t *testing.T) {
	ctx := context.Background()
	scheme := newControllerScheme(t)

	conflictErr := apierrors.NewConflict(
		schema.GroupResource{Group: "faberops.dev", Resource: "gitopsrepositories"},
		"home-ops",
		errors.New("the object has been modified"),
	)
	internalErr := apierrors.NewInternalError(errors.New("apiserver unavailable"))

	repo := &faberv1alpha1.GitOpsRepository{
		ObjectMeta: metav1.ObjectMeta{Name: "home-ops", Namespace: "faber"},
		Spec: faberv1alpha1.GitOpsRepositorySpec{
			GitHub: &faberv1alpha1.GitHubConfig{
				Owner: "janpuc",
				Repo:  "home-ops",
			},
		},
	}

	baseClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(
			&faberv1alpha1.GitOpsRepository{},
			&faberv1alpha1.MaintenancePolicy{},
			&faberv1alpha1.ModelProfile{},
			&faberv1alpha1.ToolProfile{},
			&faberv1alpha1.RemediationRun{},
		).
		WithObjects(repo).
		Build()

	t.Run("GitOpsRepository 409 conflict requeues with nil error", func(t *testing.T) {
		rec := &GitOpsRepositoryReconciler{
			Client: &statusErrorClient{Client: baseClient, statusErr: conflictErr},
			Scheme: scheme,
			Logger: slog.Default(),
		}
		res, err := rec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "faber", Name: "home-ops"}})
		if err != nil {
			t.Fatalf("expected nil error on 409 Conflict, got: %v", err)
		}
		//nolint:staticcheck // verifying controller-runtime Requeue: true contract
		if !res.Requeue {
			t.Fatalf("expected Requeue: true on 409 Conflict, got %+v", res)
		}
	})

	t.Run("GitOpsRepository non-conflict error propagates", func(t *testing.T) {
		rec := &GitOpsRepositoryReconciler{
			Client: &statusErrorClient{Client: baseClient, statusErr: internalErr},
			Scheme: scheme,
			Logger: slog.Default(),
		}
		_, err := rec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "faber", Name: "home-ops"}})
		if err == nil || !apierrors.IsInternalError(err) {
			t.Fatalf("expected propagated internal error, got: %v", err)
		}
	})

	t.Run("MaintenancePolicy, profiles, and RemediationRun 409 conflicts requeue with nil error", func(t *testing.T) {
		pol := &faberv1alpha1.MaintenancePolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "ops-hygiene", Namespace: "faber"},
			Spec: faberv1alpha1.MaintenancePolicySpec{
				RepositoryRef: faberv1alpha1.LocalObjectRef{Name: "home-ops"},
				SystemPrompt:  "Check cluster.",
			},
		}
		mp := &faberv1alpha1.ModelProfile{
			ObjectMeta: metav1.ObjectMeta{Name: "default-flash", Namespace: "faber"},
			Spec: faberv1alpha1.ModelProfileSpec{
				Endpoint: faberv1alpha1.ModelEndpointConfig{
					BaseURL:         "http://litellm.local",
					Protocol:        faberv1alpha1.ModelProtocolOpenAI,
					APIKeySecretRef: faberv1alpha1.SecretKeyRef{Name: "missing", Key: "apiKey"},
				},
				Primary: "deepseek",
			},
		}
		tp := &faberv1alpha1.ToolProfile{
			ObjectMeta: metav1.ObjectMeta{Name: "obs-readonly", Namespace: "faber"},
			Spec:       faberv1alpha1.ToolProfileSpec{},
		}
		run := &faberv1alpha1.RemediationRun{
			ObjectMeta: metav1.ObjectMeta{Name: "run-conflict", Namespace: "faber"},
			Spec: faberv1alpha1.RemediationRunSpec{
				PolicyRef:     faberv1alpha1.LocalObjectRef{Name: "missing-policy"},
				TriggerSource: "manual",
			},
		}

		cl := fake.NewClientBuilder().
			WithScheme(scheme).
			WithStatusSubresource(
				&faberv1alpha1.GitOpsRepository{},
				&faberv1alpha1.MaintenancePolicy{},
				&faberv1alpha1.ModelProfile{},
				&faberv1alpha1.ToolProfile{},
				&faberv1alpha1.RemediationRun{},
			).
			WithObjects(repo, pol, mp, tp, run).
			Build()
		conflictClient := &statusErrorClient{Client: cl, statusErr: conflictErr}

		polRec := &MaintenancePolicyReconciler{Client: conflictClient, Scheme: scheme, Logger: slog.Default()}
		res, err := polRec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "faber", Name: "ops-hygiene"}})
		//nolint:staticcheck // verifying controller-runtime Requeue: true contract
		if err != nil || !res.Requeue {
			t.Fatalf("MaintenancePolicy conflict = (%+v, %v), want Requeue=true nil", res, err)
		}

		mpRec := &ModelProfileReconciler{Client: conflictClient, Scheme: scheme, Logger: slog.Default()}
		res, err = mpRec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "faber", Name: "default-flash"}})
		//nolint:staticcheck // verifying controller-runtime Requeue: true contract
		if err != nil || !res.Requeue {
			t.Fatalf("ModelProfile conflict = (%+v, %v), want Requeue=true nil", res, err)
		}

		tpRec := &ToolProfileReconciler{Client: conflictClient, Scheme: scheme, Logger: slog.Default()}
		res, err = tpRec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "faber", Name: "obs-readonly"}})
		//nolint:staticcheck // verifying controller-runtime Requeue: true contract
		if err != nil || !res.Requeue {
			t.Fatalf("ToolProfile conflict = (%+v, %v), want Requeue=true nil", res, err)
		}

		runRec := &RemediationRunReconciler{Client: conflictClient, Scheme: scheme, Logger: slog.Default()}
		res, err = runRec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "faber", Name: "run-conflict"}})
		//nolint:staticcheck // verifying controller-runtime Requeue: true contract
		if err != nil || !res.Requeue {
			t.Fatalf("RemediationRun conflict = (%+v, %v), want Requeue=true nil", res, err)
		}
	})
}
