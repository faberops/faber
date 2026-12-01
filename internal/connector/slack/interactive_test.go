package slack

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/observability"
	"github.com/faberops/faber/internal/store"
)

func newTestSlackEnv(
	t *testing.T,
	now time.Time,
	tp *faberv1beta1.TrustPolicy,
	signingSecret []byte,
	resolver SubjectResolver,
) (*InteractiveHandler, store.Store, *fake.ClientBuilder, *observability.AuditLogger) {
	t.Helper()
	sc := runtime.NewScheme()
	if err := corev1.AddToScheme(sc); err != nil {
		t.Fatalf("add corev1: %v", err)
	}
	if err := faberv1beta1.AddToScheme(sc); err != nil {
		t.Fatalf("add v1beta1: %v", err)
	}

	st, err := store.Open(context.Background(), store.Config{
		Driver:     store.DriverSQLite,
		SQLitePath: filepath.Join(t.TempDir(), "slack.db"),
	})
	if err != nil {
		t.Fatalf("open sqlite store: %v", err)
	}
	t.Cleanup(func() {
		if closeErr := st.Close(); closeErr != nil {
			t.Errorf("close store: %v", closeErr)
		}
	})

	audit, err := observability.NewAuditLogger(observability.AuditLoggerConfig{
		Now: func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewAuditLogger: %v", err)
	}

	auto := &faberv1beta1.Automation{
		ObjectMeta: metav1.ObjectMeta{Namespace: "ops", Name: "fix-checkout"},
		Spec: faberv1beta1.AutomationSpec{
			PlaybookRef: &faberv1beta1.LocalObjectRef{Name: "pb-fix"},
			Trust:       faberv1beta1.TrustLevelHITL,
		},
	}
	runCR := &faberv1beta1.AutomationRun{
		ObjectMeta: metav1.ObjectMeta{Namespace: "ops", Name: "fix-checkout-run-1"},
		Spec: faberv1beta1.AutomationRunSpec{
			AutomationRef: faberv1beta1.LocalObjectRef{Name: auto.Name},
			TriggerSource: "alertmanager",
			Actor:         "oidc|requester",
		},
		Status: faberv1beta1.AutomationRunStatus{
			Phase: faberv1beta1.RunPhaseWaitingApproval,
		},
	}

	builder := fake.NewClientBuilder().WithScheme(sc).WithStatusSubresource(runCR).WithObjects(auto, runCR)
	if tp != nil {
		builder = builder.WithObjects(tp)
	}
	cl := builder.Build()

	if err := st.CreateRun(context.Background(), &store.Run{
		ID:            "run-uuid-1",
		Namespace:     "ops",
		Name:          runCR.Name,
		PolicyName:    auto.Name,
		TriggerSource: "alertmanager",
		Phase:         string(faberv1beta1.RunPhaseWaitingApproval),
		StartedAt:     now.Add(-2 * time.Minute),
	}); err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	reqVotes := 1
	if tp != nil && tp.Spec.Approvers != nil {
		reqVotes = int(tp.Spec.Approvers.EffectiveMinVotes())
	}
	if err := st.SaveCheckpoint(context.Background(), &store.RunCheckpoint{
		RunID:             "run-uuid-1",
		PolicyNamespace:   "ops",
		PolicyName:        auto.Name,
		CheckpointBlob:    []byte(`{"triggeredBy":"oidc|requester"}`),
		ExpiresAt:         now.Add(24 * time.Hour),
		RequiredApprovals: reqVotes,
	}); err != nil {
		t.Fatalf("SaveCheckpoint: %v", err)
	}

	handler, err := NewInteractiveHandler(InteractiveHandlerConfig{
		K8sClient:       cl,
		APIReader:       cl,
		Store:           st,
		Audit:           audit,
		SigningSecret:   signingSecret,
		SubjectResolver: resolver,
		Now:             func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewInteractiveHandler: %v", err)
	}
	return handler, st, builder, audit
}

func makeSignedSlackRequest(t *testing.T, secret []byte, ts int64, user User, actionID, runID string) *http.Request {
	t.Helper()
	valBytes, err := json.Marshal(ActionValue{RunID: runID, Namespace: "ops", RunName: "fix-checkout-run-1"})
	if err != nil {
		t.Fatalf("marshal value: %v", err)
	}
	payloadJSON, err := json.Marshal(map[string]any{
		"type": "block_actions",
		"user": user,
		"actions": []map[string]any{
			{
				"action_id": actionID,
				"value":     string(valBytes),
			},
		},
	})
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	formBody := url.Values{"payload": {string(payloadJSON)}}.Encode()
	req := httptest.NewRequest(http.MethodPost, "/webhooks/slack/interactive", bytes.NewBufferString(formBody))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	tsHeader, sigHeader := SignRequest(secret, ts, []byte(formBody))
	req.Header.Set(HeaderSlackRequestTimestamp, tsHeader)
	req.Header.Set(HeaderSlackSignature, sigHeader)
	return req
}

func TestSlackInteractiveSignatureFailsClosed(t *testing.T) {
	now := time.Date(2026, 12, 1, 15, 0, 0, 0, time.UTC)
	secret := []byte("slack-signing-secret-xyz")
	resolver := &StaticSubjectResolver{
		ByEmail: map[string]SubjectMapping{
			"alice@example.com": {Subject: "oidc|alice"},
		},
	}

	h, _, _, _ := newTestSlackEnv(t, now, nil, secret, resolver)

	t.Run("tampered signature fails closed", func(t *testing.T) {
		req := makeSignedSlackRequest(t, secret, now.Unix(), User{ID: "U1", Email: "alice@example.com"}, ActionIDApprove, "run-uuid-1")
		req.Header.Set(HeaderSlackSignature, "v0=0000000000000000000000000000000000000000000000000000000000000000")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("tampered sig status = %d, want 401", rec.Code)
		}
	})

	t.Run("replayed timestamp beyond 5m window fails closed", func(t *testing.T) {
		oldTS := now.Add(-6 * time.Minute).Unix()
		req := makeSignedSlackRequest(t, secret, oldTS, User{ID: "U1", Email: "alice@example.com"}, ActionIDApprove, "run-uuid-1")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("replayed timestamp status = %d, want 401", rec.Code)
		}
	})

	t.Run("future skewed timestamp beyond 5m window fails closed", func(t *testing.T) {
		futureTS := now.Add(6 * time.Minute).Unix()
		req := makeSignedSlackRequest(t, secret, futureTS, User{ID: "U1", Email: "alice@example.com"}, ActionIDApprove, "run-uuid-1")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("future skewed timestamp status = %d, want 401", rec.Code)
		}
	})
}

func TestSlackInteractiveQuorumApproveAndPolicyEnforcement(t *testing.T) {
	now := time.Date(2026, 12, 1, 15, 0, 0, 0, time.UTC)
	secret := []byte("slack-signing-secret-quorum")

	tp := &faberv1beta1.TrustPolicy{
		ObjectMeta: metav1.ObjectMeta{Namespace: "ops", Name: "prod-governance"},
		Spec: faberv1beta1.TrustPolicySpec{
			Approvers: &faberv1beta1.TrustPolicyApprovers{
				MinVotes:                2,
				AllowedActors:           []string{"oidc|alice", "oidc|requester"},
				AllowedGroups:           []string{"sre-approvers"},
				RequireDistinctApprover: true,
			},
		},
	}

	// Mock Slack users.info API for Bob (who has no inline email in callback payload).
	slackAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/users.info" && r.URL.Query().Get("user") == "U_BOB" {
			if _, wErr := w.Write([]byte(`{"ok":true,"user":{"profile":{"email":"bob@example.com"}}}`)); wErr != nil {
				t.Errorf("write users.info: %v", wErr)
			}
			return
		}
		if _, wErr := w.Write([]byte(`{"ok":false,"error":"user_not_found"}`)); wErr != nil {
			t.Errorf("write users.info error: %v", wErr)
		}
	}))
	defer slackAPI.Close()

	resolver := &APISubjectResolver{
		APIBaseURL: slackAPI.URL,
		BotToken:   "xoxb-test",
		HTTPClient: slackAPI.Client(),
		Downstream: &StaticSubjectResolver{
			ByEmail: map[string]SubjectMapping{
				"alice@example.com":     {Subject: "oidc|alice"},
				"bob@example.com":       {Subject: "oidc|bob", Groups: []string{"sre-approvers"}},
				"mallory@example.com":   {Subject: "oidc|mallory"},
				"requester@example.com": {Subject: "oidc|requester"},
			},
		},
	}

	h, st, _, _ := newTestSlackEnv(t, now, tp, secret, resolver)

	// 1. Unauthorized approver is denied (403).
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, makeSignedSlackRequest(t, secret, now.Unix(), User{ID: "U_MAL", Email: "mallory@example.com"}, ActionIDApprove, "run-uuid-1"))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("unauthorized approver status = %d, want 403: %s", rec.Code, rec.Body.String())
	}

	// 2. Same actor who triggered the run is denied when RequireDistinctApprover=true.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, makeSignedSlackRequest(t, secret, now.Unix(), User{ID: "U_REQ", Email: "requester@example.com"}, ActionIDApprove, "run-uuid-1"))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("self-approver status = %d, want 403: %s", rec.Code, rec.Body.String())
	}

	// 3. First valid vote from Alice records 1/2 pending quorum.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, makeSignedSlackRequest(t, secret, now.Unix(), User{ID: "U_ALICE", Email: "alice@example.com"}, ActionIDApprove, "run-uuid-1"))
	if rec.Code != http.StatusOK {
		t.Fatalf("alice vote status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	var resp1 map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &resp1); err != nil {
		t.Fatalf("decode resp1: %v", err)
	}
	if resp1["pendingQuorum"] != true {
		t.Fatalf("expected pendingQuorum=true after 1/2 votes, got %+v", resp1)
	}

	// 4. Duplicate vote by Alice is rejected with 409 conflict.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, makeSignedSlackRequest(t, secret, now.Unix(), User{ID: "U_ALICE", Email: "alice@example.com"}, ActionIDApprove, "run-uuid-1"))
	if rec.Code != http.StatusConflict {
		t.Fatalf("duplicate vote status = %d, want 409: %s", rec.Code, rec.Body.String())
	}

	// 5. Second valid vote from Bob (resolved via Slack users.info -> sre-approvers group) completes quorum.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, makeSignedSlackRequest(t, secret, now.Unix(), User{ID: "U_BOB"}, ActionIDApprove, "run-uuid-1"))
	if rec.Code != http.StatusOK {
		t.Fatalf("bob vote status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	var resp2 map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &resp2); err != nil {
		t.Fatalf("decode resp2: %v", err)
	}
	if resp2["pendingQuorum"] != false || resp2["decision"] != string(store.ApprovalDecisionApproved) {
		t.Fatalf("expected approved quorum completion, got %+v", resp2)
	}

	cp, err := st.GetCheckpoint(context.Background(), "run-uuid-1")
	if err != nil {
		t.Fatalf("GetCheckpoint: %v", err)
	}
	if cp.Decision != store.ApprovalDecisionApproved || len(cp.Approvals) != 2 {
		t.Fatalf("unexpected checkpoint state: decision=%s votes=%d", cp.Decision, len(cp.Approvals))
	}

	var runCR faberv1beta1.AutomationRun
	if err := h.k8sClient.Get(context.Background(), types.NamespacedName{Namespace: "ops", Name: "fix-checkout-run-1"}, &runCR); err != nil {
		t.Fatalf("get AutomationRun: %v", err)
	}
	if runCR.Annotations[faberv1beta1.AnnotationApprovalDecision] != "approved" {
		t.Fatalf("expected approval annotation approved, got %+v", runCR.Annotations)
	}
}

func TestSlackInteractiveRejectRun(t *testing.T) {
	now := time.Date(2026, 12, 1, 15, 0, 0, 0, time.UTC)
	secret := []byte("slack-signing-secret-reject")
	resolver := &StaticSubjectResolver{
		ByEmail: map[string]SubjectMapping{
			"alice@example.com": {Subject: "oidc|alice"},
		},
	}

	h, st, _, _ := newTestSlackEnv(t, now, nil, secret, resolver)

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, makeSignedSlackRequest(t, secret, now.Unix(), User{ID: "U1", Email: "alice@example.com"}, ActionIDReject, "run-uuid-1"))
	if rec.Code != http.StatusOK {
		t.Fatalf("reject status = %d, want 200: %s", rec.Code, rec.Body.String())
	}

	cp, err := st.GetCheckpoint(context.Background(), "run-uuid-1")
	if err != nil {
		t.Fatalf("GetCheckpoint: %v", err)
	}
	if cp.Decision != store.ApprovalDecisionRejected || cp.DecidedBy != "oidc|alice" {
		t.Fatalf("expected rejected checkpoint by oidc|alice, got decision=%s by=%s", cp.Decision, cp.DecidedBy)
	}

	var runCR faberv1beta1.AutomationRun
	if err := h.k8sClient.Get(context.Background(), types.NamespacedName{Namespace: "ops", Name: "fix-checkout-run-1"}, &runCR); err != nil {
		t.Fatalf("get AutomationRun: %v", err)
	}
	if runCR.Annotations[faberv1beta1.AnnotationApprovalDecision] != "rejected" {
		t.Fatalf("expected rejected annotation, got %+v", runCR.Annotations)
	}
}
