package controller

import (
	"context"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	dynfake "k8s.io/client-go/dynamic/fake"
	ctrl "sigs.k8s.io/controller-runtime"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
)

func TestPostSettleLiveObjectRecheck(t *testing.T) {
	sc := newTestScheme(t)
	ns := "ops"
	st := newTestStore(t)
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

	pb := &faberv1beta1.Playbook{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "watch-pod"},
		Spec: faberv1beta1.PlaybookSpec{
			Prompt: "Diagnose failing pod.",
			Limits: &faberv1beta1.RunLimits{
				SettleWindow: &metav1.Duration{Duration: 30 * time.Second},
			},
			Triggers: []faberv1beta1.PlaybookTrigger{
				{
					Name: "pod-crash",
					Kubernetes: &faberv1beta1.KubernetesTrigger{
						APIVersion: "v1",
						Kind:       "Pod",
						Match:      `event.status.phase == "Failed"`,
					},
				},
			},
		},
	}
	auto := &faberv1beta1.Automation{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "auto-pod"},
		Spec:       faberv1beta1.AutomationSpec{PlaybookRef: &faberv1beta1.LocalObjectRef{Name: pb.Name}},
	}

	makeWatchRun := func(name string) *faberv1beta1.AutomationRun {
		return &faberv1beta1.AutomationRun{
			ObjectMeta: metav1.ObjectMeta{
				Namespace:         ns,
				Name:              name,
				UID:               types.UID("uid-" + name),
				CreationTimestamp: metav1.NewTime(now.Add(-time.Minute)), // past settleWindow
				Annotations: map[string]string{
					faberv1beta1.AnnotationSourceAPIVersion: "v1",
					faberv1beta1.AnnotationSourceKind:       "Pod",
					faberv1beta1.AnnotationSourceNamespace:  ns,
					faberv1beta1.AnnotationSourceName:       "my-pod",
					faberv1beta1.AnnotationTriggerName:      "pod-crash",
				},
			},
			Spec: faberv1beta1.AutomationRunSpec{
				AutomationRef: faberv1beta1.LocalObjectRef{Name: auto.Name},
				TriggerSource: "kubernetes",
			},
		}
	}

	t.Run("skips with ConditionCleared when pod recovered", func(t *testing.T) {
		dynScheme := runtime.NewScheme()
		healthyPod := &unstructured.Unstructured{
			Object: map[string]any{
				"apiVersion": "v1",
				"kind":       "Pod",
				"metadata":   map[string]any{"namespace": ns, "name": "my-pod"},
				"status":     map[string]any{"phase": "Running"},
			},
		}
		dynClient := dynfake.NewSimpleDynamicClientWithCustomListKinds(dynScheme, map[schema.GroupVersionResource]string{
			{Group: "", Version: "v1", Resource: "pods"}: "PodList",
		}, healthyPod)

		run := makeWatchRun("run-cleared")
		llmClient := &scriptLLMClient{}
		cl := newFakeClient(t, sc, makeLLMKeySecret(ns, "llm-secret"), makeDefaultLLMConnector(ns), pb, auto, run)
		rec := &AutomationRunReconciler{
			Client:           cl,
			Scheme:           sc,
			DynamicClient:    dynClient,
			Store:            st,
			LLMClientFactory: staticLLMFactory(llmClient),
			Now:              fixedClock(now),
		}
		if _, err := rec.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: run.Name}}); err != nil {
			t.Fatalf("reconcile: %v", err)
		}
		if llmClient.CallCount() != 0 {
			t.Fatalf("expected 0 LLM calls when condition cleared, got %d", llmClient.CallCount())
		}
		var got faberv1beta1.AutomationRun
		if err := cl.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: run.Name}, &got); err != nil {
			t.Fatalf("get run: %v", err)
		}
		cond := meta.FindStatusCondition(got.Status.Conditions, conditionTypeReady)
		if got.Status.Phase != faberv1beta1.RunPhaseSkipped || cond == nil || cond.Reason != reasonConditionCleared {
			t.Fatalf("expected Skipped/ConditionCleared, got phase=%s cond=%+v", got.Status.Phase, cond)
		}
	})

	t.Run("proceeds when pod still failing", func(t *testing.T) {
		dynScheme := runtime.NewScheme()
		failingPod := &unstructured.Unstructured{
			Object: map[string]any{
				"apiVersion": "v1",
				"kind":       "Pod",
				"metadata":   map[string]any{"namespace": ns, "name": "my-pod"},
				"status":     map[string]any{"phase": "Failed"},
			},
		}
		dynClient := dynfake.NewSimpleDynamicClientWithCustomListKinds(dynScheme, map[schema.GroupVersionResource]string{
			{Group: "", Version: "v1", Resource: "pods"}: "PodList",
		}, failingPod)

		run := makeWatchRun("run-still-failing")
		llmClient := &scriptLLMClient{}
		cl := newFakeClient(t, sc, makeLLMKeySecret(ns, "llm-secret"), makeDefaultLLMConnector(ns), pb, auto, run)
		rec := &AutomationRunReconciler{
			Client:           cl,
			Scheme:           sc,
			DynamicClient:    dynClient,
			Store:            st,
			LLMClientFactory: staticLLMFactory(llmClient),
			Now:              fixedClock(now),
		}
		if _, err := rec.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: run.Name}}); err != nil {
			t.Fatalf("reconcile: %v", err)
		}
		if llmClient.CallCount() != 1 {
			t.Fatalf("expected 1 LLM call when condition still matches, got %d", llmClient.CallCount())
		}
	})
}
