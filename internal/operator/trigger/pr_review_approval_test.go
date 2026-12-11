package trigger

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/operator/forge"
)

func TestWebhookPullRequestReviewApprovalRequiresGitHubSignature(t *testing.T) {
	const (
		ns             = "faber"
		path           = "/hooks/pr-review"
		signingSecret  = "unit-test-signing-secret"
		hubSignature   = "X-Hub-Signature-256"
		faberSignature = "X-Faber-Signature-256"
		payload        = `{"action":"submitted","review":{"state":"approved","commit_id":"deadbeef01","user":{"login":"reviewer"}},"pull_request":{"number":77},"repository":{"name":"example-repo","owner":{"login":"example-org"}}}`
	)
	for _, tc := range []struct {
		name          string
		connectorType faberv1beta1.ConnectorType
		provider      string
		prControls    bool
		withSecret    bool
		authHeader    string
		eventHeader   string
		want          int
	}{
		{name: "unauthenticated", want: http.StatusUnauthorized},
		{name: "PR controls without secret", connectorType: faberv1beta1.ConnectorTypeWebhook, prControls: true, want: http.StatusUnauthorized},
		{name: "bearer", connectorType: faberv1beta1.ConnectorTypeWebhook, provider: "github", withSecret: true, authHeader: "Authorization", want: http.StatusUnauthorized},
		{name: "Faber HMAC", connectorType: faberv1beta1.ConnectorTypeWebhook, prControls: true, withSecret: true, authHeader: faberSignature, want: http.StatusUnauthorized},
		{name: "unconfigured webhook", connectorType: faberv1beta1.ConnectorTypeWebhook, withSecret: true, authHeader: hubSignature, want: http.StatusUnauthorized},
		{name: "other connector", connectorType: faberv1beta1.ConnectorTypeMatrix, prControls: true, withSecret: true, authHeader: hubSignature, want: http.StatusUnauthorized},
		{name: "unsupported Gitea event", connectorType: faberv1beta1.ConnectorTypeWebhook, prControls: true, withSecret: true, authHeader: hubSignature, eventHeader: "X-Gitea-Event", want: http.StatusUnauthorized},
		{name: "configured GitHub", connectorType: faberv1beta1.ConnectorTypeWebhook, provider: "github", withSecret: true, authHeader: hubSignature, want: http.StatusOK},
		{name: "configured PR controls", connectorType: faberv1beta1.ConnectorTypeWebhook, prControls: true, withSecret: true, authHeader: hubSignature, want: http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			route := &faberv1beta1.WebhookTrigger{Path: path}
			if tc.prControls {
				route.PullRequest = &faberv1beta1.PRTriggerControls{CommitStatusContext: "faber/review"}
			}
			pb := &faberv1beta1.Playbook{
				ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "pr-change-reviewer"},
				Spec: faberv1beta1.PlaybookSpec{
					Prompt:   "Review PRs.",
					Triggers: []faberv1beta1.PlaybookTrigger{{Name: "pr-webhook", Webhook: route}},
				},
			}
			auto := &faberv1beta1.Automation{
				ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "pr-change-reviewer"},
				Spec: faberv1beta1.AutomationSpec{
					PlaybookRef: &faberv1beta1.LocalObjectRef{Name: pb.Name},
					Trust:       faberv1beta1.TrustLevelHITL,
				},
			}
			objects := []client.Object{pb, auto}
			if tc.connectorType != "" {
				conn := &faberv1beta1.Connector{
					ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "review-webhook"},
					Spec: faberv1beta1.ConnectorSpec{
						Type:   tc.connectorType,
						Config: map[string]string{"webhookProvider": tc.provider},
					},
				}
				if tc.withSecret {
					conn.Spec.SecretRef = &faberv1beta1.SecretKeyRef{Name: "webhook-secret", Key: "secret"}
					objects = append(objects, &corev1.Secret{
						ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "webhook-secret"},
						Data:       map[string][]byte{"secret": []byte(signingSecret)},
					})
				}
				route.ConnectorRef = &faberv1beta1.LocalObjectRef{Name: conn.Name}
				objects = append(objects, conn)
			}
			cl := fake.NewClientBuilder().WithScheme(newTriggerTestScheme(t)).WithObjects(objects...).Build()
			var captured []forge.PRApprovalEvent
			wh, err := NewWebhookHandler(WebhookHandlerConfig{
				K8sClient: cl,
				OnPRReviewApproval: func(_ context.Context, ev forge.PRApprovalEvent) (bool, error) {
					captured = append(captured, ev)
					return true, nil
				},
			})
			if err != nil {
				t.Fatalf("NewWebhookHandler: %v", err)
			}
			wh.SyncAutomation(t.Context(), auto, pb)

			req := httptest.NewRequest(http.MethodPost, "/webhooks"+path, strings.NewReader(payload))
			req.Header.Set("Content-Type", "application/json")
			eventHeader := tc.eventHeader
			if eventHeader == "" {
				eventHeader = "X-GitHub-Event"
			}
			req.Header.Set(eventHeader, "pull_request_review")
			switch tc.authHeader {
			case "Authorization":
				req.Header.Set(tc.authHeader, "Bearer "+signingSecret)
			case hubSignature, faberSignature:
				req.Header.Set(tc.authHeader, signGitHubPayload([]byte(signingSecret), []byte(payload)))
			}
			rec := httptest.NewRecorder()
			wh.ServeHTTP(rec, req)

			if rec.Code != tc.want {
				t.Errorf("expected HTTP %d, got %d body=%s", tc.want, rec.Code, rec.Body.String())
			}
			if tc.want == http.StatusOK {
				if len(captured) != 1 || captured[0].PRNumber != 77 || captured[0].Reviewer != "reviewer" || captured[0].HeadSHA != "deadbeef01" || captured[0].RepoOwner != "example-org" || captured[0].RepoName != "example-repo" {
					t.Errorf("unexpected captured PRApprovalEvents: %+v", captured)
				}
			} else if len(captured) != 0 {
				t.Errorf("denied delivery dispatched PRApprovalEvents: %+v", captured)
			}
			var runs faberv1beta1.AutomationRunList
			if err := cl.List(t.Context(), &runs); err != nil {
				t.Fatalf("list runs: %v", err)
			}
			if len(runs.Items) != 0 {
				t.Errorf("review delivery spawned %d runs", len(runs.Items))
			}
		})
	}
}
