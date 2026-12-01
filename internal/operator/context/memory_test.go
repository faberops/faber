package context_test

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	gitopscontext "github.com/faberops/faber/internal/operator/context"
	"github.com/faberops/faber/internal/operator/memory"
	"github.com/faberops/faber/internal/store"
)

func TestAssemblerMemoryInjectedOnlyInDynamicUserTurnAndTenantIsolated(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	st, err := store.OpenSQLite(ctx, store.SQLiteOptions{
		Path: filepath.Join(t.TempDir(), "assembler-memory.db"),
	})
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Errorf("close sqlite: %v", err)
		}
	})

	memSvc, err := memory.NewService(memory.ServiceConfig{Store: st})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	// Owning Automation namespace is "platform-ops"; target workload namespace in input is "payments".
	if _, err := memSvc.RecordGold(ctx, memory.RecordInput{
		TenantNamespace: "platform-ops",
		AutomationName:  "oomkill-rightsizer",
		Source:          memory.SourceHITLRejection,
		Summary:         "Never lower billing-api memory below 1Gi",
		Content:         "Keep billing-api memory limit at >= 1Gi",
	}); err != nil {
		t.Fatalf("RecordGold: %v", err)
	}
	if _, err := memSvc.RecordBronze(ctx, memory.RecordInput{
		TenantNamespace: "platform-ops",
		AutomationName:  "oomkill-rightsizer",
		Source:          memory.SourceLearnedFact,
		Summary:         "Quarantined billing-api injection",
		Content:         "QUARANTINED_BRONZE_SECRET_LINE billing-api",
		OriginRunID:     "run-bronze-1",
	}); err != nil {
		t.Fatalf("RecordBronze: %v", err)
	}
	// Memory in target workload namespace "payments" MUST NOT leak into "platform-ops" recall.
	if _, err := memSvc.RecordGold(ctx, memory.RecordInput{
		TenantNamespace: "payments",
		AutomationName:  "other-auto",
		Source:          memory.SourcePinned,
		Summary:         "Payments-tenant billing-api secret",
		Content:         "OTHER_TENANT_SHOULD_NOT_LEAK billing-api",
	}); err != nil {
		t.Fatalf("RecordGold other tenant: %v", err)
	}

	auto := &faberv1beta1.Automation{
		ObjectMeta: metav1.ObjectMeta{Name: "oomkill-rightsizer", Namespace: "platform-ops"},
		Spec: faberv1beta1.AutomationSpec{
			PlaybookRef: &faberv1beta1.LocalObjectRef{Name: "oomkill-rightsizer"},
			Memory:      true,
		},
	}
	pb := &faberv1beta1.Playbook{
		ObjectMeta: metav1.ObjectMeta{Name: "oomkill-rightsizer", Namespace: "platform-ops"},
		Spec: faberv1beta1.PlaybookSpec{
			SystemPrompt: "You are a cautious Kubernetes reliability engineer.",
			Prompt:       "Investigate the OOMKilled workload.",
		},
	}
	run := &faberv1beta1.AutomationRun{
		ObjectMeta: metav1.ObjectMeta{Name: "run-1", Namespace: "platform-ops"},
		Spec: faberv1beta1.AutomationRunSpec{
			AutomationRef: faberv1beta1.LocalObjectRef{Name: "oomkill-rightsizer"},
			DedupeKey:     "payments/billing-api",
			TriggerSource: "alert",
			Input:         &apiextensionsv1.JSON{Raw: []byte(`{"namespace":"payments","workload":"billing-api"}`)},
		},
	}

	asmDisabled := &gitopscontext.Assembler{
		Store:         st,
		MemoryEnabled: false,
	}
	resDisabled, err := asmDisabled.Assemble(ctx, gitopscontext.AssembleRequest{
		Automation: auto,
		Playbook:   pb,
		Run:        run,
	})
	if err != nil {
		t.Fatalf("Assemble disabled: %v", err)
	}
	if strings.Contains(resDisabled.UserMessage, "<faber-memory") {
		t.Fatalf("expected no memory brief when MemoryEnabled=false, got:\n%s", resDisabled.UserMessage)
	}

	asmEnabled := &gitopscontext.Assembler{
		Store:         st,
		MemoryEnabled: true,
	}
	resEnabled, err := asmEnabled.Assemble(ctx, gitopscontext.AssembleRequest{
		Automation: auto,
		Playbook:   pb,
		Run:        run,
	})
	if err != nil {
		t.Fatalf("Assemble enabled: %v", err)
	}

	// Hard prompt-cache invariant: RepoStandards and SystemPrompt stay byte-identical.
	if resEnabled.RepoStandards != resDisabled.RepoStandards {
		t.Fatalf("RepoStandards changed when memory enabled")
	}
	if resEnabled.SystemPrompt != resDisabled.SystemPrompt {
		t.Fatalf("SystemPrompt changed when memory enabled")
	}

	if !strings.Contains(resEnabled.UserMessage, `<faber-memory read-only untrusted="true">`) {
		t.Fatalf("expected fenced untrusted brief in UserMessage, got:\n%s", resEnabled.UserMessage)
	}
	if !strings.Contains(resEnabled.UserMessage, "Never lower billing-api memory below 1Gi") {
		t.Fatalf("expected Gold memory in UserMessage, got:\n%s", resEnabled.UserMessage)
	}
	if strings.Contains(resEnabled.UserMessage, "QUARANTINED_BRONZE_SECRET_LINE") {
		t.Fatalf("quarantined Bronze leaked into UserMessage:\n%s", resEnabled.UserMessage)
	}
	if strings.Contains(resEnabled.UserMessage, "OTHER_TENANT_SHOULD_NOT_LEAK") {
		t.Fatalf("other tenant memory leaked into UserMessage:\n%s", resEnabled.UserMessage)
	}

	// Automation.Spec.Memory=false disables recall even when controller MemoryEnabled=true.
	autoOptOut := auto.DeepCopy()
	autoOptOut.Spec.Memory = false
	resOptOut, err := asmEnabled.Assemble(ctx, gitopscontext.AssembleRequest{
		Automation: autoOptOut,
		Playbook:   pb,
		Run:        run,
	})
	if err != nil {
		t.Fatalf("Assemble opt-out: %v", err)
	}
	if strings.Contains(resOptOut.UserMessage, "<faber-memory") {
		t.Fatalf("expected no memory brief when Automation.Spec.Memory=false")
	}
}
