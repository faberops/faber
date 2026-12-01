package ui_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	faberv1alpha1 "github.com/faberops/faber/api/v1alpha1"
	"github.com/faberops/faber/internal/observability"
	"github.com/faberops/faber/internal/operator/learning"
	"github.com/faberops/faber/internal/store"
	"github.com/faberops/faber/internal/ui"
)

type stubLearningProposer struct {
	enabled bool
	result  *learning.ProposeResult
	err     error
	lastReq learning.ProposeRequest
}

func (s *stubLearningProposer) Enabled() bool { return s.enabled }

func (s *stubLearningProposer) ProposeForRepository(_ context.Context, req learning.ProposeRequest) (*learning.ProposeResult, error) {
	s.lastReq = req
	return s.result, s.err
}

func TestLearningEndpointsWhoAmIAuditReadOnlyAndOpenAPI(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	st, err := store.OpenSQLite(ctx, store.SQLiteOptions{Path: filepath.Join(t.TempDir(), "ui-learning.db")})
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	t.Cleanup(func() {
		if closeErr := st.Close(); closeErr != nil {
			t.Errorf("close sqlite: %v", closeErr)
		}
	})

	now := time.Date(2026, 11, 30, 20, 0, 0, 0, time.UTC)
	if _, err := st.RecordLearningSignal(ctx, &store.LearningSignal{
		ID:            "sig-open-1",
		RepoNamespace: "faber",
		RepoName:      "home-ops",
		PolicyName:    "ops-hygiene",
		Source:        store.LearningSignalSourcePRReview,
		PRNumber:      12,
		Actor:         "jan",
		Summary:       "PR #12 review",
		RuleCandidate: "Keep CiliumNetworkPolicy rules sorted",
		Fingerprint:   "ui-fp-1",
		CreatedAt:     now,
	}); err != nil {
		t.Fatalf("RecordLearningSignal 1: %v", err)
	}
	if _, err := st.RecordLearningSignal(ctx, &store.LearningSignal{
		ID:            "sig-consumed-1",
		RepoNamespace: "faber",
		RepoName:      "home-ops",
		PolicyName:    "ops-hygiene",
		Source:        store.LearningSignalSourceHITLRejection,
		Actor:         "jan",
		Summary:       "Rejected",
		RuleCandidate: "Do not scale down DNS pods",
		Fingerprint:   "ui-fp-2",
		CreatedAt:     now.Add(-time.Hour),
	}); err != nil {
		t.Fatalf("RecordLearningSignal 2: %v", err)
	}
	if err := st.CreateLearningProposal(ctx, &store.LearningProposal{
		ID:            "prop-old-1",
		RepoNamespace: "faber",
		RepoName:      "home-ops",
		RulesFile:     ".faber/rules.md",
		RulesMarkdown: "- Do not scale down DNS pods\n",
		SignalIDs:     []string{"sig-consumed-1"},
		PRNumber:      99,
		PRURL:         "https://github.com/janpuc/home-ops/pull/99",
		Status:        store.LearningProposalStatusPROpened,
		CreatedAt:     now.Add(-time.Hour),
		UpdatedAt:     now.Add(-time.Hour),
	}); err != nil {
		t.Fatalf("CreateLearningProposal: %v", err)
	}
	if err := st.MarkSignalsConsumed(ctx, []string{"sig-consumed-1"}, "prop-old-1"); err != nil {
		t.Fatalf("MarkSignalsConsumed: %v", err)
	}

	scheme := runtime.NewScheme()
	if err := faberv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("AddToScheme: %v", err)
	}
	repo := &faberv1alpha1.GitOpsRepository{
		ObjectMeta: metav1.ObjectMeta{Name: "home-ops", Namespace: "faber"},
	}
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(repo).Build()

	audit, err := observability.NewAuditLogger(observability.AuditLoggerConfig{})
	if err != nil {
		t.Fatalf("NewAuditLogger: %v", err)
	}

	proposer := &stubLearningProposer{
		enabled: true,
		result: &learning.ProposeResult{
			Status: store.LearningProposalStatusPROpened,
			Proposal: &store.LearningProposal{
				ID:            "prop-new-1",
				RepoNamespace: "faber",
				RepoName:      "home-ops",
				RulesFile:     ".faber/rules.md",
				RulesMarkdown: "- Keep CiliumNetworkPolicy rules sorted\n",
				SignalIDs:     []string{"sig-open-1"},
				PRNumber:      105,
				PRURL:         "https://github.com/janpuc/home-ops/pull/105",
				Status:        store.LearningProposalStatusPROpened,
				CreatedAt:     now,
				UpdatedAt:     now,
			},
		},
	}

	srv, err := ui.NewServer(ui.ServerConfig{
		Store:            st,
		K8sReader:        k8sClient,
		K8sClient:        k8sClient,
		Audit:            audit,
		UIReadOnly:       true,
		LearningEnabled:  true,
		LearningProposer: proposer,
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	// 1. GET /api/v1/whoami exposes learningEnabled=true.
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/whoami", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("whoami status = %d", rec.Code)
	}
	var whoami ui.WhoAmIResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &whoami); err != nil {
		t.Fatalf("decode whoami: %v", err)
	}
	if !whoami.LearningEnabled {
		t.Fatalf("expected whoami.learningEnabled=true, got %+v", whoami)
	}

	// 2. GET /api/v1/learning with filters.
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/learning?namespace=faber&repo=home-ops&unconsumed=true&limit=10", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/learning status = %d (%s)", rec.Code, rec.Body.String())
	}
	var learnResp ui.LearningResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &learnResp); err != nil {
		t.Fatalf("decode learning: %v", err)
	}
	if !learnResp.Enabled || len(learnResp.Signals) != 1 || learnResp.Signals[0].ID != "sig-open-1" || len(learnResp.Proposals) != 1 {
		t.Fatalf("unexpected GET /api/v1/learning response: %+v", learnResp)
	}

	// 3. POST /api/v1/learning/propose rejected with 403 for X-Faber-Origin: ui when --ui-read-only.
	uiReq := httptest.NewRequest(http.MethodPost, "/api/v1/learning/propose", bytes.NewBufferString(`{"namespace":"faber","repo":"home-ops","force":true}`))
	uiReq.Header.Set("Content-Type", "application/json")
	uiReq.Header.Set(ui.HeaderFaberOrigin, "ui")
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, uiReq)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("ui-read-only POST /api/v1/learning/propose status = %d, want 403", rec.Code)
	}

	// 4. POST /api/v1/learning/propose succeeds for CLI origin and emits AuditEventLearningProposed.
	cliReq := httptest.NewRequest(http.MethodPost, "/api/v1/learning/propose", bytes.NewBufferString(`{"repo":"home-ops","force":true}`))
	cliReq.Header.Set("Content-Type", "application/json")
	cliReq.Header.Set(ui.HeaderFaberOrigin, "cli")
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, cliReq)
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST /api/v1/learning/propose status = %d, want 201 (%s)", rec.Code, rec.Body.String())
	}
	if proposer.lastReq.RepoNamespace != "faber" || proposer.lastReq.RepoName != "home-ops" || !proposer.lastReq.Force {
		t.Fatalf("unexpected proposer request: %+v", proposer.lastReq)
	}
	var createdProp store.LearningProposal
	if err := json.Unmarshal(rec.Body.Bytes(), &createdProp); err != nil {
		t.Fatalf("decode proposal: %v", err)
	}
	if createdProp.ID != "prop-new-1" || createdProp.PRNumber != 105 {
		t.Fatalf("unexpected proposal payload: %+v", createdProp)
	}
	auditEvents, err := audit.Query(observability.AuditQuery{EventType: observability.AuditEventLearningProposed})
	if err != nil {
		t.Fatalf("audit.Query: %v", err)
	}
	if len(auditEvents) != 1 || auditEvents[0].PRURL != "https://github.com/janpuc/home-ops/pull/105" {
		t.Fatalf("expected 1 learning.proposed audit event, got %+v", auditEvents)
	}

	// 5. POST /api/v1/learning/propose returns 200 {status: "noop", reason: "..."} when no eligible signals.
	proposer.result = &learning.ProposeResult{Status: "noop", Reason: "no unconsumed signals"}
	noopReq := httptest.NewRequest(http.MethodPost, "/api/v1/learning/propose", bytes.NewBufferString(`{"namespace":"faber","repo":"home-ops"}`))
	noopReq.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, noopReq)
	if rec.Code != http.StatusOK {
		t.Fatalf("noop status = %d, want 200", rec.Code)
	}
	var noopResp map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &noopResp); err != nil {
		t.Fatalf("decode noop: %v", err)
	}
	if noopResp["status"] != "noop" || noopResp["reason"] != "no unconsumed signals" {
		t.Fatalf("unexpected noop response: %+v", noopResp)
	}

	// 6. OpenAPI 3.1 document exposes learning paths, schemas, and whoami.learningEnabled.
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/openapi.json", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("openapi status = %d", rec.Code)
	}
	var spec map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &spec); err != nil {
		t.Fatalf("decode openapi: %v", err)
	}
	paths, ok := spec["paths"].(map[string]any)
	if !ok {
		t.Fatal("openapi paths missing or invalid")
	}
	if _, ok := paths["/api/v1/learning"]; !ok {
		t.Fatal("openapi missing /api/v1/learning")
	}
	if _, ok := paths["/api/v1/learning/propose"]; !ok {
		t.Fatal("openapi missing /api/v1/learning/propose")
	}
	components, ok := spec["components"].(map[string]any)
	if !ok {
		t.Fatal("openapi components missing or invalid")
	}
	schemas, ok := components["schemas"].(map[string]any)
	if !ok {
		t.Fatal("openapi schemas missing or invalid")
	}
	for _, name := range []string{"LearningSignal", "LearningProposal", "LearningResponse", "LearningProposeRequest"} {
		if _, ok := schemas[name]; !ok {
			t.Fatalf("openapi missing schema %s", name)
		}
	}
}
