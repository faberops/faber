package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/observability"
)

func newNotifyTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("add corev1 scheme: %v", err)
	}
	if err := faberv1beta1.AddToScheme(scheme); err != nil {
		t.Fatalf("add faberv1beta1 scheme: %v", err)
	}
	return scheme
}

func TestMatrixSinkPUTAuthTxnIDAndFormatting(t *testing.T) {
	t.Parallel()

	const (
		token  = "syt_matrix_super_secret_token_999"
		roomID = "!ops-alerts:janpuc.com"
	)

	var (
		mu       sync.Mutex
		requests []struct {
			method  string
			rawPath string
			auth    string
			body    matrixMessagePayload
		}
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read request body: %v", err)
		}
		var payload matrixMessagePayload
		if err := json.Unmarshal(raw, &payload); err != nil {
			t.Errorf("unmarshal matrix payload: %v", err)
		}
		mu.Lock()
		requests = append(requests, struct {
			method  string
			rawPath string
			auth    string
			body    matrixMessagePayload
		}{
			method:  r.Method,
			rawPath: r.URL.EscapedPath(),
			auth:    r.Header.Get("Authorization"),
			body:    payload,
		})
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
		if _, err := w.Write([]byte(`{"event_id":"$evt1"}`)); err != nil {
			t.Errorf("write matrix response: %v", err)
		}
	}))
	defer srv.Close()

	sink, err := NewMatrixSink(MatrixConfig{
		Name:          "ops-matrix",
		HomeserverURL: srv.URL,
		RoomID:        roomID,
		AccessToken:   token,
		HTTPClient:    srv.Client(),
	})
	if err != nil {
		t.Fatalf("NewMatrixSink: %v", err)
	}

	msg := Notification{
		Event:   EventWaitingApproval,
		Policy:  "flux-fixer",
		RunName: "flux-fixer-abc",
		RunID:   "run-42",
		RunURL:  BuildRunURL("https://faber.ops.example", "run-42"),
		Summary: "Diff modifies <script>alert(1)</script> deployment",
		Details: map[string]any{
			"diffSummary": "1 file(s), 4 line(s) changed",
			"expiresAt":   "2026-11-29T22:00:00Z",
		},
		Timestamp: time.Date(2026, 11, 28, 22, 0, 0, 0, time.UTC),
	}

	if err := sink.Send(context.Background(), msg); err != nil {
		t.Fatalf("first Matrix Send: %v", err)
	}
	if err := sink.Send(context.Background(), msg); err != nil {
		t.Fatalf("second Matrix Send: %v", err)
	}

	otherMsg := msg
	otherMsg.Event = EventCircuitOpen
	if err := sink.Send(context.Background(), otherMsg); err != nil {
		t.Fatalf("third Matrix Send: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(requests) != 3 {
		t.Fatalf("expected 3 Matrix requests, got %d", len(requests))
	}

	wantTxnID := MatrixTxnID(msg)
	wantPath := "/_matrix/client/v3/rooms/%21ops-alerts:janpuc.com/send/m.room.message/" + wantTxnID
	for idx := 0; idx < 2; idx++ {
		req := requests[idx]
		if req.method != http.MethodPut {
			t.Errorf("req[%d] method = %q, want PUT", idx, req.method)
		}
		if req.rawPath != wantPath {
			t.Errorf("req[%d] path = %q, want %q", idx, req.rawPath, wantPath)
		}
		if req.auth != "Bearer "+token {
			t.Errorf("req[%d] auth = %q, want Bearer token", idx, req.auth)
		}
		if req.body.MsgType != "m.notice" {
			t.Errorf("req[%d] msgtype = %q, want m.notice", idx, req.body.MsgType)
		}
		if req.body.Format != "org.matrix.custom.html" {
			t.Errorf("req[%d] format = %q, want org.matrix.custom.html", idx, req.body.Format)
		}
		if !strings.Contains(req.body.Body, "https://faber.ops.example/#/runs?run=run-42") {
			t.Errorf("plain body missing deep link: %q", req.body.Body)
		}
		if !strings.Contains(req.body.FormattedBody, `href="https://faber.ops.example/#/runs?run=run-42"`) {
			t.Errorf("formatted_body missing deep link: %q", req.body.FormattedBody)
		}
		if strings.Contains(req.body.FormattedBody, "<script>") {
			t.Errorf("formatted_body failed to escape HTML: %q", req.body.FormattedBody)
		}
	}
	if requests[2].rawPath == requests[0].rawPath {
		t.Errorf("different event produced identical txnId path %q", requests[2].rawPath)
	}
}

func TestWebhookSinkHMACAndBearer(t *testing.T) {
	t.Parallel()

	const (
		hmacSecret  = "whsec_hmac_signing_key_12345"
		bearerToken = "tok_bearer_auth_67890"
	)

	var (
		mu       sync.Mutex
		gotAuth  string
		gotSig   string
		gotBody  []byte
		gotEvent Notification
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read body: %v", err)
		}
		var n Notification
		if err := json.Unmarshal(raw, &n); err != nil {
			t.Errorf("unmarshal Notification: %v", err)
		}
		mu.Lock()
		gotAuth = r.Header.Get("Authorization")
		gotSig = r.Header.Get(SignatureHeader256)
		gotBody = raw
		gotEvent = n
		mu.Unlock()
		w.WriteHeader(http.StatusAccepted)
	}))
	defer srv.Close()

	msg := Notification{
		Event:     EventWaitingApproval,
		Policy:    "ops-hygiene",
		RunName:   "ops-hygiene-001",
		RunID:     "run-99",
		RunURL:    "https://faber.example.com/runs/run-99",
		Summary:   "Approval needed",
		Details:   map[string]any{"diffSummary": "1 file(s), 3 line(s) changed"},
		Timestamp: time.Date(2026, 11, 28, 22, 30, 0, 0, time.UTC),
	}

	hmacSink, err := NewWebhookSink(WebhookConfig{
		Name:       "ops-hmac",
		URL:        srv.URL,
		HMACSecret: hmacSecret,
		HTTPClient: srv.Client(),
	})
	if err != nil {
		t.Fatalf("NewWebhookSink hmac: %v", err)
	}
	if err := hmacSink.Send(context.Background(), msg); err != nil {
		t.Fatalf("hmac Send: %v", err)
	}

	mu.Lock()
	if gotAuth != "" {
		t.Errorf("unexpected Authorization header on HMAC sink: %q", gotAuth)
	}
	if !VerifyHMACSHA256(hmacSecret, gotBody, gotSig) {
		t.Errorf("HMAC signature verification failed: sig=%q body=%s", gotSig, string(gotBody))
	}
	if VerifyHMACSHA256("wrong-secret", gotBody, gotSig) {
		t.Errorf("HMAC verification unexpectedly succeeded with wrong secret")
	}
	if gotEvent.Event != EventWaitingApproval || gotEvent.Policy != "ops-hygiene" || gotEvent.RunID != "run-99" || gotEvent.RunURL != "https://faber.example.com/runs/run-99" {
		t.Errorf("unexpected webhook JSON payload: %+v", gotEvent)
	}
	mu.Unlock()

	bearerSink, err := NewWebhookSink(WebhookConfig{
		Name:        "ops-bearer",
		URL:         srv.URL,
		BearerToken: bearerToken,
		HTTPClient:  srv.Client(),
	})
	if err != nil {
		t.Fatalf("NewWebhookSink bearer: %v", err)
	}
	if err := bearerSink.Send(context.Background(), msg); err != nil {
		t.Fatalf("bearer Send: %v", err)
	}

	mu.Lock()
	if gotAuth != "Bearer "+bearerToken {
		t.Errorf("Authorization = %q, want Bearer token", gotAuth)
	}
	if gotSig != "" {
		t.Errorf("unexpected HMAC signature header on Bearer sink: %q", gotSig)
	}
	mu.Unlock()
}

func TestChatSinksSlackDiscordApprise(t *testing.T) {
	t.Parallel()

	var (
		mu       sync.Mutex
		payloads = map[string]map[string]string{}
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read body: %v", err)
		}
		var m map[string]string
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Errorf("unmarshal chat payload: %v", err)
		}
		mu.Lock()
		payloads[r.URL.Path] = m
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	msg := Notification{
		Event:   EventCircuitOpen,
		Policy:  "flux-fixer",
		RunName: "flux-fixer-009",
		RunID:   "run-77",
		RunURL:  "https://faber.example.com/runs/run-77",
		Summary: "Circuit breaker open after 3 consecutive failures",
		Details: map[string]any{"scope": "policy"},
	}

	for _, tc := range []struct {
		typ  SinkType
		path string
	}{
		{SinkTypeSlack, "/slack"},
		{SinkTypeDiscord, "/discord"},
		{SinkTypeApprise, "/apprise"},
	} {
		sink, err := NewChatSink(ChatConfig{
			Name:       string(tc.typ) + "-sink",
			Type:       tc.typ,
			URL:        srv.URL + tc.path,
			HTTPClient: srv.Client(),
		})
		if err != nil {
			t.Fatalf("NewChatSink(%s): %v", tc.typ, err)
		}
		if err := sink.Send(context.Background(), msg); err != nil {
			t.Fatalf("Send(%s): %v", tc.typ, err)
		}
	}

	mu.Lock()
	defer mu.Unlock()

	slackPayload := payloads["/slack"]
	if !strings.Contains(slackPayload["text"], "<https://faber.example.com/runs/run-77|Inspect run in Faber>") {
		t.Errorf("unexpected Slack payload: %+v", slackPayload)
	}

	discordPayload := payloads["/discord"]
	if !strings.Contains(discordPayload["content"], "[Inspect run in Faber](https://faber.example.com/runs/run-77)") {
		t.Errorf("unexpected Discord payload: %+v", discordPayload)
	}
	if len([]rune(discordPayload["content"])) > 2000 {
		t.Errorf("Discord content exceeded 2000 runes")
	}

	apprisePayload := payloads["/apprise"]
	if apprisePayload["format"] != "markdown" || apprisePayload["type"] != "failure" {
		t.Errorf("unexpected Apprise metadata: %+v", apprisePayload)
	}
	if !strings.Contains(apprisePayload["title"], "flux-fixer") || !strings.Contains(apprisePayload["body"], "https://faber.example.com/runs/run-77") {
		t.Errorf("unexpected Apprise title/body: %+v", apprisePayload)
	}
}

func TestRouterSecretResolutionZeroLeakageAndMetrics(t *testing.T) {
	t.Parallel()

	const (
		secretMatrixToken = "syt_DO_NOT_LEAK_MATRIX_TOKEN_XYZ"
		secretWebhookPath = "TOP_SECRET_SLACK_PATH_TOKEN_ABC"
		secretHMACKey     = "whsec_DO_NOT_LEAK_HMAC_KEY_789"
	)

	var (
		mu           sync.Mutex
		gotMatrixTok string
		gotHMACSig   string
		gotHMACBody  []byte
		failNext     bool
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read request body: %v", err)
		}
		mu.Lock()
		shouldFail := failNext
		switch {
		case strings.Contains(r.URL.Path, "/_matrix/"):
			gotMatrixTok = r.Header.Get("Authorization")
		case r.URL.Path == "/webhook":
			gotHMACSig = r.Header.Get(SignatureHeader256)
			gotHMACBody = raw
		}
		mu.Unlock()
		if shouldFail {
			w.WriteHeader(http.StatusInternalServerError)
			if _, err := w.Write([]byte("internal error")); err != nil {
				t.Errorf("write error response: %v", err)
			}
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	// Create a closed server to trigger transport-level *url.Error with secret path.
	closedSrv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	closedURL := closedSrv.URL + "/hooks/" + secretWebhookPath
	closedSrv.Close()

	k8sClient := fake.NewClientBuilder().
		WithScheme(newNotifyTestScheme(t)).
		WithObjects(
			&corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "notify-secrets", Namespace: "faber"},
				Data: map[string][]byte{
					"matrix-token": []byte(secretMatrixToken + "\n"),
					"hmac-key":     []byte(secretHMACKey),
					"slack-url":    []byte(closedURL),
				},
			},
		).
		Build()

	var logBuf bytes.Buffer
	logger := observability.NewLogger(&logBuf, slog.LevelDebug)
	metrics := observability.NewMetrics()

	router, err := NewRouter(RouterConfig{
		K8sReader:  k8sClient,
		HTTPClient: srv.Client(),
		PublicURL:  "https://faber.example.com",
		Metrics:    metrics,
		Logger:     logger,
	})
	if err != nil {
		t.Fatalf("NewRouter: %v", err)
	}

	connectors := []faberv1beta1.Connector{
		{
			ObjectMeta: metav1.ObjectMeta{Name: "ops-matrix", Namespace: "faber"},
			Spec: faberv1beta1.ConnectorSpec{
				Type:         faberv1beta1.ConnectorTypeMatrix,
				URL:          srv.URL,
				SecretRef:    &faberv1beta1.SecretKeyRef{Name: "notify-secrets", Key: "matrix-token"},
				Capabilities: []faberv1beta1.ConnectorCapability{faberv1beta1.ConnectorCapabilityNotify},
				Config: map[string]string{
					"roomId": "!ops:janpuc.com",
					"events": EventWaitingApproval,
				},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: "ops-webhook", Namespace: "faber"},
			Spec: faberv1beta1.ConnectorSpec{
				Type:         faberv1beta1.ConnectorTypeWebhook,
				URL:          srv.URL + "/webhook",
				SecretRef:    &faberv1beta1.SecretKeyRef{Name: "notify-secrets", Key: "hmac-key"},
				Capabilities: []faberv1beta1.ConnectorCapability{faberv1beta1.ConnectorCapabilityNotify},
				Config: map[string]string{
					"events": EventWaitingApproval,
				},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: "ops-slack-down", Namespace: "faber"},
			Spec: faberv1beta1.ConnectorSpec{
				Type:         faberv1beta1.ConnectorTypeSlack,
				URL:          closedURL,
				Capabilities: []faberv1beta1.ConnectorCapability{faberv1beta1.ConnectorCapabilityNotify},
				Config: map[string]string{
					"events": EventWaitingApproval,
				},
			},
		},
	}

	auto := &faberv1beta1.Automation{
		ObjectMeta: metav1.ObjectMeta{Name: "ops-hygiene", Namespace: "faber"},
		Spec: faberv1beta1.AutomationSpec{
			Notify: []faberv1beta1.LocalObjectRef{
				{Name: "ops-matrix"},
				{Name: "ops-webhook"},
				{Name: "ops-slack-down"},
			},
		},
	}

	sendErr := router.NotifyEvent(context.Background(), auto, connectors, Notification{
		Event:   EventWaitingApproval,
		RunName: "ops-hygiene-run-1",
		RunID:   "run-101",
		Summary: "Needs human approval",
	})
	if sendErr == nil {
		t.Fatalf("expected error from closed Slack endpoint")
	}

	// Verify zero secret leakage in errors and logs.
	combined := sendErr.Error() + "\n" + logBuf.String()
	for _, secret := range []string{secretMatrixToken, secretWebhookPath, secretHMACKey} {
		if strings.Contains(combined, secret) {
			t.Fatalf("secret %q leaked into error or logs:\n%s", secret, combined)
		}
	}

	mu.Lock()
	if gotMatrixTok != "Bearer "+secretMatrixToken {
		t.Errorf("matrix auth header = %q, want resolved secret", gotMatrixTok)
	}
	if !VerifyHMACSHA256(secretHMACKey, gotHMACBody, gotHMACSig) {
		t.Errorf("webhook HMAC verification failed")
	}
	mu.Unlock()

	// Verify Prometheus counters for sent and failed deliveries.
	if got := testutil.ToFloat64(metrics.NotificationsTotal.WithLabelValues("ops-hygiene", "ops-matrix", EventWaitingApproval, observability.NotificationStatusSent)); got != 1 {
		t.Errorf("ops-matrix sent count = %v, want 1", got)
	}
	if got := testutil.ToFloat64(metrics.NotificationsTotal.WithLabelValues("ops-hygiene", "ops-webhook", EventWaitingApproval, observability.NotificationStatusSent)); got != 1 {
		t.Errorf("ops-webhook sent count = %v, want 1", got)
	}
	if got := testutil.ToFloat64(metrics.NotificationsTotal.WithLabelValues("ops-hygiene", "ops-slack-down", EventWaitingApproval, observability.NotificationStatusFailed)); got != 1 {
		t.Errorf("ops-slack-down failed count = %v, want 1", got)
	}

	// Also verify HTTP 500 increments failed metric without leaking matrix token.
	mu.Lock()
	failNext = true
	mu.Unlock()
	err500 := router.NotifyRoute(context.Background(), connectors, "ops-matrix", "notify-ops", Notification{
		Policy:  "ops-hygiene",
		RunName: "ops-hygiene-run-2",
		RunID:   "run-102",
		Summary: "Route notify",
	})
	if err500 == nil {
		t.Fatalf("expected HTTP 500 error")
	}
	if strings.Contains(err500.Error(), secretMatrixToken) || strings.Contains(logBuf.String(), secretMatrixToken) {
		t.Fatalf("matrix token leaked on HTTP 500")
	}
	if got := testutil.ToFloat64(metrics.NotificationsTotal.WithLabelValues("ops-hygiene", "ops-matrix", EventNotify, observability.NotificationStatusFailed)); got != 1 {
		t.Errorf("ops-matrix notify failed count = %v, want 1", got)
	}
}

func TestRouterDefaultsAndRouteDispatch(t *testing.T) {
	t.Parallel()

	var (
		mu       sync.Mutex
		received []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		received = append(received, r.Method+" "+r.URL.Path)
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	metrics := observability.NewMetrics()
	router, err := NewRouter(RouterConfig{
		HTTPClient: srv.Client(),
		PublicURL:  "https://faber.example.com",
		Defaults: DefaultSinksConfig{
			WebhookURL:        srv.URL + "/default-hook",
			MatrixHomeserver:  srv.URL,
			MatrixRoomID:      "!alerts:janpuc.com",
			MatrixAccessToken: "syt_default_tok",
		},
		Metrics: metrics,
	})
	if err != nil {
		t.Fatalf("NewRouter: %v", err)
	}
	if !router.HasDefaultSinks() {
		t.Fatalf("expected HasDefaultSinks() == true")
	}

	// Automation without spec.notify still notifies defaults on waiting_approval.
	auto := &faberv1beta1.Automation{
		ObjectMeta: metav1.ObjectMeta{Name: "cert-watch", Namespace: "faber"},
	}
	if err := router.NotifyEvent(context.Background(), auto, nil, Notification{
		Event:   EventWaitingApproval,
		RunID:   "run-200",
		Summary: "Default alert test",
	}); err != nil {
		t.Fatalf("NotifyEvent with defaults: %v", err)
	}

	// Direct URL target on NotifyRoute works without connectors.
	if err := router.NotifyRoute(context.Background(), nil, srv.URL+"/direct", "rule-1", Notification{
		Policy:  "cert-watch",
		RunID:   "run-200",
		Summary: "Direct URL route",
	}); err != nil {
		t.Fatalf("NotifyRoute direct URL: %v", err)
	}

	// Unknown named target returns clear error and increments failed metric.
	if err := router.NotifyRoute(context.Background(), nil, "nonexistent", "rule-2", Notification{
		Policy:  "cert-watch",
		RunID:   "run-200",
		Summary: "Missing target",
	}); err == nil {
		t.Fatalf("expected error for unknown target name")
	}

	mu.Lock()
	defer mu.Unlock()
	if len(received) != 3 {
		t.Fatalf("expected 3 HTTP deliveries (default webhook, default matrix, direct route), got %d: %v", len(received), received)
	}
	if got := testutil.ToFloat64(metrics.NotificationsTotal.WithLabelValues("cert-watch", DefaultWebhookSinkName, EventWaitingApproval, observability.NotificationStatusSent)); got != 1 {
		t.Errorf("default-webhook sent = %v, want 1", got)
	}
	if got := testutil.ToFloat64(metrics.NotificationsTotal.WithLabelValues("cert-watch", DefaultMatrixSinkName, EventWaitingApproval, observability.NotificationStatusSent)); got != 1 {
		t.Errorf("default-matrix sent = %v, want 1", got)
	}
	if got := testutil.ToFloat64(metrics.NotificationsTotal.WithLabelValues("cert-watch", "nonexistent", EventNotify, observability.NotificationStatusFailed)); got != 1 {
		t.Errorf("nonexistent failed = %v, want 1", got)
	}
}

func TestRouterIgnoresNonNotifyConnectorsInEventAndDefaultRoute(t *testing.T) {
	router, err := NewRouter(RouterConfig{})
	if err != nil {
		t.Fatalf("NewRouter: %v", err)
	}
	nonNotifyConns := []faberv1beta1.Connector{
		{ObjectMeta: metav1.ObjectMeta{Name: "oci-registry-k8s", Namespace: "faber"}, Spec: faberv1beta1.ConnectorSpec{Type: faberv1beta1.ConnectorTypeOCI, URL: "https://registry.k8s.io"}},
		{ObjectMeta: metav1.ObjectMeta{Name: "prometheus", Namespace: "faber"}, Spec: faberv1beta1.ConnectorSpec{Type: faberv1beta1.ConnectorTypePrometheus, URL: "http://prom:9090"}},
		{ObjectMeta: metav1.ObjectMeta{Name: "prometheus-mcp", Namespace: "faber"}, Spec: faberv1beta1.ConnectorSpec{Type: faberv1beta1.ConnectorTypeMCP, URL: "http://prom-mcp:8080"}},
		{ObjectMeta: metav1.ObjectMeta{Name: "datasource-github-releases", Namespace: "faber"}, Spec: faberv1beta1.ConnectorSpec{Type: faberv1beta1.ConnectorTypeDatasource, URL: "https://api.github.com"}},
		{ObjectMeta: metav1.ObjectMeta{Name: "default-llm", Namespace: "faber"}, Spec: faberv1beta1.ConnectorSpec{Type: faberv1beta1.ConnectorTypeLLM, URL: "http://litellm:4000"}},
	}

	if err := router.NotifyEvent(context.Background(), nil, nonNotifyConns, Notification{
		Event:   EventWaitingApproval,
		Policy:  "gitops-dependency-upgrader",
		RunID:   "run-hitl-1",
		Summary: "Awaiting HITL approval",
	}); err != nil {
		t.Fatalf("expected non-notify connectors to be skipped without error, got: %v", err)
	}

	if err := router.NotifyRoute(context.Background(), nonNotifyConns, "", "notify-owners", Notification{
		Policy:  "gitops-dependency-upgrader",
		RunID:   "run-hitl-1",
		Summary: "Default notify fan-out",
	}); err != nil {
		t.Fatalf("expected empty-target NotifyRoute to skip non-notify connectors without error, got: %v", err)
	}
}

func TestMatrixSinkAddReaction(t *testing.T) {
	var (
		mu       sync.Mutex
		gotPaths []string
		gotKeys  []string
		gotEvIDs []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload struct {
			RelatesTo struct {
				RelType string `json:"rel_type"`
				EventID string `json:"event_id"`
				Key     string `json:"key"`
			} `json:"m.relates_to"`
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Errorf("decode matrix reaction: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if payload.RelatesTo.RelType != "m.annotation" {
			t.Errorf("rel_type = %q, want m.annotation", payload.RelatesTo.RelType)
		}
		mu.Lock()
		gotPaths = append(gotPaths, r.URL.Path)
		gotEvIDs = append(gotEvIDs, payload.RelatesTo.EventID)
		gotKeys = append(gotKeys, payload.RelatesTo.Key)
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
		if _, writeErr := w.Write([]byte(`{"event_id":"$rx1"}`)); writeErr != nil {
			t.Errorf("write response: %v", writeErr)
		}
	}))
	defer srv.Close()

	sink, err := NewMatrixSink(MatrixConfig{
		Name:          "ops-matrix",
		HomeserverURL: srv.URL,
		RoomID:        "!ops:example.com",
		AccessToken:   "syt_matrix_token",
		HTTPClient:    srv.Client(),
	})
	if err != nil {
		t.Fatalf("NewMatrixSink: %v", err)
	}

	emojis := []string{"👀", "🚀", "👍", "😕"}
	for _, emoji := range emojis {
		if err := sink.AddReaction(context.Background(), "", "$trigger-ev-1", emoji, ""); err != nil {
			t.Fatalf("AddReaction(%q): %v", emoji, err)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(gotKeys) != len(emojis) {
		t.Fatalf("expected %d reactions, got %d", len(emojis), len(gotKeys))
	}
	for i, want := range emojis {
		if !strings.Contains(gotPaths[i], "/send/m.reaction/") {
			t.Errorf("path %d = %q, want /send/m.reaction/", i, gotPaths[i])
		}
		if gotEvIDs[i] != "$trigger-ev-1" || gotKeys[i] != want {
			t.Errorf("reaction %d = (%q, %q), want ($trigger-ev-1, %q)", i, gotEvIDs[i], gotKeys[i], want)
		}
	}
}
