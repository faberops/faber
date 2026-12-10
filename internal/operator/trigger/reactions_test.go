package trigger

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/connector/slack"
	"github.com/faberops/faber/internal/operator/forge"
)

func signGitHubPayload(secret, body []byte) string {
	mac := hmac.New(sha256.New, secret)
	mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

func TestWebhookStampsGitHubReactionTargetAnnotations(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	nowFn := func() time.Time { return now }
	forgeStub := &stubPRForgeClient{
		perms: map[string]forge.CollaboratorPermission{
			"maintainer": forge.CollaboratorPermissionWrite,
		},
	}

	scheme := runtime.NewScheme()
	if err := faberv1beta1.AddToScheme(scheme); err != nil {
		t.Fatalf("AddToScheme faber: %v", err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("AddToScheme core: %v", err)
	}

	ghSecret := []byte("github-webhook-hmac-secret")
	sec := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "gh-webhook-sec", Namespace: "faber"},
		Data:       map[string][]byte{"secret": ghSecret},
	}
	ghConn := &faberv1beta1.Connector{
		ObjectMeta: metav1.ObjectMeta{Name: "github-webhook", Namespace: "faber"},
		Spec: faberv1beta1.ConnectorSpec{
			Type:      faberv1beta1.ConnectorTypeWebhook,
			SecretRef: &faberv1beta1.SecretKeyRef{Name: "gh-webhook-sec", Key: "secret"},
			Config:    map[string]string{"webhookProvider": "github"},
		},
	}
	primaryRepo := &faberv1beta1.Repository{
		ObjectMeta: metav1.ObjectMeta{Name: "home-ops", Namespace: "faber"},
		Spec: faberv1beta1.RepositorySpec{
			URL: "https://github.com/faberops/home-ops",
		},
	}
	secondaryRepo := &faberv1beta1.Repository{
		ObjectMeta: metav1.ObjectMeta{Name: "service-app", Namespace: "faber"},
		Spec: faberv1beta1.RepositorySpec{
			URL: "https://github.com/faberops/service-app",
		},
	}
	pb := &faberv1beta1.Playbook{
		ObjectMeta: metav1.ObjectMeta{Name: "pr-reviewer", Namespace: "faber"},
		Spec: faberv1beta1.PlaybookSpec{
			Prompt: "Review PR diff.",
			Triggers: []faberv1beta1.PlaybookTrigger{
				{
					Name: "github-pr",
					Webhook: &faberv1beta1.WebhookTrigger{
						Path:         "/github/pr",
						ConnectorRef: &faberv1beta1.LocalObjectRef{Name: ghConn.Name},
						PullRequest: &faberv1beta1.PRTriggerControls{
							Settle:          &metav1.Duration{Duration: 0},
							CommentCommands: []string{"@faberops-bot review"},
						},
					},
				},
			},
			Limits: &faberv1beta1.RunLimits{MaxQueuedRuns: 20},
		},
	}
	auto := &faberv1beta1.Automation{
		ObjectMeta: metav1.ObjectMeta{Name: "pr-review-auto", Namespace: "faber"},
		Spec: faberv1beta1.AutomationSpec{
			PlaybookRef:    &faberv1beta1.LocalObjectRef{Name: pb.Name},
			ConnectorRefs:  []faberv1beta1.LocalObjectRef{{Name: ghConn.Name}},
			RepositoryRefs: []faberv1beta1.LocalObjectRef{{Name: primaryRepo.Name}, {Name: secondaryRepo.Name}},
			Trust:          faberv1beta1.TrustLevelHITL,
		},
	}

	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(sec, ghConn, primaryRepo, secondaryRepo, pb, auto).Build()
	wh, err := NewWebhookHandler(WebhookHandlerConfig{
		K8sClient: k8sClient,
		Now:       nowFn,
		ForgeFactory: func(context.Context, *faberv1beta1.Repository) (forge.Client, error) {
			return forgeStub, nil
		},
	})
	if err != nil {
		t.Fatalf("NewWebhookHandler: %v", err)
	}
	wh.SyncAutomation(context.Background(), auto, pb)

	postSignedGitHub := func(eventType string, payload map[string]any) *httptest.ResponseRecorder {
		raw, err := json.Marshal(payload)
		if err != nil {
			t.Fatalf("marshal payload: %v", err)
		}
		req := httptest.NewRequest(http.MethodPost, "/webhooks/github/pr", bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-GitHub-Event", eventType)
		req.Header.Set("X-Hub-Signature-256", signGitHubPayload(ghSecret, raw))
		rec := httptest.NewRecorder()
		wh.ServeHTTP(rec, req)
		return rec
	}

	// 1. issue_comment on primary repo -> github_issue_comment with comment.id and repo=home-ops
	recComment := postSignedGitHub("issue_comment", map[string]any{
		"action":     "created",
		"repository": map[string]any{"full_name": "faberops/home-ops", "html_url": "https://github.com/faberops/home-ops"},
		"issue": map[string]any{
			"number":       77,
			"pull_request": map[string]any{"url": "https://api.github.com/repos/faberops/home-ops/pulls/77"},
		},
		"comment": map[string]any{
			"id":   int64(9876543210),
			"body": "@faberops-bot review",
			"user": map[string]any{"login": "maintainer"},
		},
	})
	if recComment.Code != http.StatusCreated {
		t.Fatalf("issue_comment status = %d, want 201: %s", recComment.Code, recComment.Body.String())
	}

	// 2. pull_request_review_comment on secondary repo -> github_pr_review_comment with repo=service-app
	recReviewComment := postSignedGitHub("pull_request_review_comment", map[string]any{
		"action":     "created",
		"repository": map[string]any{"full_name": "faberops/service-app", "html_url": "https://github.com/faberops/service-app"},
		"pull_request": map[string]any{
			"number": 77,
			"user":   map[string]any{"login": "author"},
			"head":   map[string]any{"sha": "abc123", "ref": "feat/test"},
			"base":   map[string]any{"ref": "main"},
		},
		"comment": map[string]any{
			"id":   int64(1122334455),
			"body": "@faberops-bot review",
			"user": map[string]any{"login": "maintainer"},
		},
	})
	if recReviewComment.Code != http.StatusCreated {
		t.Fatalf("pull_request_review_comment status = %d, want 201: %s", recReviewComment.Code, recReviewComment.Body.String())
	}

	// 3. pull_request event on primary repo -> github_issue with pull_request.number
	recPR := postSignedGitHub("pull_request", map[string]any{
		"action":     "opened",
		"repository": map[string]any{"full_name": "faberops/home-ops", "html_url": "https://github.com/faberops/home-ops"},
		"pull_request": map[string]any{
			"number": 88,
			"user":   map[string]any{"login": "author"},
			"head":   map[string]any{"sha": "def456", "ref": "feat/pr"},
			"base":   map[string]any{"ref": "main"},
		},
	})
	if recPR.Code != http.StatusCreated {
		t.Fatalf("pull_request status = %d, want 201: %s", recPR.Code, recPR.Body.String())
	}

	// 4. pull_request event from an unrelated repository -> NO reaction annotations stamped
	recUnrelated := postSignedGitHub("pull_request", map[string]any{
		"action":     "opened",
		"repository": map[string]any{"full_name": "otherorg/unrelated-repo", "html_url": "https://github.com/otherorg/unrelated-repo"},
		"pull_request": map[string]any{
			"number": 99,
			"user":   map[string]any{"login": "author"},
			"head":   map[string]any{"sha": "fff999", "ref": "feat/other"},
			"base":   map[string]any{"ref": "main"},
		},
	})
	if recUnrelated.Code != http.StatusCreated {
		t.Fatalf("unrelated repo pull_request status = %d, want 201: %s", recUnrelated.Code, recUnrelated.Body.String())
	}

	var runs faberv1beta1.AutomationRunList
	if err := k8sClient.List(context.Background(), &runs, client.InNamespace("faber")); err != nil {
		t.Fatalf("list runs: %v", err)
	}
	if len(runs.Items) != 4 {
		t.Fatalf("expected 4 runs, got %d", len(runs.Items))
	}

	type gotMeta struct {
		id   string
		repo string
	}
	gotTargets := map[string]gotMeta{}
	noReactionCount := 0
	for _, r := range runs.Items {
		kind := r.Annotations[faberv1beta1.AnnotationReactionTargetKind]
		if kind == "" {
			noReactionCount++
			if r.Annotations[faberv1beta1.AnnotationReactionRepository] != "" {
				t.Errorf("unexpected repository annotation on unmatched run: %+v", r.Annotations)
			}
			continue
		}
		gotTargets[kind] = gotMeta{
			id:   r.Annotations[faberv1beta1.AnnotationReactionTargetID],
			repo: r.Annotations[faberv1beta1.AnnotationReactionRepository],
		}
	}
	if noReactionCount != 1 {
		t.Fatalf("expected 1 run without reaction annotations for unrelated repo, got %d", noReactionCount)
	}
	if got := gotTargets[faberv1beta1.ReactionTargetGitHubIssueComment]; got.id != "9876543210" || got.repo != "home-ops" {
		t.Errorf("issue_comment target = %+v, want id=9876543210 repo=home-ops", got)
	}
	if got := gotTargets[faberv1beta1.ReactionTargetGitHubPRReviewComment]; got.id != "1122334455" || got.repo != "service-app" {
		t.Errorf("pull_request_review_comment target = %+v, want id=1122334455 repo=service-app", got)
	}
	if got := gotTargets[faberv1beta1.ReactionTargetGitHubIssue]; got.id != "88" || got.repo != "home-ops" {
		t.Errorf("pull_request target = %+v, want id=88 repo=home-ops", got)
	}
}

func TestGenericHMACWebhookDoesNotStampGitHubReactionTarget(t *testing.T) {
	const namespace = "faber"
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "shared-hmac", Namespace: namespace},
		Data:       map[string][]byte{"secret": []byte("test-hmac-key")},
	}
	conn := &faberv1beta1.Connector{
		ObjectMeta: metav1.ObjectMeta{Name: "generic-webhook", Namespace: namespace},
		Spec: faberv1beta1.ConnectorSpec{
			Type:      faberv1beta1.ConnectorTypeWebhook,
			SecretRef: &faberv1beta1.SecretKeyRef{Name: secret.Name, Key: "secret"},
		},
	}
	repo := &faberv1beta1.Repository{
		ObjectMeta: metav1.ObjectMeta{Name: "app", Namespace: namespace},
		Spec:       faberv1beta1.RepositorySpec{URL: "https://github.com/example/app"},
	}
	pb, auto := makeAutoAndPlaybook(namespace, "triage", []faberv1beta1.PlaybookTrigger{{
		Name: "generic",
		Webhook: &faberv1beta1.WebhookTrigger{
			Path:         "/generic",
			ConnectorRef: &faberv1beta1.LocalObjectRef{Name: conn.Name},
		},
	}}, nil)
	auto.Spec.ConnectorRefs = []faberv1beta1.LocalObjectRef{{Name: conn.Name}}
	auto.Spec.RepositoryRefs = []faberv1beta1.LocalObjectRef{{Name: repo.Name}}

	body := []byte(`{"repository":{"full_name":"example/app"},"issue":{"number":42}}`)
	signature := signGitHubPayload(secret.Data["secret"], body)
	for _, header := range []string{"X-Faber-Signature-256", "X-Hub-Signature-256"} {
		t.Run(header, func(t *testing.T) {
			k8sClient := fake.NewClientBuilder().WithScheme(newTriggerTestScheme(t)).
				WithObjects(secret, conn, repo, pb, auto).Build()
			wh, err := NewWebhookHandler(WebhookHandlerConfig{K8sClient: k8sClient})
			if err != nil {
				t.Fatal(err)
			}
			wh.SyncAutomation(t.Context(), auto, pb)

			req := httptest.NewRequest(http.MethodPost, "/webhooks/generic", bytes.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-GitHub-Event", "issues")
			req.Header.Set(header, signature)
			rec := httptest.NewRecorder()
			wh.ServeHTTP(rec, req)
			if rec.Code != http.StatusCreated {
				t.Fatalf("generic HMAC route status = %d, want 201: %s", rec.Code, rec.Body.String())
			}

			var runs faberv1beta1.AutomationRunList
			if err := k8sClient.List(t.Context(), &runs, client.InNamespace(namespace)); err != nil {
				t.Fatal(err)
			}
			if len(runs.Items) != 1 {
				t.Fatalf("got %d runs, want 1", len(runs.Items))
			}
			if ann := runs.Items[0].Annotations; len(ann) != 0 {
				t.Errorf("generic HMAC route stamped annotations: %v", ann)
			}
		})
	}
}

func TestWebhookStampsSlackReactionTargetAndVerifiesSignature(t *testing.T) {
	sch := runtime.NewScheme()
	if err := faberv1beta1.AddToScheme(sch); err != nil {
		t.Fatalf("add faber scheme: %v", err)
	}
	if err := corev1.AddToScheme(sch); err != nil {
		t.Fatalf("add core scheme: %v", err)
	}

	signingSecret := []byte("slack-signing-secret-test")
	sec := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "slack-creds", Namespace: "faber"},
		Data: map[string][]byte{
			"bot-token":     []byte("xoxb-test-token"),
			"signingSecret": signingSecret,
		},
	}
	conn := &faberv1beta1.Connector{
		ObjectMeta: metav1.ObjectMeta{Name: "ops-slack", Namespace: "faber"},
		Spec: faberv1beta1.ConnectorSpec{
			Type: faberv1beta1.ConnectorTypeSlack,
			URL:  "https://slack.com/api",
			SecretRef: &faberv1beta1.SecretKeyRef{
				Name: "slack-creds",
				Key:  "bot-token",
			},
			Capabilities: []faberv1beta1.ConnectorCapability{
				faberv1beta1.ConnectorCapabilityTrigger,
				faberv1beta1.ConnectorCapabilityNotify,
			},
		},
	}
	pb := &faberv1beta1.Playbook{
		ObjectMeta: metav1.ObjectMeta{Name: "slack-triage", Namespace: "faber"},
		Spec: faberv1beta1.PlaybookSpec{
			Triggers: []faberv1beta1.PlaybookTrigger{
				{
					Name: "slack-mention",
					Webhook: &faberv1beta1.WebhookTrigger{
						Path:         "/webhooks/slack/events",
						ConnectorRef: &faberv1beta1.LocalObjectRef{Name: "ops-slack"},
					},
				},
			},
		},
	}
	auto := &faberv1beta1.Automation{
		ObjectMeta: metav1.ObjectMeta{Name: "slack-ops", Namespace: "faber"},
		Spec: faberv1beta1.AutomationSpec{
			PlaybookRef:   &faberv1beta1.LocalObjectRef{Name: "slack-triage"},
			ConnectorRefs: []faberv1beta1.LocalObjectRef{{Name: "ops-slack"}},
		},
	}

	k8sClient := fake.NewClientBuilder().WithScheme(sch).WithObjects(sec, conn, pb, auto).Build()
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	wh, err := NewWebhookHandler(WebhookHandlerConfig{
		K8sClient: k8sClient,
		Now:       func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewWebhookHandler: %v", err)
	}
	wh.SyncAutomation(context.Background(), auto, pb)

	postSignedSlack := func(payload map[string]any) *httptest.ResponseRecorder {
		raw, err := json.Marshal(payload)
		if err != nil {
			t.Fatalf("marshal slack payload: %v", err)
		}
		ts, sig := slack.SignRequest(signingSecret, now.Unix(), raw)
		req := httptest.NewRequest(http.MethodPost, "/webhooks/slack/events", bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(slack.HeaderSlackRequestTimestamp, ts)
		req.Header.Set(slack.HeaderSlackSignature, sig)
		rec := httptest.NewRecorder()
		wh.ServeHTTP(rec, req)
		return rec
	}

	// 1. url_verification challenge succeeds with HTTP 200 and creates no run.
	recChallenge := postSignedSlack(map[string]any{
		"type":      "url_verification",
		"challenge": "challenge-token-123",
	})
	if recChallenge.Code != http.StatusOK {
		t.Fatalf("url_verification status = %d, want 200: %s", recChallenge.Code, recChallenge.Body.String())
	}
	if !bytes.Contains(recChallenge.Body.Bytes(), []byte("challenge-token-123")) {
		t.Fatalf("expected challenge in response, got %s", recChallenge.Body.String())
	}

	// 2. app_mention event creates AutomationRun with Slack reaction target annotations.
	recEvent := postSignedSlack(map[string]any{
		"type": "event_callback",
		"event": map[string]any{
			"type":    "app_mention",
			"channel": "C07OPS",
			"ts":      "1733745600.000200",
			"user":    "U12345",
			"text":    "<@UFABER> check checkout-api",
		},
	})
	if recEvent.Code != http.StatusCreated {
		t.Fatalf("slack event status = %d, want 201: %s", recEvent.Code, recEvent.Body.String())
	}

	var runs faberv1beta1.AutomationRunList
	if err := k8sClient.List(context.Background(), &runs, client.InNamespace("faber")); err != nil {
		t.Fatalf("list runs: %v", err)
	}
	if len(runs.Items) != 1 {
		t.Fatalf("expected 1 run, got %d", len(runs.Items))
	}
	ann := runs.Items[0].Annotations
	if ann[faberv1beta1.AnnotationReactionTargetKind] != faberv1beta1.ReactionTargetSlackMessage ||
		ann[faberv1beta1.AnnotationReactionTargetChannel] != "C07OPS" ||
		ann[faberv1beta1.AnnotationReactionTargetID] != "1733745600.000200" ||
		ann[faberv1beta1.AnnotationReactionConnector] != "ops-slack" {
		t.Fatalf("unexpected Slack reaction annotations: %+v", ann)
	}
}

func TestNonSlackRouteRejectsSlackSignatureAndIgnoresSpoofedReactionHeaders(t *testing.T) {
	sch := runtime.NewScheme()
	if err := faberv1beta1.AddToScheme(sch); err != nil {
		t.Fatalf("add faber scheme: %v", err)
	}
	if err := corev1.AddToScheme(sch); err != nil {
		t.Fatalf("add core scheme: %v", err)
	}

	sharedSecret := []byte("generic-webhook-bearer-secret")
	sec := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "generic-webhook-sec", Namespace: "faber"},
		Data: map[string][]byte{
			"token":         sharedSecret,
			"signingSecret": sharedSecret,
		},
	}
	conn := &faberv1beta1.Connector{
		ObjectMeta: metav1.ObjectMeta{Name: "generic-hook", Namespace: "faber"},
		Spec: faberv1beta1.ConnectorSpec{
			Type:      faberv1beta1.ConnectorTypeWebhook,
			SecretRef: &faberv1beta1.SecretKeyRef{Name: "generic-webhook-sec", Key: "token"},
		},
	}
	pb := &faberv1beta1.Playbook{
		ObjectMeta: metav1.ObjectMeta{Name: "generic-triage", Namespace: "faber"},
		Spec: faberv1beta1.PlaybookSpec{
			Triggers: []faberv1beta1.PlaybookTrigger{
				{
					Name: "generic",
					Webhook: &faberv1beta1.WebhookTrigger{
						Path:         "/webhooks/generic",
						ConnectorRef: &faberv1beta1.LocalObjectRef{Name: conn.Name},
					},
				},
			},
			Limits: &faberv1beta1.RunLimits{MaxQueuedRuns: 20},
		},
	}
	auto := &faberv1beta1.Automation{
		ObjectMeta: metav1.ObjectMeta{Name: "generic-ops", Namespace: "faber"},
		Spec: faberv1beta1.AutomationSpec{
			PlaybookRef:   &faberv1beta1.LocalObjectRef{Name: pb.Name},
			ConnectorRefs: []faberv1beta1.LocalObjectRef{{Name: conn.Name}},
		},
	}

	k8sClient := fake.NewClientBuilder().WithScheme(sch).WithObjects(sec, conn, pb, auto).Build()
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	wh, err := NewWebhookHandler(WebhookHandlerConfig{
		K8sClient: k8sClient,
		Now:       func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewWebhookHandler: %v", err)
	}
	wh.SyncAutomation(context.Background(), auto, pb)

	// 1. Sending X-Slack-Signature on a non-Slack route MUST NOT replace its configured auth.
	slackLikeBody := []byte(`{"type":"event_callback","event":{"channel":"C07OPS","ts":"1733745600.000200"}}`)
	ts, sig := slack.SignRequest(sharedSecret, now.Unix(), slackLikeBody)
	reqSlackSig := httptest.NewRequest(http.MethodPost, "/webhooks/generic", bytes.NewReader(slackLikeBody))
	reqSlackSig.Header.Set("Content-Type", "application/json")
	reqSlackSig.Header.Set(slack.HeaderSlackRequestTimestamp, ts)
	reqSlackSig.Header.Set(slack.HeaderSlackSignature, sig)
	recSlackSig := httptest.NewRecorder()
	wh.ServeHTTP(recSlackSig, reqSlackSig)
	if recSlackSig.Code != http.StatusUnauthorized {
		t.Fatalf("non-Slack route with X-Slack-Signature status = %d, want 401: %s", recSlackSig.Code, recSlackSig.Body.String())
	}

	// 2. Valid Bearer auth on the generic route succeeds, but Slack/Matrix/GitHub payload shapes
	// or spoofed headers MUST NOT stamp reaction annotations.
	spoofedBody := []byte(`{"type":"event_callback","event":{"channel":"C07OPS","ts":"1733745600.000200"},"event_id":"$ev1","room_id":"!r:example.com","issue":{"number":42}}`)
	reqBearer := httptest.NewRequest(http.MethodPost, "/webhooks/generic", bytes.NewReader(spoofedBody))
	reqBearer.Header.Set("Content-Type", "application/json")
	reqBearer.Header.Set("Authorization", "Bearer "+string(sharedSecret))
	reqBearer.Header.Set("X-GitHub-Event", "issues")
	recBearer := httptest.NewRecorder()
	wh.ServeHTTP(recBearer, reqBearer)
	if recBearer.Code != http.StatusCreated {
		t.Fatalf("generic route with Bearer auth status = %d, want 201: %s", recBearer.Code, recBearer.Body.String())
	}

	var runs faberv1beta1.AutomationRunList
	if err := k8sClient.List(context.Background(), &runs, client.InNamespace("faber")); err != nil {
		t.Fatalf("list runs: %v", err)
	}
	if len(runs.Items) != 1 {
		t.Fatalf("expected 1 run, got %d", len(runs.Items))
	}
	ann := runs.Items[0].Annotations
	if ann[faberv1beta1.AnnotationReactionTargetKind] != "" ||
		ann[faberv1beta1.AnnotationReactionTargetID] != "" ||
		ann[faberv1beta1.AnnotationReactionConnector] != "" ||
		ann[faberv1beta1.AnnotationReactionRepository] != "" {
		t.Fatalf("expected no reaction annotations on generic webhook route, got %+v", ann)
	}
}
