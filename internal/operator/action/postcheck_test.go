package action

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
)

func TestPostCheckRecoverySuccessAcrossProbes(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	// 1. Kubernetes probe transitions from 0 readyReplicas -> 2 readyReplicas on poll.
	dep := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "api",
			Namespace: "apps",
			Labels:    map[string]string{"app": "api"},
		},
		Status: appsv1.DeploymentStatus{ReadyReplicas: 0},
	}
	cs := fake.NewClientset(dep)
	runner, err := NewPostCheckRunner(PostCheckRunnerConfig{
		Clientset:                      cs,
		AllowPrivateNetworksForTesting: true,
		PollInterval:                   10 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewPostCheckRunner: %v", err)
	}

	go func() {
		time.Sleep(30 * time.Millisecond)
		updated := dep.DeepCopy()
		updated.Status.ReadyReplicas = 2
		if _, updateErr := cs.AppsV1().Deployments("apps").UpdateStatus(context.Background(), updated, metav1.UpdateOptions{}); updateErr != nil {
			t.Errorf("UpdateStatus: %v", updateErr)
		}
	}()

	var rollbackCalled atomic.Bool
	outcome, err := runner.Run(ctx, &PostCheckConfig{
		Enabled: true,
		Delay:   5 * time.Millisecond,
		Timeout: 500 * time.Millisecond,
		Kubernetes: &faberv1beta1.K8sPreCheck{
			APIVersion:    "apps/v1",
			Kind:          "Deployment",
			Namespace:     "apps",
			LabelSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "api"}},
			PassWhen:      `count == 1 && items.all(d, d.status.readyReplicas >= 2)`,
		},
		OnFailure: faberv1beta1.PostCheckFailureRollbackAndDemote,
	}, PostCheckRunOptions{
		Rollback: func(context.Context) error {
			rollbackCalled.Store(true)
			return nil
		},
	})
	if err != nil {
		t.Fatalf("PostCheckRunner.Run(k8s): %v", err)
	}
	if !outcome.Passed || outcome.Status != PostCheckStatusPassed || outcome.RolledBack || outcome.DemotedToHITL || rollbackCalled.Load() {
		t.Fatalf("unexpected k8s recovery outcome: %+v", outcome)
	}
	ver := outcome.ToVerificationStatus()
	if ver == nil || ver.State != faberv1beta1.VerificationStateVerified {
		t.Fatalf("expected VerificationStateVerified, got %+v", ver)
	}

	// 2. HTTP + Prometheus probes pass together.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/healthz":
			if encErr := json.NewEncoder(w).Encode(map[string]any{"healthy": true}); encErr != nil {
				t.Errorf("encode healthz: %v", encErr)
			}
		case "/api/v1/query":
			if encErr := json.NewEncoder(w).Encode(map[string]any{
				"status": "success",
				"data": map[string]any{
					"resultType": "vector",
					"result": []map[string]any{
						{
							"metric": map[string]string{"service": "api"},
							"value":  []any{1700000000.0, "0.002"},
						},
					},
				},
			}); encErr != nil {
				t.Errorf("encode query: %v", encErr)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	outcome, err = runner.Run(ctx, &PostCheckConfig{
		Enabled: true,
		Timeout: 200 * time.Millisecond,
		HTTP: &PostCheckHTTPProbe{
			URL:      srv.URL + "/healthz",
			PassWhen: `status == 200 && json.healthy == true`,
		},
		Prometheus: &PostCheckPrometheusProbe{
			URL:      srv.URL,
			Query:    `rate(http_5xx_total[1m])`,
			PassWhen: `count == 1 && value < 0.05`,
		},
	}, PostCheckRunOptions{})
	if err != nil {
		t.Fatalf("PostCheckRunner.Run(http+prom): %v", err)
	}
	if !outcome.Passed || outcome.Status != PostCheckStatusPassed {
		t.Fatalf("expected HTTP+Prometheus pass, got %+v", outcome)
	}
}

func TestPostCheckRegressionTriggersRollbackAndDemotion(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if encErr := json.NewEncoder(w).Encode(map[string]any{
			"status": "success",
			"data": map[string]any{
				"resultType": "vector",
				"result": []map[string]any{
					{
						"metric": map[string]string{"service": "api"},
						"value":  []any{1700000000.0, "0.42"},
					},
				},
			},
		}); encErr != nil {
			t.Errorf("encode regression query: %v", encErr)
		}
	}))
	defer srv.Close()

	runner, err := NewPostCheckRunner(PostCheckRunnerConfig{
		AllowPrivateNetworksForTesting: true,
		PollInterval:                   10 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewPostCheckRunner: %v", err)
	}

	// 1. onFailure=rollback_and_demote -> invokes Rollback AND sets DemotedToHITL=true.
	var (
		rollbackCalls atomic.Int32
		demoteCalls   atomic.Int32
	)
	outcome, err := runner.Run(ctx, &PostCheckConfig{
		Enabled: true,
		Timeout: 40 * time.Millisecond,
		Prometheus: &PostCheckPrometheusProbe{
			URL:      srv.URL,
			Query:    `rate(http_5xx_total[1m])`,
			PassWhen: `value < 0.05`,
		},
		OnFailure: faberv1beta1.PostCheckFailureRollbackAndDemote,
	}, PostCheckRunOptions{
		Rollback: func(context.Context) error {
			rollbackCalls.Add(1)
			return nil
		},
		OnDemote: func(_ context.Context, o *PostCheckOutcome) error {
			if !o.DemotedToHITL || !o.RolledBack {
				t.Errorf("OnDemote received unexpected outcome: %+v", o)
			}
			demoteCalls.Add(1)
			return nil
		},
	})
	if err != nil {
		t.Fatalf("PostCheckRunner.Run(rollback_and_demote): %v", err)
	}
	if outcome.Passed || !outcome.RolledBack || !outcome.DemotedToHITL || rollbackCalls.Load() != 1 || demoteCalls.Load() != 1 {
		t.Fatalf("expected RolledBack=true DemotedToHITL=true, got %+v (rb=%d demote=%d)", outcome, rollbackCalls.Load(), demoteCalls.Load())
	}
	ver := outcome.ToVerificationStatus()
	if ver == nil || ver.State != faberv1beta1.VerificationStateReverted {
		t.Fatalf("expected VerificationStateReverted, got %+v", ver)
	}

	// 2. onFailure=alert -> no rollback, no demotion.
	alertOutcome, err := runner.Run(ctx, &PostCheckConfig{
		Enabled: true,
		Timeout: 30 * time.Millisecond,
		Prometheus: &PostCheckPrometheusProbe{
			URL:      srv.URL,
			Query:    `rate(http_5xx_total[1m])`,
			PassWhen: `value < 0.05`,
		},
		OnFailure: faberv1beta1.PostCheckFailureAlert,
	}, PostCheckRunOptions{
		Rollback: func(context.Context) error {
			t.Errorf("rollback must not run under onFailure=alert")
			return nil
		},
	})
	if err != nil {
		t.Fatalf("PostCheckRunner.Run(alert): %v", err)
	}
	if alertOutcome.Passed || alertOutcome.RolledBack || alertOutcome.DemotedToHITL {
		t.Fatalf("expected alert outcome with no rollback/demotion, got %+v", alertOutcome)
	}
	if alertVer := alertOutcome.ToVerificationStatus(); alertVer == nil || alertVer.State != faberv1beta1.VerificationStateFailed {
		t.Fatalf("expected VerificationStateFailed, got %+v", alertVer)
	}

	// 3. Core v1 Secret probe is unconditionally denied.
	secretOutcome, err := runner.Run(ctx, &PostCheckConfig{
		Enabled: true,
		Timeout: 30 * time.Millisecond,
		Kubernetes: &faberv1beta1.K8sPreCheck{
			APIVersion: "v1",
			Kind:       "Secret",
			Namespace:  "apps",
			PassWhen:   `count == 0`,
		},
		OnFailure: faberv1beta1.PostCheckFailureAlert,
	}, PostCheckRunOptions{})
	if err != nil {
		t.Fatalf("PostCheckRunner.Run(secret): %v", err)
	}
	if secretOutcome.Passed || !strings.Contains(secretOutcome.Message, "Secret") {
		t.Fatalf("expected Secret denial in outcome, got %+v", secretOutcome)
	}
}
