package context

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/store"
)

func TestAssemblerThreeLayerContext(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(ctx, store.SQLiteOptions{Path: filepath.Join(t.TempDir(), "ctx.db")})
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Errorf("close store: %v", err)
		}
	})

	finished := time.Date(2026, 11, 27, 10, 0, 0, 0, time.UTC)
	if err := st.CreateRun(ctx, &store.Run{
		ID:            "prev-run-1",
		Namespace:     "faber",
		Name:          "prev-run-1",
		PolicyName:    "ops-hygiene",
		RepoName:      "home-ops",
		DedupeKey:     "silences:observability",
		TargetPath:    "kubernetes/apps/observability/silence-operator/silences.yaml",
		Phase:         "Succeeded",
		PRNumber:      42,
		PRState:       "closed",
		RootCause:     "expired silence entry",
		Lesson:        "Keep active maintenance silences untouched.",
		SuggestedRule: "Never remove silences tagged permanent.",
		FinishedAt:    &finished,
	}); err != nil {
		t.Fatalf("CreateRun: %v", err)
	}

	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("add corev1: %v", err)
	}
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "repo-standards", Namespace: "faber"},
		Data:       map[string]string{"standards.md": "Always run flate before proposing YAML changes."},
	}
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cm).Build()

	repo := &faberv1beta1.Repository{
		ObjectMeta: metav1.ObjectMeta{Name: "home-ops", Namespace: "faber"},
		Spec: faberv1beta1.RepositorySpec{
			Forge: faberv1beta1.ForgeConfig{Provider: faberv1beta1.ForgeProviderGitHub, Owner: "janpuc", Repo: "home-ops", DefaultBranch: "main"},
			Context: &faberv1beta1.RepoContextConfig{
				Inline:       "Cluster uses Flux v2 and Cilium.",
				ConfigMapRef: &faberv1beta1.ConfigMapKeyRef{Name: "repo-standards", Key: "standards.md"},
			},
		},
	}
	auto := &faberv1beta1.Automation{
		ObjectMeta: metav1.ObjectMeta{Name: "ops-hygiene", Namespace: "faber"},
		Spec: faberv1beta1.AutomationSpec{
			PlaybookRef: &faberv1beta1.LocalObjectRef{Name: "ops-hygiene"},
		},
	}
	pb := &faberv1beta1.Playbook{
		ObjectMeta: metav1.ObjectMeta{Name: "ops-hygiene", Namespace: "faber"},
		Spec: faberv1beta1.PlaybookSpec{
			SystemPrompt: "Audit expired Alertmanager silences.",
		},
	}
	run := &faberv1beta1.AutomationRun{
		ObjectMeta: metav1.ObjectMeta{Name: "run-now", Namespace: "faber"},
		Spec: faberv1beta1.AutomationRunSpec{
			AutomationRef: faberv1beta1.LocalObjectRef{Name: "ops-hygiene"},
			TriggerSource: "cron",
			DedupeKey:     "silences:observability",
			Input:         &apiextensionsv1.JSON{Raw: []byte(`{"scope":"silences"}`)},
		},
	}

	asm := &Assembler{K8sReader: k8sClient, Store: st}
	assembled, err := asm.Assemble(ctx, AssembleRequest{
		Repository: repo,
		Automation: auto,
		Playbook:   pb,
		Run:        run,
	})
	if err != nil {
		t.Fatalf("Assemble failed: %v", err)
	}

	// Layer 1 cached prefix combines inline + ConfigMap deterministically and excludes dynamic run history.
	if !strings.Contains(assembled.RepoStandards, "Cluster uses Flux v2") || !strings.Contains(assembled.RepoStandards, "Always run flate") {
		t.Errorf("unexpected RepoStandards: %q", assembled.RepoStandards)
	}
	if strings.Contains(assembled.RepoStandards, "prev-run-1") {
		t.Error("dynamic run history must not pollute cached RepoStandards prefix")
	}

	// Layer 3 recent run history must appear in UserMessage with closed PR warning.
	if len(assembled.History) != 1 || assembled.History[0].RunID != "prev-run-1" {
		t.Fatalf("unexpected history: %+v", assembled.History)
	}
	if !strings.Contains(assembled.UserMessage, "pr=#42(closed)") || !strings.Contains(assembled.UserMessage, "Keep active maintenance silences untouched.") {
		t.Errorf("UserMessage missing compact history details:\n%s", assembled.UserMessage)
	}
}

func TestAssemblerMissingConfigMapKeyErrors(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("add corev1: %v", err)
	}
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "repo-standards", Namespace: "faber"},
		Data:       map[string]string{"other": "value"},
	}
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cm).Build()

	asm := &Assembler{K8sReader: k8sClient}
	_, err := asm.Assemble(context.Background(), AssembleRequest{
		Repository: &faberv1beta1.Repository{
			ObjectMeta: metav1.ObjectMeta{Name: "home-ops", Namespace: "faber"},
			Spec: faberv1beta1.RepositorySpec{
				Context: &faberv1beta1.RepoContextConfig{
					ConfigMapRef: &faberv1beta1.ConfigMapKeyRef{Name: "repo-standards", Key: "missing.md"},
				},
			},
		},
		Automation: &faberv1beta1.Automation{ObjectMeta: metav1.ObjectMeta{Name: "p"}},
		Run:        &faberv1beta1.AutomationRun{ObjectMeta: metav1.ObjectMeta{Name: "r"}},
	})
	if err == nil || !strings.Contains(err.Error(), "missing.md") {
		t.Fatalf("expected missing key error, got %v", err)
	}
}

func TestAssemblerFormatsPRReviewFeedback(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(ctx, store.SQLiteOptions{Path: filepath.Join(t.TempDir(), "ctx-feedback.db")})
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Errorf("close store: %v", err)
		}
	})

	repo := &faberv1beta1.Repository{
		ObjectMeta: metav1.ObjectMeta{Name: "home-ops", Namespace: "faber"},
		Spec: faberv1beta1.RepositorySpec{
			Forge:   faberv1beta1.ForgeConfig{Provider: faberv1beta1.ForgeProviderGitHub, Owner: "janpuc", Repo: "home-ops", DefaultBranch: "main"},
			Context: &faberv1beta1.RepoContextConfig{Inline: "Always preserve permanent silences."},
		},
	}
	auto := &faberv1beta1.Automation{
		ObjectMeta: metav1.ObjectMeta{Name: "ops-hygiene", Namespace: "faber"},
		Spec:       faberv1beta1.AutomationSpec{PlaybookRef: &faberv1beta1.LocalObjectRef{Name: "ops-hygiene"}},
	}
	pb := &faberv1beta1.Playbook{
		ObjectMeta: metav1.ObjectMeta{Name: "ops-hygiene", Namespace: "faber"},
		Spec:       faberv1beta1.PlaybookSpec{SystemPrompt: "Fix review findings."},
	}

	// 1. Direct pr_feedback trigger input.
	run := &faberv1beta1.AutomationRun{
		ObjectMeta: metav1.ObjectMeta{Name: "ops-hygiene-pr42-abc", Namespace: "faber"},
		Spec: faberv1beta1.AutomationRunSpec{
			AutomationRef: faberv1beta1.LocalObjectRef{Name: "ops-hygiene"},
			TriggerSource: faberv1beta1.TriggerSourcePRFeedback,
			DedupeKey:     "observability/silences",
			Input: &apiextensionsv1.JSON{Raw: []byte(`{
				"prNumber": 42,
				"branch": "agent/ops-hygiene/observability-silences",
				"headCommitSha": "abc1234",
				"reviewFeedback": [
					{
						"reviewId": 501,
						"author": "kritika[bot]",
						"state": "CHANGES_REQUESTED",
						"path": "kubernetes/apps/observability/silences.yaml",
						"line": 42,
						"body": "Keep permanent silence entry intact.",
						"submittedAt": "2026-11-28T18:10:00Z"
					}
				]
			}`)},
		},
	}

	asm := &Assembler{Store: st}
	assembled, err := asm.Assemble(ctx, AssembleRequest{Repository: repo, Automation: auto, Playbook: pb, Run: run})
	if err != nil {
		t.Fatalf("Assemble direct pr_feedback: %v", err)
	}
	if strings.Contains(assembled.RepoStandards, "kritika") {
		t.Fatal("dynamic PR review feedback must not pollute Layer 1 RepoStandards")
	}
	for _, want := range []string{
		"## Pull Request Review Feedback",
		"PR #42",
		"branch agent/ops-hygiene/observability-silences",
		"commit abc1234",
		"[CHANGES_REQUESTED] review=501 by kritika[bot] at kubernetes/apps/observability/silences.yaml:42",
		"Keep permanent silence entry intact.",
	} {
		if !strings.Contains(assembled.UserMessage, want) {
			t.Errorf("UserMessage missing %q:\n%s", want, assembled.UserMessage)
		}
	}

	// 2. Fallback from Layer 3 history open PR step when input does not include reviewFeedback.
	finished := time.Date(2026, 11, 28, 18, 0, 0, 0, time.UTC)
	if err := st.CreateRun(ctx, &store.Run{
		ID:         "open-pr-run-1",
		Namespace:  "faber",
		Name:       "open-pr-run-1",
		PolicyName: "ops-hygiene",
		RepoName:   "home-ops",
		DedupeKey:  "observability/silences",
		Phase:      "Succeeded",
		PRNumber:   42,
		PRState:    "open",
		FinishedAt: &finished,
	}); err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	if err := st.AppendStep(ctx, &store.RunStep{
		RunID: "open-pr-run-1",
		Kind:  store.StepKindPRFeedback,
		Name:  "pr_feedback_#42",
		PayloadJSON: `{
			"prNumber": 42,
			"branch": "agent/ops-hygiene/observability-silences",
			"headCommitSha": "def5678",
			"reviewFeedback": [
				{"reviewId": 777, "author": "janpuc", "state": "CHANGES_REQUESTED", "body": "Add expiry comment."}
			]
		}`,
	}); err != nil {
		t.Fatalf("AppendStep: %v", err)
	}

	cronRun := &faberv1beta1.AutomationRun{
		ObjectMeta: metav1.ObjectMeta{Name: "ops-hygiene-cron-next", Namespace: "faber"},
		Spec: faberv1beta1.AutomationRunSpec{
			AutomationRef: faberv1beta1.LocalObjectRef{Name: "ops-hygiene"},
			TriggerSource: "cron",
			DedupeKey:     "observability/silences",
			Input:         &apiextensionsv1.JSON{Raw: []byte(`{"scope":"silences"}`)},
		},
	}
	assembledHist, err := asm.Assemble(ctx, AssembleRequest{Repository: repo, Automation: auto, Playbook: pb, Run: cronRun})
	if err != nil {
		t.Fatalf("Assemble history feedback: %v", err)
	}
	if !strings.Contains(assembledHist.UserMessage, "review=777 by janpuc") || !strings.Contains(assembledHist.UserMessage, "Add expiry comment.") {
		t.Errorf("UserMessage missing historical PR review feedback:\n%s", assembledHist.UserMessage)
	}
}

func TestAssemblerInjectsAutomationParameters(t *testing.T) {
	asm := &Assembler{}
	auto := &faberv1beta1.Automation{
		ObjectMeta: metav1.ObjectMeta{Name: "gke-autopilot-rightsizer", Namespace: "faber"},
		Spec: faberv1beta1.AutomationSpec{
			PlaybookRef: &faberv1beta1.LocalObjectRef{Name: "gke-autopilot-rightsizer"},
			Parameters: map[string]string{
				"headroomPercent":    "20",
				"autopilotClass":     "general-purpose",
				"verificationWindow": "15m",
				"emptyVal":           "   ",
			},
		},
	}
	pb := &faberv1beta1.Playbook{
		ObjectMeta: metav1.ObjectMeta{Name: "gke-autopilot-rightsizer", Namespace: "faber"},
		Spec: faberv1beta1.PlaybookSpec{
			Prompt: "Audit GKE Autopilot requests.",
		},
	}
	run := &faberv1beta1.AutomationRun{
		ObjectMeta: metav1.ObjectMeta{Name: "run-params", Namespace: "faber"},
		Spec: faberv1beta1.AutomationRunSpec{
			AutomationRef: faberv1beta1.LocalObjectRef{Name: "gke-autopilot-rightsizer"},
			TriggerSource: "cron",
		},
	}

	assembled, err := asm.Assemble(context.Background(), AssembleRequest{
		Automation: auto,
		Playbook:   pb,
		Run:        run,
	})
	if err != nil {
		t.Fatalf("Assemble failed: %v", err)
	}
	wantBlock := "## Automation Parameters\nUse these operator-configured parameter defaults when executing this playbook:\n- autopilotClass: general-purpose\n- headroomPercent: 20"
	if !strings.Contains(assembled.SystemPrompt, wantBlock) {
		t.Fatalf("SystemPrompt missing expected sorted parameter block:\n%s", assembled.SystemPrompt)
	}
	if strings.Contains(assembled.SystemPrompt, "verificationWindow") {
		t.Fatalf("SystemPrompt should exclude controller-internal parameter keys:\n%s", assembled.SystemPrompt)
	}
	if strings.Contains(assembled.SystemPrompt, "emptyVal") {
		t.Fatalf("SystemPrompt should exclude blank parameter values:\n%s", assembled.SystemPrompt)
	}
}
