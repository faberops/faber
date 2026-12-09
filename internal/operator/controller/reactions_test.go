package controller

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/connector/slack"
	"github.com/faberops/faber/internal/engine/llm"
	"github.com/faberops/faber/internal/observability"
	"github.com/faberops/faber/internal/operator/forge"
)

func TestGitHubTriggerReactionsStartSuccessAndFailure(t *testing.T) {
	cases := []struct {
		name           string
		targetKind     string
		targetID       string
		wantForgeKind  forge.ReactionTargetKind
		wantTargetID   int64
		llmResp        *llm.Response
		llmErr         error
		withSandbox    bool
		wantPhase      faberv1beta1.RunPhase
		wantReactions  []forge.Reaction
		wantOpenedPR   bool
	}{
		{
			name:          "comment_opened_pr",
			targetKind:    faberv1beta1.ReactionTargetGitHubIssueComment,
			targetID:      "55100",
			wantForgeKind: forge.ReactionTargetIssueComment,
			wantTargetID:  55100,
			llmResp:       &llm.Response{Content: `{"action":"fix","title":"Fix","summary":"patch"}`, Usage: llm.Usage{InputTokens: 40, OutputTokens: 15}},
			withSandbox:   true,
			wantPhase:     faberv1beta1.RunPhaseSucceeded,
			wantReactions: []forge.Reaction{forge.ReactionEyes, forge.ReactionRocket},
			wantOpenedPR:  true,
		},
		{
			name:          "issue_nothing_to_change",
			targetKind:    faberv1beta1.ReactionTargetGitHubIssue,
			targetID:      "42",
			wantForgeKind: forge.ReactionTargetIssue,
			wantTargetID:  42,
			llmResp:       &llm.Response{Content: `{"action":"noop","summary":"already healthy"}`, Usage: llm.Usage{InputTokens: 30, OutputTokens: 10}},
			withSandbox:   false,
			wantPhase:     faberv1beta1.RunPhaseSucceeded,
			wantReactions: []forge.Reaction{forge.ReactionEyes, forge.ReactionThumbsUp},
			wantOpenedPR:  false,
		},
		{
			name:          "comment_failed",
			targetKind:    faberv1beta1.ReactionTargetGitHubIssueComment,
			targetID:      "55101",
			wantForgeKind: forge.ReactionTargetIssueComment,
			wantTargetID:  55101,
			llmErr:        errors.New("model backend unavailable"),
			withSandbox:   false,
			wantPhase:     faberv1beta1.RunPhaseFailed,
			wantReactions: []forge.Reaction{forge.ReactionEyes, forge.ReactionConfused},
			wantOpenedPR:  false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sc := newTestScheme(t)
			ns := "ops"
			now := time.Date(2026, 12, 9, 13, 0, 0, 0, time.UTC)
			st := newTestStore(t)

			llmConn := makeDefaultLLMConnector(ns)
			repo := makeTestRepository(ns, "home-ops")
			pb := &faberv1beta1.Playbook{
				ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "pb-rx"},
				Spec: faberv1beta1.PlaybookSpec{
					Prompt: "Investigate and fix if needed.",
					Actions: []faberv1beta1.PlaybookAction{
						{Name: "open-pr", Kind: faberv1beta1.ActionKindOpenPR, Ceiling: faberv1beta1.TrustLevelAuto},
					},
					Routes: []faberv1beta1.PlaybookRoute{
						{Name: "pr", When: `output.action == "fix"`, Action: "open-pr"},
					},
				},
				Status: faberv1beta1.PlaybookStatus{VerificationState: faberv1beta1.PlaybookVerificationVerified},
			}
			tp := &faberv1beta1.TrustPolicy{
				ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "trust-rx"},
				Spec: faberv1beta1.TrustPolicySpec{
					DefaultCeiling: faberv1beta1.TrustLevelAuto,
				},
			}
			auto := &faberv1beta1.Automation{
				ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "auto-rx"},
				Spec: faberv1beta1.AutomationSpec{
					PlaybookRef:    &faberv1beta1.LocalObjectRef{Name: pb.Name},
					RepositoryRefs: []faberv1beta1.LocalObjectRef{{Name: repo.Name}},
					Trust:          faberv1beta1.TrustLevelAuto,
				},
				Status: faberv1beta1.AutomationStatus{
					Trust: []faberv1beta1.ActionTrustStatus{{Action: "open-pr", Earned: faberv1beta1.TrustLevelAuto}},
				},
			}
			run := &faberv1beta1.AutomationRun{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: ns,
					Name:      "run-gh-" + tc.name,
					UID:       types.UID("uid-gh-" + tc.name),
					Annotations: map[string]string{
						faberv1beta1.AnnotationReactionTargetKind: tc.targetKind,
						faberv1beta1.AnnotationReactionTargetID:   tc.targetID,
					},
				},
				Spec: faberv1beta1.AutomationRunSpec{
					AutomationRef: faberv1beta1.LocalObjectRef{Name: auto.Name},
					TriggerSource: "webhook",
					DedupeKey:     "gh-" + tc.name,
				},
			}

			llmClient := &scriptLLMClient{}
			if tc.llmErr != nil {
				llmClient.err = tc.llmErr
			} else {
				llmClient.responses = []*llm.Response{tc.llmResp}
			}

			fc := &fakeForgeClient{}
			cl := newFakeClient(t, sc, makeLLMKeySecret(ns, "llm-secret"), llmConn, makeForgeSecret(ns), repo, pb, tp, auto, run)
			rec := &AutomationRunReconciler{
				Client:           cl,
				Scheme:           sc,
				Store:            st,
				Metrics:          observability.NewMetrics(),
				ForgeFactory:     func(context.Context, *faberv1beta1.Repository) (forge.Forge, error) { return fc, nil },
				LLMClientFactory: staticLLMFactory(llmClient),
				Now:              fixedClock(now),
			}
			if tc.withSandbox {
				rec.SandboxProvider = &fakeSandboxProvider{session: &fakeTier1Session{diff: validSampleDiff()}}
			} else {
				rec.SandboxProvider = &fakeSandboxProvider{session: &fakeTier1Session{}}
			}

			if _, err := rec.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: run.Name}}); err != nil {
				t.Fatalf("reconcile: %v", err)
			}

			var got faberv1beta1.AutomationRun
			if err := cl.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: run.Name}, &got); err != nil {
				t.Fatalf("get run: %v", err)
			}
			if got.Status.Phase != tc.wantPhase {
				t.Fatalf("phase = %s, want %s (err=%q)", got.Status.Phase, tc.wantPhase, got.Status.Error)
			}
			if tc.wantOpenedPR && (got.Status.PR == nil || got.Status.PR.URL == "") {
				t.Fatalf("expected PR opened, got %+v", got.Status.PR)
			}

			fc.mu.Lock()
			defer fc.mu.Unlock()
			if len(fc.commentCalls) != 0 {
				t.Fatalf("expected 0 comments posted (no working-on-it comment), got %d: %+v", len(fc.commentCalls), fc.commentCalls)
			}
			if len(fc.reactionCalls) != len(tc.wantReactions) {
				t.Fatalf("expected %d reactions %v, got %d: %+v", len(tc.wantReactions), tc.wantReactions, len(fc.reactionCalls), fc.reactionCalls)
			}
			for i, wantRx := range tc.wantReactions {
				rx := fc.reactionCalls[i]
				if rx.TargetKind != tc.wantForgeKind || rx.TargetID != tc.wantTargetID || rx.Reaction != wantRx {
					t.Errorf("reaction[%d] = %+v, want kind=%s id=%d rx=%s", i, rx, tc.wantForgeKind, tc.wantTargetID, wantRx)
				}
			}
		})
	}
}

func TestSlackTriggerReactionsStartSuccessAndFailure(t *testing.T) {
	type slackReactionCall struct {
		Channel   string
		Timestamp string
		Name      string
	}

	cases := []struct {
		name          string
		llmResp       *llm.Response
		llmErr        error
		withSandbox   bool
		wantPhase     faberv1beta1.RunPhase
		wantReactions []string
	}{
		{
			name:          "opened_pr",
			llmResp:       &llm.Response{Content: `{"action":"fix","title":"Fix","summary":"patch"}`, Usage: llm.Usage{InputTokens: 40, OutputTokens: 15}},
			withSandbox:   true,
			wantPhase:     faberv1beta1.RunPhaseSucceeded,
			wantReactions: []string{slack.ReactionEyes, slack.ReactionRocket},
		},
		{
			name:          "nothing_to_change",
			llmResp:       &llm.Response{Content: `{"action":"noop","summary":"no change needed"}`, Usage: llm.Usage{InputTokens: 30, OutputTokens: 10}},
			withSandbox:   false,
			wantPhase:     faberv1beta1.RunPhaseSucceeded,
			wantReactions: []string{slack.ReactionEyes, slack.ReactionThumbsUp},
		},
		{
			name:          "failed",
			llmErr:        errors.New("upstream error"),
			withSandbox:   false,
			wantPhase:     faberv1beta1.RunPhaseFailed,
			wantReactions: []string{slack.ReactionEyes, slack.ReactionConfused},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var (
				mu           sync.Mutex
				rxCalls      []slackReactionCall
				messageCalls int
			)
			slackSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/reactions.add" {
					if r.Header.Get("Authorization") != "Bearer xoxb-slack-rx-token" {
						t.Errorf("unexpected Slack auth header: %q", r.Header.Get("Authorization"))
					}
					var body map[string]string
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
						t.Errorf("decode Slack reaction: %v", err)
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					mu.Lock()
					rxCalls = append(rxCalls, slackReactionCall{
						Channel:   body["channel"],
						Timestamp: body["timestamp"],
						Name:      body["name"],
					})
					mu.Unlock()
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"ok":true}`))
					return
				}
				mu.Lock()
				messageCalls++
				mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"ok":true}`))
			}))
			defer slackSrv.Close()

			sc := newTestScheme(t)
			ns := "ops"
			now := time.Date(2026, 12, 9, 13, 30, 0, 0, time.UTC)
			st := newTestStore(t)

			llmConn := makeDefaultLLMConnector(ns)
			slackSec := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "slack-secret"},
				Data: map[string][]byte{
					"bot-token": []byte("xoxb-slack-rx-token"),
				},
			}
			slackConn := &faberv1beta1.Connector{
				ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "ops-slack"},
				Spec: faberv1beta1.ConnectorSpec{
					Type: faberv1beta1.ConnectorTypeSlack,
					URL:  slackSrv.URL,
					SecretRef: &faberv1beta1.SecretKeyRef{
						Name: "slack-secret",
						Key:  "bot-token",
					},
					Capabilities: []faberv1beta1.ConnectorCapability{
						faberv1beta1.ConnectorCapabilityTrigger,
						faberv1beta1.ConnectorCapabilityNotify,
					},
				},
			}
			repo := makeTestRepository(ns, "home-ops")
			pb := &faberv1beta1.Playbook{
				ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "pb-slack"},
				Spec: faberv1beta1.PlaybookSpec{
					Prompt: "Respond to Slack trigger.",
					Actions: []faberv1beta1.PlaybookAction{
						{Name: "open-pr", Kind: faberv1beta1.ActionKindOpenPR, Ceiling: faberv1beta1.TrustLevelAuto},
					},
					Routes: []faberv1beta1.PlaybookRoute{
						{Name: "pr", When: `output.action == "fix"`, Action: "open-pr"},
					},
				},
				Status: faberv1beta1.PlaybookStatus{VerificationState: faberv1beta1.PlaybookVerificationVerified},
			}
			tp := &faberv1beta1.TrustPolicy{
				ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "trust-slack"},
				Spec: faberv1beta1.TrustPolicySpec{
					DefaultCeiling: faberv1beta1.TrustLevelAuto,
				},
			}
			auto := &faberv1beta1.Automation{
				ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "auto-slack"},
				Spec: faberv1beta1.AutomationSpec{
					PlaybookRef:    &faberv1beta1.LocalObjectRef{Name: pb.Name},
					RepositoryRefs: []faberv1beta1.LocalObjectRef{{Name: repo.Name}},
					ConnectorRefs:  []faberv1beta1.LocalObjectRef{{Name: slackConn.Name}},
					Trust:          faberv1beta1.TrustLevelAuto,
				},
				Status: faberv1beta1.AutomationStatus{
					Trust: []faberv1beta1.ActionTrustStatus{{Action: "open-pr", Earned: faberv1beta1.TrustLevelAuto}},
				},
			}
			run := &faberv1beta1.AutomationRun{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: ns,
					Name:      "run-slack-" + tc.name,
					UID:       types.UID("uid-slack-" + tc.name),
					Annotations: map[string]string{
						faberv1beta1.AnnotationReactionTargetKind:    faberv1beta1.ReactionTargetSlackMessage,
						faberv1beta1.AnnotationReactionTargetChannel: "C07OPS",
						faberv1beta1.AnnotationReactionTargetID:      "1733745600.000200",
						faberv1beta1.AnnotationReactionConnector:     slackConn.Name,
					},
				},
				Spec: faberv1beta1.AutomationRunSpec{
					AutomationRef: faberv1beta1.LocalObjectRef{Name: auto.Name},
					TriggerSource: "webhook",
					DedupeKey:     "slack-" + tc.name,
				},
			}

			llmClient := &scriptLLMClient{}
			if tc.llmErr != nil {
				llmClient.err = tc.llmErr
			} else {
				llmClient.responses = []*llm.Response{tc.llmResp}
			}

			fc := &fakeForgeClient{}
			cl := newFakeClient(t, sc, makeLLMKeySecret(ns, "llm-secret"), llmConn, slackSec, slackConn, makeForgeSecret(ns), repo, pb, tp, auto, run)
			rec := &AutomationRunReconciler{
				Client:           cl,
				APIReader:        cl,
				Scheme:           sc,
				Store:            st,
				Metrics:          observability.NewMetrics(),
				HTTPClient:       slackSrv.Client(),
				ForgeFactory:     func(context.Context, *faberv1beta1.Repository) (forge.Forge, error) { return fc, nil },
				LLMClientFactory: staticLLMFactory(llmClient),
				Now:              fixedClock(now),
			}
			if tc.withSandbox {
				rec.SandboxProvider = &fakeSandboxProvider{session: &fakeTier1Session{diff: validSampleDiff()}}
			} else {
				rec.SandboxProvider = &fakeSandboxProvider{session: &fakeTier1Session{}}
			}

			if _, err := rec.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: run.Name}}); err != nil {
				t.Fatalf("reconcile: %v", err)
			}

			var got faberv1beta1.AutomationRun
			if err := cl.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: run.Name}, &got); err != nil {
				t.Fatalf("get run: %v", err)
			}
			if got.Status.Phase != tc.wantPhase {
				t.Fatalf("phase = %s, want %s (err=%q)", got.Status.Phase, tc.wantPhase, got.Status.Error)
			}

			mu.Lock()
			defer mu.Unlock()
			if messageCalls != 0 {
				t.Fatalf("expected 0 Slack message posts (no working-on-it comment), got %d", messageCalls)
			}
			if len(rxCalls) != len(tc.wantReactions) {
				t.Fatalf("expected %d Slack reactions %v, got %d: %+v", len(tc.wantReactions), tc.wantReactions, len(rxCalls), rxCalls)
			}
			for i, wantName := range tc.wantReactions {
				gotRx := rxCalls[i]
				if gotRx.Channel != "C07OPS" || gotRx.Timestamp != "1733745600.000200" || gotRx.Name != wantName {
					t.Errorf("reaction[%d] = %+v, want channel=C07OPS ts=1733745600.000200 name=%s", i, gotRx, wantName)
				}
			}
		})
	}
}

func TestMatrixTriggerReactions(t *testing.T) {
	var (
		mu         sync.Mutex
		gotKeys    []string
		gotMsgs    int
	)
	matrixSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/send/m.reaction/") {
			var payload struct {
				RelatesTo struct {
					Key string `json:"key"`
				} `json:"m.relates_to"`
			}
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				t.Errorf("decode matrix reaction: %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			mu.Lock()
			gotKeys = append(gotKeys, payload.RelatesTo.Key)
			mu.Unlock()
		} else {
			mu.Lock()
			gotMsgs++
			mu.Unlock()
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"event_id":"$rx"}`))
	}))
	defer matrixSrv.Close()

	sc := newTestScheme(t)
	ns := "ops"
	now := time.Date(2026, 12, 9, 14, 0, 0, 0, time.UTC)
	st := newTestStore(t)

	llmConn := makeDefaultLLMConnector(ns)
	matrixSec := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "matrix-secret"},
		Data:       map[string][]byte{"token": []byte("syt_matrix_test")},
	}
	matrixConn := &faberv1beta1.Connector{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "ops-matrix"},
		Spec: faberv1beta1.ConnectorSpec{
			Type:      faberv1beta1.ConnectorTypeMatrix,
			URL:       matrixSrv.URL,
			SecretRef: &faberv1beta1.SecretKeyRef{Name: "matrix-secret", Key: "token"},
			Config:    map[string]string{"roomId": "!ops:example.com"},
		},
	}
	pb := &faberv1beta1.Playbook{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "pb-matrix"},
		Spec:       faberv1beta1.PlaybookSpec{Prompt: "Check cluster."},
	}
	auto := &faberv1beta1.Automation{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "auto-matrix"},
		Spec: faberv1beta1.AutomationSpec{
			PlaybookRef:   &faberv1beta1.LocalObjectRef{Name: pb.Name},
			ConnectorRefs: []faberv1beta1.LocalObjectRef{{Name: matrixConn.Name}},
			Trust:         faberv1beta1.TrustLevelObserve,
		},
	}
	run := &faberv1beta1.AutomationRun{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: ns,
			Name:      "run-matrix-noop",
			UID:       types.UID("uid-matrix-noop"),
			Annotations: map[string]string{
				faberv1beta1.AnnotationReactionTargetKind:    faberv1beta1.ReactionTargetMatrixEvent,
				faberv1beta1.AnnotationReactionTargetChannel: "!ops:example.com",
				faberv1beta1.AnnotationReactionTargetID:      "$trigger-ev-1",
				faberv1beta1.AnnotationReactionConnector:     matrixConn.Name,
			},
		},
		Spec: faberv1beta1.AutomationRunSpec{
			AutomationRef: faberv1beta1.LocalObjectRef{Name: auto.Name},
			TriggerSource: "webhook",
			DedupeKey:     "matrix-noop",
		},
	}

	llmClient := &scriptLLMClient{
		responses: []*llm.Response{
			{Content: `{"action":"noop","summary":"healthy"}`, Usage: llm.Usage{InputTokens: 20, OutputTokens: 10}},
		},
	}
	cl := newFakeClient(t, sc, makeLLMKeySecret(ns, "llm-secret"), llmConn, matrixSec, matrixConn, pb, auto, run)
	rec := &AutomationRunReconciler{
		Client:           cl,
		APIReader:        cl,
		Scheme:           sc,
		Store:            st,
		Metrics:          observability.NewMetrics(),
		HTTPClient:       matrixSrv.Client(),
		LLMClientFactory: staticLLMFactory(llmClient),
		Now:              fixedClock(now),
	}

	if _, err := rec.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: run.Name}}); err != nil {
		t.Fatalf("reconcile: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if gotMsgs != 0 {
		t.Fatalf("expected 0 Matrix message posts, got %d", gotMsgs)
	}
	want := []string{"👀", "👍"}
	if len(gotKeys) != len(want) || gotKeys[0] != want[0] || gotKeys[1] != want[1] {
		t.Fatalf("Matrix reactions = %v, want %v", gotKeys, want)
	}
}
