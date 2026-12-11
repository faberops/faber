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
	"sigs.k8s.io/controller-runtime/pkg/client"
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

func TestSlackInteractiveSigningSecretIsScopedToRunNamespace(t *testing.T) {
	now := time.Date(2026, 12, 1, 15, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name, requestSecret, opsSecret string
		want                           int
	}{
		{"foreign namespace", "foreign-secret", "ops-secret", http.StatusNotFound},
		{"run namespace", "ops-secret", "ops-secret", http.StatusOK},
		{"both namespaces match", "foreign-secret", "foreign-secret", http.StatusOK},
		{"operator secret", "global-secret", "ops-secret", http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resolver := &StaticSubjectResolver{ByEmail: map[string]SubjectMapping{"alice@example.com": {Subject: "oidc|alice"}}}
			h, st, _, _ := newTestSlackEnv(t, now, nil, []byte("global-secret"), resolver)
			for namespace, secret := range map[string]string{"a-foreign": "foreign-secret", "ops": tc.opsSecret} {
				objects := []client.Object{
					&faberv1beta1.Connector{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "slack"}, Spec: faberv1beta1.ConnectorSpec{
						Type: faberv1beta1.ConnectorTypeSlack, SecretRef: &faberv1beta1.SecretKeyRef{Name: "slack", Key: "signingSecret"},
					}},
					&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "slack"}, Data: map[string][]byte{"signingSecret": []byte(secret)}},
				}
				for _, obj := range objects {
					if err := h.k8sClient.Create(t.Context(), obj); err != nil {
						t.Fatal(err)
					}
				}
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, makeSignedSlackRequest(t, []byte(tc.requestSecret), now.Unix(), User{ID: "U1", Email: "alice@example.com"}, ActionIDApprove, "run-uuid-1"))
			if rec.Code != tc.want {
				t.Errorf("HTTP status %d, want %d: %s", rec.Code, tc.want, rec.Body.String())
			}
			cp, err := st.GetCheckpoint(t.Context(), "run-uuid-1")
			wantDecision := store.ApprovalDecisionPending
			if tc.want == http.StatusOK {
				wantDecision = store.ApprovalDecisionApproved
			}
			if err != nil || cp.Decision != wantDecision {
				t.Errorf("checkpoint = %+v, %v, want %s", cp, err, wantDecision)
			}
		})
	}
}

func TestSlackInteractiveUsesRestrictiveMatchingTrustPolicy(t *testing.T) {
	now := time.Date(2026, 12, 1, 15, 0, 0, 0, time.UTC)
	secret := []byte("global-secret")
	resolver := &StaticSubjectResolver{ByEmail: map[string]SubjectMapping{"bob@example.com": {Subject: "oidc|bob"}}}
	open := &faberv1beta1.TrustPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "a-open", Namespace: "ops"},
		Spec:       faberv1beta1.TrustPolicySpec{DefaultCeiling: faberv1beta1.TrustLevelAuto},
	}
	h, st, _, _ := newTestSlackEnv(t, now, open, secret, resolver)
	strict := &faberv1beta1.TrustPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "z-strict", Namespace: "ops"},
		Spec: faberv1beta1.TrustPolicySpec{
			Selector:       &faberv1beta1.TrustPolicySelector{MatchNamespaces: []string{"workloads"}},
			DefaultCeiling: faberv1beta1.TrustLevelHITL,
			Approvers:      &faberv1beta1.TrustPolicyApprovers{AllowedActors: []string{"oidc|alice"}},
		},
	}
	cl := h.k8sClient
	if err := cl.Create(t.Context(), strict); err != nil {
		t.Fatal(err)
	}
	var auto faberv1beta1.Automation
	if err := cl.Get(t.Context(), types.NamespacedName{Namespace: "ops", Name: "fix-checkout"}, &auto); err != nil {
		t.Fatal(err)
	}
	auto.Spec.Overrides = &faberv1beta1.AutomationOverrides{Namespaces: []string{"workloads"}}
	if err := cl.Update(t.Context(), &auto); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, makeSignedSlackRequest(t, secret, now.Unix(), User{ID: "U2", Email: "bob@example.com"}, ActionIDApprove, "run-uuid-1"))
	if rec.Code != http.StatusForbidden {
		t.Errorf("restricted approval status = %d, want 403: %s", rec.Code, rec.Body.String())
	}
	if cp, err := st.GetCheckpoint(t.Context(), "run-uuid-1"); err != nil || cp.Decision != store.ApprovalDecisionPending {
		t.Errorf("checkpoint = %+v, %v, want pending", cp, err)
	}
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
