package trigger

import (
	"bytes"
	"context"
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

func TestWebhookStampsGitHubReactionTargetAnnotations(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	nowFn := func() time.Time { return now }
	forgeStub := &stubPRForgeClient{
		perms: map[string]forge.CollaboratorPermission{
			"maintainer": forge.CollaboratorPermissionWrite,
		},
	}

	wh, k8sClient := setupPRWebhookTest(t, "", &faberv1beta1.PRTriggerControls{
		Settle:          &metav1.Duration{Duration: 0},
		CommentCommands: []string{"@faber review"},
	}, nowFn, forgeStub)

	// 1. issue_comment on PR -> github_issue_comment with comment.id
	recComment := postGitHubWebhook(t, wh, "issue_comment", map[string]any{
		"action": "created",
		"issue": map[string]any{
			"number":       77,
			"pull_request": map[string]any{"url": "https://api.github.com/repos/faberops/home-ops/pulls/77"},
		},
		"comment": map[string]any{
			"id":   int64(9876543210),
			"body": "@faber review",
			"user": map[string]any{"login": "maintainer"},
		},
	})
	if recComment.Code != http.StatusCreated {
		t.Fatalf("issue_comment status = %d, want 201: %s", recComment.Code, recComment.Body.String())
	}

	// 2. pull_request_review_comment -> github_pr_review_comment with comment.id
	recReviewComment := postGitHubWebhook(t, wh, "pull_request_review_comment", map[string]any{
		"action": "created",
		"pull_request": map[string]any{
			"number": 77,
			"user":   map[string]any{"login": "author"},
			"head":   map[string]any{"sha": "abc123", "ref": "feat/test"},
			"base":   map[string]any{"ref": "main"},
		},
		"comment": map[string]any{
			"id":   int64(1122334455),
			"body": "@faber review",
			"user": map[string]any{"login": "maintainer"},
		},
	})
	if recReviewComment.Code != http.StatusCreated {
		t.Fatalf("pull_request_review_comment status = %d, want 201: %s", recReviewComment.Code, recReviewComment.Body.String())
	}

	// 3. pull_request event -> github_issue with pull_request.number
	recPR := postGitHubWebhook(t, wh, "pull_request", map[string]any{
		"action": "opened",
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

	var runs faberv1beta1.AutomationRunList
	if err := k8sClient.List(context.Background(), &runs, client.InNamespace("faber")); err != nil {
		t.Fatalf("list runs: %v", err)
	}
	if len(runs.Items) != 3 {
		t.Fatalf("expected 3 runs, got %d", len(runs.Items))
	}

	gotTargets := map[string]string{}
	for _, r := range runs.Items {
		gotTargets[r.Annotations[faberv1beta1.AnnotationReactionTargetKind]] = r.Annotations[faberv1beta1.AnnotationReactionTargetID]
	}
	if gotTargets[faberv1beta1.ReactionTargetGitHubIssueComment] != "9876543210" {
		t.Errorf("issue_comment target = %q, want 9876543210", gotTargets[faberv1beta1.ReactionTargetGitHubIssueComment])
	}
	if gotTargets[faberv1beta1.ReactionTargetGitHubPRReviewComment] != "1122334455" {
		t.Errorf("pull_request_review_comment target = %q, want 1122334455", gotTargets[faberv1beta1.ReactionTargetGitHubPRReviewComment])
	}
	if gotTargets[faberv1beta1.ReactionTargetGitHubIssue] != "88" {
		t.Errorf("pull_request target = %q, want 88", gotTargets[faberv1beta1.ReactionTargetGitHubIssue])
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
