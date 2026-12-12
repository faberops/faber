package github_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/faberops/faber/internal/operator/forge"
	"github.com/faberops/faber/internal/operator/forge/forgetypes"
	forgegithub "github.com/faberops/faber/internal/operator/forge/github"
)

func TestGitHubGetPRChecksStates(t *testing.T) {
	t.Parallel()

	var mode atomic.Int32 // 0=passing, 1=pending, 2=failing

	mustEncode := func(w http.ResponseWriter, v any) {
		if err := json.NewEncoder(w).Encode(v); err != nil {
			t.Errorf("encode json: %v", err)
		}
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repos/faberops/demo/commits/abc123/check-runs":
			switch mode.Load() {
			case 0:
				mustEncode(w, map[string]any{
					"check_runs": []map[string]any{
						{"name": "ci/unit", "status": "completed", "conclusion": "success", "html_url": "https://github.com/runs/1"},
					},
				})
			case 1:
				mustEncode(w, map[string]any{
					"check_runs": []map[string]any{
						{"name": "ci/unit", "status": "in_progress", "conclusion": ""},
					},
				})
			case 2:
				mustEncode(w, map[string]any{
					"check_runs": []map[string]any{
						{"name": "ci/unit", "status": "completed", "conclusion": "failure"},
					},
				})
			}
		case r.Method == http.MethodGet && r.URL.Path == "/repos/faberops/demo/commits/abc123/status":
			mustEncode(w, map[string]any{
				"state":       "success",
				"total_count": 1,
				"statuses": []map[string]any{
					{"context": "lint", "state": "success", "description": "ok"},
				},
			})
		default:
			http.Error(w, "unexpected "+r.Method+" "+r.URL.Path, http.StatusNotFound)
		}
	}))
	defer srv.Close()

	drv, err := forgegithub.New(forgegithub.Config{
		Owner:      "faberops",
		Repo:       "demo",
		Token:      "ghp-test-token",
		APIBaseURL: srv.URL,
		HTTPClient: srv.Client(),
	})
	if err != nil {
		t.Fatalf("github.New: %v", err)
	}
	var fc forge.Client = drv

	// 1. Passing
	res, err := fc.GetPRChecks(context.Background(), 42, "abc123")
	if err != nil {
		t.Fatalf("GetPRChecks passing: %v", err)
	}
	if res.State != forgetypes.PRCheckStatePassing || len(res.Checks) != 2 {
		t.Fatalf("expected passing with 2 checks, got %+v", res)
	}

	// 2. Pending
	mode.Store(1)
	res, err = fc.GetPRChecks(context.Background(), 42, "abc123")
	if err != nil {
		t.Fatalf("GetPRChecks pending: %v", err)
	}
	if res.State != forgetypes.PRCheckStatePending {
		t.Fatalf("expected pending, got %+v", res)
	}

	// 3. Failing
	mode.Store(2)
	res, err = fc.GetPRChecks(context.Background(), 42, "abc123")
	if err != nil {
		t.Fatalf("GetPRChecks failing: %v", err)
	}
	if res.State != forgetypes.PRCheckStateFailing {
		t.Fatalf("expected failing, got %+v", res)
	}
}

func TestGitHubCreateRevertPRAndIdempotency(t *testing.T) {
	t.Parallel()

	var (
		revertOpened atomic.Bool
		createCalls  atomic.Int32
		commitCalls  atomic.Int32
		lastPRBody   string
	)

	mustEncode := func(w http.ResponseWriter, v any) {
		if err := json.NewEncoder(w).Encode(v); err != nil {
			t.Errorf("encode json: %v", err)
		}
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repos/faberops/demo/pulls":
			if revertOpened.Load() {
				mustEncode(w, []map[string]any{
					{"number": 99, "html_url": "https://github.com/faberops/demo/pull/99", "state": "open"},
				})
				return
			}
			mustEncode(w, []map[string]any{})

		case r.Method == http.MethodGet && r.URL.Path == "/repos/faberops/demo/pulls/42":
			mustEncode(w, map[string]any{
				"merge_commit_sha": "merge42",
				"base":             map[string]any{"sha": "base41"},
			})

		case r.Method == http.MethodGet && r.URL.Path == "/repos/faberops/demo/commits/merge42":
			mustEncode(w, map[string]any{
				"parents": []map[string]any{{"sha": "parent41"}},
			})

		case r.Method == http.MethodGet && r.URL.Path == "/repos/faberops/demo/pulls/42/files":
			mustEncode(w, []map[string]any{
				{"filename": "apps/demo/helmrelease.yaml", "status": "modified"},
				{"filename": "apps/demo/extra.yaml", "status": "added"},
			})

		case r.Method == http.MethodGet && r.URL.Path == "/repos/faberops/demo/contents/apps/demo/helmrelease.yaml":
			w.Header().Set("Content-Type", "text/plain")
			if _, err := w.Write([]byte("tag: v1.0.0\n")); err != nil {
				t.Errorf("write raw file: %v", err)
			}

		case r.Method == http.MethodGet && r.URL.Path == "/repos/faberops/demo/git/ref/heads/main":
			mustEncode(w, map[string]any{
				"object": map[string]any{"sha": "mainhead99"},
			})

		case r.Method == http.MethodGet && r.URL.Path == "/repos/faberops/demo/git/ref/heads/faber/revert/pr-42":
			if revertOpened.Load() {
				mustEncode(w, map[string]any{
					"object": map[string]any{"sha": "revsha99"},
				})
				return
			}
			http.Error(w, "not found", http.StatusNotFound)

		case r.Method == http.MethodPost && r.URL.Path == "/repos/faberops/demo/git/refs":
			w.WriteHeader(http.StatusCreated)
			mustEncode(w, map[string]any{"ref": "refs/heads/faber/revert/pr-42"})

		case r.Method == http.MethodPost && r.URL.Path == "/graphql":
			commitCalls.Add(1)
			mustEncode(w, map[string]any{
				"data": map[string]any{
					"createCommitOnBranch": map[string]any{
						"commit": map[string]any{
							"oid": "revsha99",
							"signature": map[string]any{
								"isValid": true,
							},
						},
					},
				},
			})

		case r.Method == http.MethodPost && r.URL.Path == "/repos/faberops/demo/pulls":
			createCalls.Add(1)
			revertOpened.Store(true)
			var body struct {
				Title string `json:"title"`
				Body  string `json:"body"`
				Head  string `json:"head"`
				Base  string `json:"base"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode create PR body: %v", err)
			}
			lastPRBody = body.Body
			w.WriteHeader(http.StatusCreated)
			mustEncode(w, map[string]any{
				"number":   99,
				"html_url": "https://github.com/faberops/demo/pull/99",
			})

		default:
			http.Error(w, "unexpected "+r.Method+" "+r.URL.Path, http.StatusNotFound)
		}
	}))
	defer srv.Close()

	drv, err := forgegithub.New(forgegithub.Config{
		Owner:      "faberops",
		Repo:       "demo",
		Token:      "ghp-test-token",
		APIBaseURL: srv.URL,
		HTTPClient: srv.Client(),
	})
	if err != nil {
		t.Fatalf("github.New: %v", err)
	}

	req := forgetypes.RevertPRRequest{
		PRNumber:            42,
		Reason:              "Pod demo-0 entered CrashLoopBackOff",
		FailureLogs:         "CrashLoopBackOff: exit code 137",
		QuarantinedVersions: []string{"ghcr.io/acme/demo@1.2.4"},
		RunID:               "run-42",
		PolicyName:          "gitops-upgrades",
	}

	first, err := drv.CreateRevertPR(context.Background(), req)
	if err != nil {
		t.Fatalf("CreateRevertPR first: %v", err)
	}
	if first.Number != 99 || first.Branch != "faber/revert/pr-42" || first.Deduplicated || !first.Verified {
		t.Fatalf("unexpected first revert result: %+v", first)
	}
	if !strings.Contains(lastPRBody, "ghcr.io/acme/demo@1.2.4") || !strings.Contains(lastPRBody, "CrashLoopBackOff") {
		t.Fatalf("expected quarantine notice and failure logs in PR body, got:\n%s", lastPRBody)
	}

	// Second call must deduplicate without creating another commit or PR.
	second, err := drv.CreateRevertPR(context.Background(), req)
	if err != nil {
		t.Fatalf("CreateRevertPR second: %v", err)
	}
	if !second.Deduplicated || second.Number != 99 {
		t.Fatalf("expected deduplicated revert PR #99, got %+v", second)
	}
	if createCalls.Load() != 1 || commitCalls.Load() != 1 {
		t.Fatalf("expected exactly 1 PR creation and 1 commit, got create=%d commit=%d", createCalls.Load(), commitCalls.Load())
	}
}
