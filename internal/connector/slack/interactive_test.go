package slack

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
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

func makeSignedSlackRequest(t *testing.T, secret []byte, ts int64, user User, actionID, runID string, extras ...map[string]any) *http.Request {
	t.Helper()
	valBytes, err := json.Marshal(ActionValue{RunID: runID, Namespace: "ops", RunName: "fix-checkout-run-1"})
	if err != nil {
		t.Fatalf("marshal value: %v", err)
	}
	payload := map[string]any{
		"type": "block_actions",
		"user": user,
		"actions": []map[string]any{
			{
				"action_id": actionID,
				"value":     string(valBytes),
			},
		},
	}
	for _, fields := range extras {
		for key, value := range fields {
			payload[key] = value
		}
	}
	payloadJSON, err := json.Marshal(payload)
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

func assertSlackEphemeral(t *testing.T, rec *httptest.ResponseRecorder, text string) {
	t.Helper()
	var response map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusOK || response["response_type"] != "ephemeral" || response["text"] != text {
		t.Fatalf("expected ephemeral %q, got HTTP %d: %s", text, rec.Code, rec.Body)
	}
}

func assertSlackPendingWithoutVotes(t *testing.T, st store.Store) {
	t.Helper()
	cp, err := st.GetCheckpoint(t.Context(), "run-uuid-1")
	if err != nil || cp.Decision != store.ApprovalDecisionPending || len(cp.Approvals) != 0 {
		t.Fatalf("denied click changed approval: %+v, %v", cp, err)
	}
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
		denied                         bool
	}{
		{"foreign namespace", "foreign-secret", "ops-secret", true},
		{"run namespace", "ops-secret", "ops-secret", false},
		{"both namespaces match", "foreign-secret", "foreign-secret", false},
		{"operator secret", "global-secret", "ops-secret", false},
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
			wantDecision := store.ApprovalDecisionApproved
			if tc.denied {
				assertSlackEphemeral(t, rec, "automation run not found")
				wantDecision = store.ApprovalDecisionPending
			} else if rec.Code != http.StatusOK {
				t.Errorf("HTTP status %d, want 200: %s", rec.Code, rec.Body.String())
			}
			cp, err := st.GetCheckpoint(t.Context(), "run-uuid-1")
			if err != nil || cp.Decision != wantDecision {
				t.Errorf("checkpoint = %+v, %v, want %s", cp, err, wantDecision)
			}
		})
	}
}

func TestSlackInteractiveRequiresVerifiedIdentity(t *testing.T) {
	now := time.Date(2026, 12, 1, 15, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name, message string
		resolver      SubjectResolver
	}{
		{"missing resolver", "slack OIDC subject resolver is not configured", nil},
		{"unmapped user", "unable to map Slack user to verified OIDC subject", &StaticSubjectResolver{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			secret := []byte("example-signing-secret")
			h, st, _, _ := newTestSlackEnv(t, now, nil, secret, tc.resolver)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, makeSignedSlackRequest(t, secret, now.Unix(), User{ID: "U1"}, ActionIDApprove, "run-uuid-1"))
			assertSlackEphemeral(t, rec, tc.message)
			assertSlackPendingWithoutVotes(t, st)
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
	assertSlackEphemeral(t, rec, "user is not authorized by TrustPolicy approvers")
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

	// 1. The unauthorized approver sees an ephemeral denial and cannot vote.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, makeSignedSlackRequest(t, secret, now.Unix(), User{ID: "U_MAL", Email: "mallory@example.com"}, ActionIDApprove, "run-uuid-1"))
	assertSlackEphemeral(t, rec, "user is not authorized by TrustPolicy approvers")
	assertSlackPendingWithoutVotes(t, st)

	// 2. Same actor who triggered the run is denied when RequireDistinctApprover=true.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, makeSignedSlackRequest(t, secret, now.Unix(), User{ID: "U_REQ", Email: "requester@example.com"}, ActionIDApprove, "run-uuid-1"))
	assertSlackEphemeral(t, rec, "TrustPolicy requires an approver distinct from the triggering actor")
	assertSlackPendingWithoutVotes(t, st)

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

	// 4. A duplicate vote by Alice receives an ephemeral error.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, makeSignedSlackRequest(t, secret, now.Unix(), User{ID: "U_ALICE", Email: "alice@example.com"}, ActionIDApprove, "run-uuid-1"))
	assertSlackEphemeral(t, rec, "actor has already voted to approve this run")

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

type slackRoundTripFunc func(*http.Request) (*http.Response, error)

func (f slackRoundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestSlackInteractiveUpdatesOriginalMessage(t *testing.T) {
	for _, tc := range []struct {
		name, action, endpoint, outcome string
		votes                           int32
		wantUpdate, wantButtons         bool
	}{
		{"quorum pending", ActionIDApprove, "https://hooks.slack.com/actions/example", "1/2 quorum", 2, true, true},
		{"approved", ActionIDApprove, "https://hooks.slack.com/actions/example", "quorum met", 1, true, false},
		{"rejected", ActionIDReject, "https://hooks.slack.com/actions/example", "Rejected", 1, true, false},
		{"foreign callback", ActionIDApprove, "https://hooks.slack.com.example/actions/example", "Approved", 1, false, false},
		{"callback with userinfo", ActionIDApprove, "https://user@hooks.slack.com/actions/example", "Approved", 1, false, false},
		{"callback over HTTP", ActionIDApprove, "http://hooks.slack.com/actions/example", "Approved", 1, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Date(2026, 12, 1, 15, 0, 0, 0, time.UTC)
			secret := []byte("example-signing-secret")
			tp := &faberv1beta1.TrustPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: "governance", Namespace: "ops"},
				Spec: faberv1beta1.TrustPolicySpec{Approvers: &faberv1beta1.TrustPolicyApprovers{
					AllowedActors: []string{"oidc|alice"}, MinVotes: tc.votes,
				}},
			}
			resolver := &StaticSubjectResolver{ByUserID: map[string]SubjectMapping{
				"U1": {Subject: "oidc|alice"}, "U2": {Subject: "oidc|bob"},
			}}
			h, st, _, _ := newTestSlackEnv(t, now, tp, secret, resolver)
			called := 0
			h.responseClient.Transport = slackRoundTripFunc(func(r *http.Request) (*http.Response, error) {
				called++
				if r.Method != http.MethodPost || r.URL.String() != tc.endpoint || r.Header.Get("Content-Type") != "application/json" {
					t.Errorf("unexpected Slack update: %s %s", r.Method, r.URL)
				}
				var update struct {
					Replace bool   `json:"replace_original"`
					Text    string `json:"text"`
					Blocks  []struct {
						Type string `json:"type"`
						ID   string `json:"block_id"`
					} `json:"blocks"`
				}
				if err := json.NewDecoder(r.Body).Decode(&update); err != nil {
					t.Error(err)
				}
				if err := r.Body.Close(); err != nil {
					t.Error(err)
				}
				hasActions := false
				for _, block := range update.Blocks {
					hasActions = hasActions || block.Type == "actions"
				}
				wantBlocks := 2
				if tc.wantButtons {
					wantBlocks++
				}
				if !update.Replace || !strings.Contains(update.Text, tc.outcome) || hasActions != tc.wantButtons || len(update.Blocks) != wantBlocks {
					t.Errorf("unexpected Slack replacement: %+v", update)
				}
				// A redirect response must not trigger another request.
				return &http.Response{StatusCode: http.StatusTemporaryRedirect, Header: http.Header{"Location": {"https://example.net"}},
					Body: http.NoBody}, nil
			})
			fields := map[string]any{
				"response_url": tc.endpoint,
				"message":      json.RawMessage(`{"blocks":[{"type":"section"},{"type":"actions"},{"type":"section","block_id":"faber_approval_status"}]}`),
			}
			denied := httptest.NewRecorder()
			h.ServeHTTP(denied, makeSignedSlackRequest(t, secret, now.Unix(), User{ID: "U2"}, tc.action, "run-uuid-1", fields))
			assertSlackEphemeral(t, denied, "user is not authorized by TrustPolicy approvers")
			assertSlackPendingWithoutVotes(t, st)
			if called != 0 {
				t.Fatal("unauthorized click updated the Slack message")
			}

			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, makeSignedSlackRequest(t, secret, now.Unix(), User{ID: "U1"}, tc.action, "run-uuid-1", fields))
			if rec.Code != http.StatusOK || (called == 1) != tc.wantUpdate || called > 1 {
				t.Fatalf("HTTP %d, callback calls = %d, wanted callback: %t", rec.Code, called, tc.wantUpdate)
			}
		})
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
