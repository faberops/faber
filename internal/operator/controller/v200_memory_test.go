package controller

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/operator/memory"
	"github.com/faberops/faber/internal/store"
)

func TestMemoryToolRegistrationAndBronzeGoldCapture(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	st := newTestStore(t)
	now := time.Date(2026, 12, 1, 16, 0, 0, 0, time.UTC)

	scheme := runtime.NewScheme()
	if err := faberv1beta1.AddToScheme(scheme); err != nil {
		t.Fatalf("AddToScheme: %v", err)
	}
	auto := &faberv1beta1.Automation{
		ObjectMeta: metav1.ObjectMeta{Name: "oom-fixer", Namespace: "team-a"},
		Spec: faberv1beta1.AutomationSpec{
			PlaybookRef: &faberv1beta1.LocalObjectRef{Name: "oom-fixer"},
			Memory:      true,
		},
	}
	pb := &faberv1beta1.Playbook{
		ObjectMeta: metav1.ObjectMeta{Name: "oom-fixer", Namespace: "team-a"},
		Spec: faberv1beta1.PlaybookSpec{
			Prompt: "Fix OOMKill",
		},
	}
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(auto, pb).Build()

	recDisabled := &AutomationRunReconciler{
		Client:        k8sClient,
		Store:         st,
		MemoryEnabled: false,
		Now:           func() time.Time { return now },
	}
	toolsOff, err := recDisabled.buildTools(ctx, auto, pb, nil, nil)
	if err != nil {
		t.Fatalf("buildTools disabled: %v", err)
	}
	for _, tl := range toolsOff {
		if tl.Definition().Name == memory.ToolNameMemorySearch {
			t.Fatal("memory_search tool must not be registered when MemoryEnabled=false")
		}
	}

	recEnabled := &AutomationRunReconciler{
		Client:        k8sClient,
		Store:         st,
		MemoryEnabled: true,
		Now:           func() time.Time { return now },
	}
	toolsOn, err := recEnabled.buildTools(ctx, auto, pb, nil, nil)
	if err != nil {
		t.Fatalf("buildTools enabled: %v", err)
	}
	var searchToolIdx = -1
	for i, tl := range toolsOn {
		if tl.Definition().Name == memory.ToolNameMemorySearch {
			searchToolIdx = i
			break
		}
	}
	if searchToolIdx < 0 {
		t.Fatal("expected memory_search tool to be registered when MemoryEnabled=true and Automation.Spec.Memory=true")
	}

	// Capture model learnedFacts into Bronze quarantine.
	recEnabled.recordBronzeOutputMemory(ctx, auto, "run-bronze-1", []byte(`{
		"learnedFacts": ["sandbox flate build hangs offline due to ghcr lookup"],
		"deadEnds": ["avoid running helm repo update in zero-egress sandbox"]
	}`), nil)

	// Capture HITL rejection into Gold.
	recEnabled.recordHITLRejectionMemory(ctx, "team-a", "oom-fixer", "run-reject-1", "alice", "Never lower replicas below 2; ping alice@example.org", nil)

	entries, err := st.ListMemoryEntries(ctx, store.MemoryListFilter{TenantNamespace: "team-a"})
	if err != nil {
		t.Fatalf("ListMemoryEntries: %v", err)
	}
	var goldCount, bronzeCount int
	for _, e := range entries {
		switch e.Tier {
		case store.MemoryTierGold:
			goldCount++
			if strings.Contains(e.Content, "alice@example.org") {
				t.Fatalf("expected PII email redacted in HITL rejection Gold memory, got %q", e.Content)
			}
		case store.MemoryTierBronze:
			bronzeCount++
		}
	}
	if goldCount != 1 || bronzeCount != 2 {
		t.Fatalf("expected 1 gold and 2 bronze entries, got gold=%d bronze=%d (%+v)", goldCount, bronzeCount, entries)
	}

	// Execute registered memory_search tool to query quarantined Bronze explicitly.
	out, err := toolsOn[searchToolIdx].Execute(ctx, json.RawMessage(`{"query":"flate ghcr","include_bronze":true}`))
	if err != nil || out.IsError {
		t.Fatalf("memory_search tool failed: out=%+v err=%v", out, err)
	}
	if !strings.Contains(out.Content, "flate build hangs offline") {
		t.Fatalf("expected Bronze dead-end in memory_search tool output, got %s", out.Content)
	}
}

func TestMemoryPostMergeVerifierRecordsSilverAndGold(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	st := newTestStore(t)
	now := time.Date(2026, 12, 1, 17, 0, 0, 0, time.UTC)

	scheme := runtime.NewScheme()
	if err := faberv1beta1.AddToScheme(scheme); err != nil {
		t.Fatalf("AddToScheme: %v", err)
	}

	auto := &faberv1beta1.Automation{
		ObjectMeta: metav1.ObjectMeta{Name: "oom-fixer", Namespace: "team-a"},
		Spec: faberv1beta1.AutomationSpec{
			PlaybookRef: &faberv1beta1.LocalObjectRef{Name: "oom-fixer"},
			Memory:      true,
		},
	}
	pb := &faberv1beta1.Playbook{
		ObjectMeta: metav1.ObjectMeta{Name: "oom-fixer", Namespace: "team-a"},
		Spec: faberv1beta1.PlaybookSpec{
			Prompt: "Fix OOM",
			Actions: []faberv1beta1.PlaybookAction{
				{Name: "open-pr", Kind: faberv1beta1.ActionKindOpenPR, Ceiling: faberv1beta1.TrustLevelAITL},
			},
		},
	}

	started := metav1.NewTime(now.Add(-30 * time.Minute))
	autoRun := &faberv1beta1.AutomationRun{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "run-auto-verified",
			Namespace: "team-a",
			Annotations: map[string]string{
				AnnotationVerificationStartedAt: now.Add(-30 * time.Minute).Format(time.RFC3339),
			},
		},
		Spec: faberv1beta1.AutomationRunSpec{
			AutomationRef: faberv1beta1.LocalObjectRef{Name: "oom-fixer"},
			DedupeKey:     "payments/api",
		},
		Status: faberv1beta1.AutomationRunStatus{
			Phase:         faberv1beta1.RunPhaseSucceeded,
			TranscriptRef: "run-auto-verified",
			FinishedAt:    &started,
			PR:            &faberv1beta1.PullRequestStatus{Number: 12, State: faberv1beta1.PullRequestStateMerged, CommitSHA: "abc123"},
		},
	}
	humanRun := &faberv1beta1.AutomationRun{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "run-human-verified",
			Namespace: "team-a",
			Annotations: map[string]string{
				AnnotationVerificationStartedAt: now.Add(-30 * time.Minute).Format(time.RFC3339),
			},
		},
		Spec: faberv1beta1.AutomationRunSpec{
			AutomationRef: faberv1beta1.LocalObjectRef{Name: "oom-fixer"},
			DedupeKey:     "payments/worker",
		},
		Status: faberv1beta1.AutomationRunStatus{
			Phase:         faberv1beta1.RunPhaseSucceeded,
			TranscriptRef: "run-human-verified",
			FinishedAt:    &started,
			Approval: &faberv1beta1.ApprovalStatus{
				State:     faberv1beta1.ApprovalStateApproved,
				DecidedBy: "jan@example.org",
			},
			PR: &faberv1beta1.PullRequestStatus{Number: 13, State: faberv1beta1.PullRequestStateMerged, CommitSHA: "def456"},
		},
	}

	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(auto, pb, autoRun, humanRun).
		WithStatusSubresource(auto, autoRun, humanRun).
		Build()

	verifier, err := NewPostMergeVerifier(PostMergeVerifierConfig{
		K8sClient:          k8sClient,
		Store:              st,
		VerificationWindow: 15 * time.Minute,
		MemoryEnabled:      true,
		Now:                func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewPostMergeVerifier: %v", err)
	}

	if _, err := verifier.VerifyRun(ctx, autoRun); err != nil {
		t.Fatalf("VerifyRun autoRun: %v", err)
	}
	if _, err := verifier.VerifyRun(ctx, humanRun); err != nil {
		t.Fatalf("VerifyRun humanRun: %v", err)
	}

	entries, err := st.ListMemoryEntries(ctx, store.MemoryListFilter{TenantNamespace: "team-a"})
	if err != nil {
		t.Fatalf("ListMemoryEntries: %v", err)
	}
	byRun := make(map[string]store.MemoryEntry, len(entries))
	for _, e := range entries {
		byRun[e.VerifiedRunID] = e
	}
	if got, ok := byRun["run-auto-verified"]; !ok || got.Tier != store.MemoryTierSilver || got.Source != memory.SourceAutoVerified {
		t.Fatalf("expected Silver auto_verified for autoRun, got %+v (ok=%v)", got, ok)
	}
	if got, ok := byRun["run-human-verified"]; !ok || got.Tier != store.MemoryTierGold || got.Source != memory.SourceHumanApprovedVerified {
		t.Fatalf("expected Gold human_approved_verified for humanRun, got %+v (ok=%v)", got, ok)
	}
}
