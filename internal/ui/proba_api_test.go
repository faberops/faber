package ui

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/store"
)

// The Proba run inspector reads the evidence contract from the run list and
// detail endpoints, so both must carry the AutomationRun status record.
func TestRunsJoinAutomationRunEvidence(t *testing.T) {
	sc := newV140UIScheme(t)
	st := newV140UIStore(t)
	ctx := context.Background()
	now := time.Now().UTC()
	for _, name := range []string{"frun-8c1a", "frun-expired"} {
		if err := st.CreateRun(ctx, &store.Run{ID: name, Namespace: "faber", Name: name, PolicyName: "oomkill-rightsizer", Phase: "WaitingApproval", StartedAt: now, UpdatedAt: now}); err != nil {
			t.Fatalf("create run %s: %v", name, err)
		}
	}
	dryRun := true
	cr := &faberv1beta1.AutomationRun{
		ObjectMeta: metav1.ObjectMeta{Name: "frun-8c1a", Namespace: "faber"},
		Status: faberv1beta1.AutomationRunStatus{
			TrustDecision: &faberv1beta1.TrustDecisionStatus{Effective: faberv1beta1.TrustLevelHITL, Reason: "TrustPolicy ceiling"},
			Evidence:      &faberv1beta1.EvidenceStatus{VerdictDigest: "sha256:9f3a81c0", DryRunPassed: &dryRun},
		},
	}
	k8s := fake.NewClientBuilder().WithScheme(sc).WithObjects(cr).WithStatusSubresource(cr).Build()
	srv, err := NewServer(ServerConfig{Store: st, K8sReader: k8s, K8sClient: k8s})
	if err != nil {
		t.Fatalf("new server: %v", err)
	}

	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/runs", nil))
	var list struct {
		Items []RunListItem `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("list runs: code=%d err=%v body=%s", rec.Code, err, rec.Body.String())
	}
	byName := map[string]RunListItem{}
	for _, it := range list.Items {
		byName[it.Name] = it
	}
	if got := byName["frun-8c1a"]; got.Evidence == nil || got.Evidence.VerdictDigest != "sha256:9f3a81c0" || got.TrustDecision == nil || got.TrustDecision.Effective != faberv1beta1.TrustLevelHITL {
		t.Fatalf("frun-8c1a missing joined record: %+v", got)
	}
	if got := byName["frun-expired"]; got.Evidence != nil || got.TrustDecision != nil || got.PolicyName != "oomkill-rightsizer" {
		t.Fatalf("frun-expired should keep store fields only: %+v", got)
	}

	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/runs/frun-8c1a", nil))
	var detail struct {
		Evidence      *faberv1beta1.EvidenceStatus      `json:"evidence"`
		TrustDecision *faberv1beta1.TrustDecisionStatus `json:"trustDecision"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &detail); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("get run: code=%d err=%v", rec.Code, err)
	}
	if detail.Evidence == nil || detail.Evidence.DryRunPassed == nil || !*detail.Evidence.DryRunPassed || detail.TrustDecision == nil {
		t.Fatalf("detail missing evidence record: %+v", detail)
	}
}
