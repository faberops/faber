package github

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/faberops/faber/internal/engine/sandbox"
)

func TestGitHubStaticTokenQuickstartMode(t *testing.T) {
	const pat = "github_pat_test_token_12345"

	writeJSON := func(w http.ResponseWriter, payload any) {
		if err := json.NewEncoder(w).Encode(payload); err != nil {
			t.Errorf("encode response: %v", err)
		}
	}

	var sawAuth []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawAuth = append(sawAuth, r.Header.Get("Authorization"))
		if r.Header.Get("Authorization") != "Bearer "+pat {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repos/org/fleet/git/ref/heads/main":
			writeJSON(w, map[string]any{"object": map[string]string{"sha": "base123"}})
		case r.Method == http.MethodGet && r.URL.Path == "/repos/org/fleet/tarball/base123":
			w.WriteHeader(http.StatusOK)
			if _, err := w.Write([]byte("tarball-bytes")); err != nil {
				t.Errorf("write tarball: %v", err)
			}
		case r.Method == http.MethodGet && r.URL.Path == "/repos/org/fleet/commits":
			writeJSON(w, []any{})
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/repos/org/fleet/git/ref/heads/agent/"):
			w.WriteHeader(http.StatusNotFound)
		case r.Method == http.MethodPost && r.URL.Path == "/repos/org/fleet/git/refs":
			w.WriteHeader(http.StatusCreated)
			writeJSON(w, map[string]string{"ref": "refs/heads/agent/fix/demo"})
		case r.Method == http.MethodPost && r.URL.Path == "/graphql":
			writeJSON(w, map[string]any{
				"data": map[string]any{
					"createCommitOnBranch": map[string]any{
						"commit": map[string]any{
							"oid": "commit999",
							"url": "https://github.com/org/fleet/commit/commit999",
						},
					},
				},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/repos/org/fleet/pulls":
			writeJSON(w, []any{})
		case r.Method == http.MethodPost && r.URL.Path == "/repos/org/fleet/pulls":
			w.WriteHeader(http.StatusCreated)
			writeJSON(w, map[string]any{
				"number":   42,
				"html_url": "https://github.com/org/fleet/pull/42",
				"state":    "open",
			})
		case r.Method == http.MethodGet && r.URL.Path == "/repos/org/fleet/pulls/42/reviews":
			writeJSON(w, []any{})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client, err := NewClient(ClientConfig{
		StaticToken: pat,
		APIBaseURL:  srv.URL,
		HTTPClient:  srv.Client(),
	})
	if err != nil {
		t.Fatalf("NewClient(StaticToken): %v", err)
	}

	ctx := context.Background()
	bundle, err := client.FetchRepoBundle(ctx, "org", "fleet", "main", nil)
	if err != nil {
		t.Fatalf("FetchRepoBundle: %v", err)
	}
	if bundle.BaseCommitSHA != "base123" || string(bundle.Archive) != "tarball-bytes" {
		t.Fatalf("unexpected bundle: sha=%q archive=%q", bundle.BaseCommitSHA, string(bundle.Archive))
	}

	syncRes, err := client.SyncPullRequest(ctx, SyncPRRequest{
		Owner:         "org",
		Repo:          "fleet",
		DefaultBranch: "main",
		BranchPrefix:  "agent/",
		PolicyName:    "fix",
		DedupeKey:     "demo",
		Title:         "fix: demo change",
		Summary:       "Applied fix",
		Diff: &sandbox.DiffResult{
			Additions: []sandbox.FileChange{{Path: "apps/demo.yaml", Content: []byte("kind: ConfigMap\n")}},
		},
	})
	if err != nil {
		t.Fatalf("SyncPullRequest: %v", err)
	}
	if syncRes.Status == nil || syncRes.Status.Number != 42 || syncRes.Status.CommitSHA != "commit999" {
		t.Fatalf("unexpected syncRes: %+v", syncRes.Status)
	}

	if _, err := client.ListPullRequestReviews(ctx, "", "org", "fleet", 42); err != nil {
		t.Fatalf("ListPullRequestReviews: %v", err)
	}
	if len(sawAuth) < 6 {
		t.Fatalf("expected >= 6 authenticated requests, got %d", len(sawAuth))
	}
}
