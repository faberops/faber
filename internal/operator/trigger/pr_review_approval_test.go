package trigger

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/operator/forge"
)

func TestWebhookPullRequestReviewApprovalDispatchesCallback(t *testing.T) {
	sc := newTriggerTestScheme(t)
	ns := "faber"
	pb := &faberv1beta1.Playbook{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "pr-change-reviewer"},
		Spec: faberv1beta1.PlaybookSpec{
			Prompt: "Review PRs.",
			Triggers: []faberv1beta1.PlaybookTrigger{
				{
					Name: "pr-webhook",
					Webhook: &faberv1beta1.WebhookTrigger{
						Path: "/hooks/pr-review",
						PullRequest: &faberv1beta1.PRTriggerControls{
							CommitStatusContext: "faber/review",
						},
					},
				},
			},
		},
	}
	auto := &faberv1beta1.Automation{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "pr-change-reviewer"},
		Spec: faberv1beta1.AutomationSpec{
			PlaybookRef: &faberv1beta1.LocalObjectRef{Name: pb.Name},
			Trust:       faberv1beta1.TrustLevelHITL,
		},
	}

	cl := fake.NewClientBuilder().WithScheme(sc).WithObjects(pb, auto).Build()

	var captured forge.PRApprovalEvent
	wh, err := NewWebhookHandler(WebhookHandlerConfig{
		K8sClient: cl,
		OnPRReviewApproval: func(_ context.Context, ev forge.PRApprovalEvent) (bool, error) {
			captured = ev
			return true, nil
		},
	})
	if err != nil {
		t.Fatalf("NewWebhookHandler: %v", err)
	}
	wh.SyncAutomation(context.Background(), auto, pb)

	payload, err := json.Marshal(map[string]any{
		"action": "submitted",
		"review": map[string]any{
			"state":     "approved",
			"commit_id": "deadbeef01",
			"body":      "ship it",
			"user":      map[string]any{"login": "janpuc"},
		},
		"pull_request": map[string]any{
			"number": 77,
			"head":   map[string]any{"sha": "deadbeef01"},
		},
		"repository": map[string]any{
			"name":  "home-ops",
			"owner": map[string]any{"login": "janpuc"},
		},
	})
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, "/webhooks/hooks/pr-review", bytes.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-GitHub-Event", "pull_request_review")
	rec := httptest.NewRecorder()
	wh.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 OK, got %d body=%s", rec.Code, rec.Body.String())
	}
	if captured.PRNumber != 77 || captured.Reviewer != "janpuc" || captured.HeadSHA != "deadbeef01" || captured.RepoOwner != "janpuc" || captured.RepoName != "home-ops" {
		t.Fatalf("unexpected captured PRApprovalEvent: %+v", captured)
	}

	var runs faberv1beta1.AutomationRunList
	if err := cl.List(context.Background(), &runs); err != nil {
		t.Fatalf("list runs: %v", err)
	}
	if len(runs.Items) != 0 {
		t.Fatalf("expected pull_request_review approval NOT to spawn pr-change-reviewer run, got %d runs", len(runs.Items))
	}
}
