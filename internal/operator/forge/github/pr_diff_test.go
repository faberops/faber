package github

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/faberops/faber/internal/operator/forge/forgetypes"
)

func TestClient_GetPullRequestDiff(t *testing.T) {
	var gotAccept string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAccept = r.Header.Get("Accept")
		if r.URL.Path != "/repos/janpuc/home-ops/pulls/2110" {
			t.Errorf("unexpected path: %s", r.URL.Path)
		}
		w.WriteHeader(http.StatusOK)
		if _, err := w.Write([]byte("diff --git a/a.yaml b/a.yaml\n+tag: main\n")); err != nil {
			t.Errorf("write diff: %v", err)
		}
	}))
	defer srv.Close()

	c := &Client{apiBaseURL: srv.URL, httpClient: srv.Client()}
	diff, err := c.GetPullRequestDiff(context.Background(), "tok", "janpuc", "home-ops", 2110)
	if err != nil {
		t.Fatalf("GetPullRequestDiff: %v", err)
	}
	if gotAccept != "application/vnd.github.v3.diff" {
		t.Fatalf("expected v3.diff Accept header, got %q", gotAccept)
	}
	if !strings.Contains(diff, "+tag: main") {
		t.Fatalf("unexpected diff: %q", diff)
	}
}

func TestClient_CreatePullRequestReview_MultiLineSuggestion(t *testing.T) {
	var gotPayload map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&gotPayload); err != nil {
			t.Errorf("decode body: %v", err)
		}
		w.WriteHeader(http.StatusOK)
		if _, err := w.Write([]byte(`{"id":7,"html_url":"https://github.com/o/r/pull/1#pullrequestreview-7","state":"COMMENTED"}`)); err != nil {
			t.Errorf("write response: %v", err)
		}
	}))
	defer srv.Close()

	c := &Client{apiBaseURL: srv.URL, httpClient: srv.Client()}
	_, err := c.CreatePullRequestReview(context.Background(), "tok", "o", "r", forgetypes.PRReviewRequest{
		PRNumber:  1,
		CommitSHA: "abc1234",
		Event:     forgetypes.ReviewEventComment,
		Body:      "Looks good with one inline tweak",
		Comments: []forgetypes.PRReviewComment{{
			Path:       "app/helmrelease.yaml",
			StartLine:  20,
			Line:       22,
			Side:       "RIGHT",
			Body:       "Use explicit pullPolicy",
			Suggestion: "tag: main\npullPolicy: Always",
		}},
	})
	if err != nil {
		t.Fatalf("CreatePullRequestReview: %v", err)
	}
	comments, ok := gotPayload["comments"].([]any)
	if !ok || len(comments) != 1 {
		t.Fatalf("expected 1 review comment, got %#v", gotPayload["comments"])
	}
	c0, ok := comments[0].(map[string]any)
	if !ok {
		t.Fatalf("expected map comment, got %T", comments[0])
	}
	if c0["start_line"] != float64(20) || c0["line"] != float64(22) || c0["start_side"] != "RIGHT" {
		t.Fatalf("expected start_line=20, line=22, start_side=RIGHT, got %#v", c0)
	}
	body, ok := c0["body"].(string)
	if !ok || !strings.Contains(body, "```suggestion\ntag: main\npullPolicy: Always\n```") {
		t.Fatalf("missing GitHub suggestion fence in comment body: %q", body)
	}
}
