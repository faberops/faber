package gitea_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	faberv1alpha1 "github.com/faberops/faber/api/v1alpha1"
	"github.com/faberops/faber/internal/engine/sandbox"
	"github.com/faberops/faber/internal/observability"
	"github.com/faberops/faber/internal/operator/forge"
	forgegitea "github.com/faberops/faber/internal/operator/forge/gitea"
)

func makeTarGz(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for name, content := range files {
		hdr := &tar.Header{
			Name: name,
			Mode: 0o644,
			Size: int64(len(content)),
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatalf("write tar header: %v", err)
		}
		if _, err := tw.Write([]byte(content)); err != nil {
			t.Fatalf("write tar body: %v", err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("close tar: %v", err)
	}
	if err := gz.Close(); err != nil {
		t.Fatalf("close gzip: %v", err)
	}
	return buf.Bytes()
}

func writeJSONResp(t *testing.T, w http.ResponseWriter, v any) {
	t.Helper()
	if err := json.NewEncoder(w).Encode(v); err != nil {
		t.Errorf("encode json: %v", err)
	}
}

func writeRawResp(t *testing.T, w http.ResponseWriter, data []byte) {
	t.Helper()
	if _, err := w.Write(data); err != nil {
		t.Errorf("write body: %v", err)
	}
}

func TestGiteaAndForgejoDriverLifecycle(t *testing.T) {
	t.Parallel()

	const secretToken = "forgejo-pat-super-secret-999"
	archiveBytes := makeTarGz(t, map[string]string{
		"home-ops/kubernetes/apps/app/values.yaml": "replicas: 1\n",
	})

	var (
		mu             sync.Mutex
		branches       = map[string]string{"main": "base-sha-000"}
		files          = map[string]map[string]string{"main": {"kubernetes/apps/app/values.yaml": "blob-1", "kubernetes/apps/app/old.yaml": "blob-old"}}
		batchCommits   []map[string]any
		prCreateCalls  []map[string]any
		prUpdateCalls  []map[string]any
		labelIDCalls   [][]int64
		commentCalls   []string
		openPRs        = map[string]map[string]any{}
		prState        = "open"
		closePatchHits int
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()

		if got := r.Header.Get("Authorization"); got != "token "+secretToken {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}

		const prefix = "/api/v1/repos/infra/home-ops"
		if !strings.HasPrefix(r.URL.Path, prefix) {
			http.Error(w, "unexpected path: "+r.URL.Path, http.StatusNotFound)
			return
		}
		sub := strings.TrimPrefix(r.URL.Path, prefix)

		switch {
		case r.Method == http.MethodGet && strings.HasPrefix(sub, "/branches/"):
			br := strings.TrimPrefix(sub, "/branches/")
			sha, ok := branches[br]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			writeJSONResp(t, w, map[string]any{
				"name":   br,
				"commit": map[string]string{"id": sha},
			})

		case r.Method == http.MethodPost && sub == "/branches":
			var body struct {
				NewBranchName string `json:"new_branch_name"`
				OldBranchName string `json:"old_branch_name"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			branches[body.NewBranchName] = branches[body.OldBranchName]
			copied := make(map[string]string)
			for k, v := range files[body.OldBranchName] {
				copied[k] = v
			}
			files[body.NewBranchName] = copied
			w.WriteHeader(http.StatusCreated)
			writeJSONResp(t, w, map[string]any{"name": body.NewBranchName})

		case r.Method == http.MethodGet && strings.HasPrefix(sub, "/archive/"):
			w.Header().Set("Content-Type", "application/gzip")
			writeRawResp(t, w, archiveBytes)

		case r.Method == http.MethodGet && sub == "/commits":
			writeJSONResp(t, w, []map[string]any{
				{
					"sha": "base-sha-000",
					"commit": map[string]any{
						"message": "chore: initial app",
						"author": map[string]string{
							"name":  "Jan",
							"email": "jan@example.com",
							"date":  "2026-11-28T09:00:00Z",
						},
					},
				},
			})

		case r.Method == http.MethodGet && strings.HasPrefix(sub, "/contents/"):
			fp := strings.TrimPrefix(sub, "/contents/")
			ref := r.URL.Query().Get("ref")
			sha, ok := files[ref][fp]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			writeJSONResp(t, w, map[string]any{"sha": sha})

		case r.Method == http.MethodPost && sub == "/contents":
			var payload map[string]any
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			batchCommits = append(batchCommits, payload)
			br, ok := payload["branch"].(string)
			if !ok {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if files[br] == nil {
				files[br] = map[string]string{}
			}
			if rawFiles, ok := payload["files"].([]any); ok {
				for _, rf := range rawFiles {
					fo, foOK := rf.(map[string]any)
					if !foOK {
						continue
					}
					fp, fpOK := fo["path"].(string)
					if !fpOK {
						continue
					}
					switch fo["operation"] {
					case "create", "update":
						files[br][fp] = "blob-new"
					case "delete":
						delete(files[br], fp)
					}
				}
			}
			newSHA := "gitea-sha-1"
			if len(batchCommits) > 1 {
				newSHA = "gitea-sha-2"
			}
			branches[br] = newSHA
			w.WriteHeader(http.StatusCreated)
			writeJSONResp(t, w, map[string]any{
				"commit": map[string]string{"sha": newSHA},
			})

		case r.Method == http.MethodGet && sub == "/pulls":
			var list []map[string]any
			for _, pr := range openPRs {
				list = append(list, pr)
			}
			writeJSONResp(t, w, list)

		case r.Method == http.MethodPost && sub == "/pulls":
			var payload map[string]any
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			prCreateCalls = append(prCreateCalls, payload)
			head, okHead := payload["head"].(string)
			base, okBase := payload["base"].(string)
			if !okHead || !okBase {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			pr := map[string]any{
				"number":   17,
				"html_url": "https://code.example.org/infra/home-ops/pulls/17",
				"state":    "open",
				"head":     map[string]string{"ref": head, "sha": branches[head]},
				"base":     map[string]string{"ref": base},
			}
			openPRs[head] = pr
			w.WriteHeader(http.StatusCreated)
			writeJSONResp(t, w, pr)

		case r.Method == http.MethodPatch && sub == "/pulls/17":
			var payload map[string]any
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if payload["state"] == "closed" {
				prState = "closed"
				closePatchHits++
				writeJSONResp(t, w, map[string]any{
					"number":   17,
					"html_url": "https://code.example.org/infra/home-ops/pulls/17",
					"state":    "closed",
				})
				return
			}
			prUpdateCalls = append(prUpdateCalls, payload)
			writeJSONResp(t, w, map[string]any{
				"number":   17,
				"html_url": "https://code.example.org/infra/home-ops/pulls/17",
				"state":    "open",
			})

		case r.Method == http.MethodGet && sub == "/labels":
			writeJSONResp(t, w, []map[string]any{
				{"id": 10, "name": "type/automation"},
				{"id": 11, "name": "faber"},
			})

		case r.Method == http.MethodPost && sub == "/issues/17/labels":
			var body struct {
				Labels []int64 `json:"labels"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			labelIDCalls = append(labelIDCalls, body.Labels)
			writeJSONResp(t, w, []map[string]any{})

		case r.Method == http.MethodGet && sub == "/pulls/17":
			writeJSONResp(t, w, map[string]any{
				"number":   17,
				"state":    prState,
				"merged":   false,
				"html_url": "https://code.example.org/infra/home-ops/pulls/17",
				"head": map[string]string{
					"sha": "gitea-sha-2",
					"ref": "agent/ops-hygiene/app-config",
				},
			})

		case r.Method == http.MethodGet && sub == "/pulls/17/reviews":
			writeJSONResp(t, w, []map[string]any{
				{
					"id":             501,
					"user":           map[string]string{"login": "jan"},
					"state":          "REQUEST_CHANGES",
					"body":           "Tighten CPU request",
					"submitted_at":   "2026-11-28T12:00:00Z",
					"commit_id":      "gitea-sha-2",
					"comments_count": 1,
				},
				{
					"id":           502,
					"user":         map[string]string{"login": "old"},
					"state":        "REQUEST_CHANGES",
					"body":         "Old dismissed review",
					"dismissed":    true,
					"submitted_at": "2026-11-28T11:00:00Z",
					"commit_id":    "gitea-sha-1",
				},
			})

		case r.Method == http.MethodGet && sub == "/pulls/17/reviews/501/comments":
			writeJSONResp(t, w, []map[string]any{
				{
					"id":                     801,
					"pull_request_review_id": 501,
					"user":                   map[string]string{"login": "jan"},
					"path":                   "kubernetes/apps/app/values.yaml",
					"position":               7,
					"body":                   "Set cpu: 50m",
					"commit_id":              "gitea-sha-2",
					"created_at":             "2026-11-28T12:00:00Z",
				},
			})

		case r.Method == http.MethodPost && sub == "/issues/17/comments":
			var body struct {
				Body string `json:"body"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			commentCalls = append(commentCalls, body.Body)
			w.WriteHeader(http.StatusCreated)
			writeJSONResp(t, w, map[string]any{"id": 999})

		default:
			http.Error(w, "unhandled route: "+r.Method+" "+sub, http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	drv, err := forgegitea.New(forgegitea.Config{
		Provider:      faberv1alpha1.ForgeProviderForgejo,
		BaseURL:       srv.URL,
		Owner:         "infra",
		Repo:          "home-ops",
		DefaultBranch: "main",
		BranchPrefix:  "agent/",
		Token:         secretToken,
		HTTPClient:    srv.Client(),
	})
	if err != nil {
		t.Fatalf("gitea.New: %v", err)
	}
	if drv.Provider() != faberv1alpha1.ForgeProviderForgejo {
		t.Fatalf("Provider() = %q, want forgejo", drv.Provider())
	}

	var f forge.Forge = drv
	ctx := context.Background()

	// 1. Bundle fetch.
	bundle, err := f.FetchRepoBundle(ctx, "", []string{"kubernetes/apps/app/values.yaml"})
	if err != nil {
		t.Fatalf("FetchRepoBundle: %v", err)
	}
	if bundle.BaseCommitSHA != "base-sha-000" || len(bundle.Archive) == 0 || len(bundle.RecentCommits) != 1 {
		t.Fatalf("unexpected bundle: sha=%q archive=%d commits=%d", bundle.BaseCommitSHA, len(bundle.Archive), len(bundle.RecentCommits))
	}

	// 2. First SyncPullRequest: creates branch, batch commits create/update/delete, opens draft PR with labels.
	res1, err := f.SyncPullRequest(ctx, forge.SyncPRRequest{
		PolicyName: "ops-hygiene",
		DedupeKey:  "app-config",
		RunID:      "run-1",
		Draft:      true,
		Labels:     []string{"type/automation", "faber"},
		Title:      "chore(app): tune values",
		Diff: &sandbox.DiffResult{
			Additions: []sandbox.FileChange{
				{Path: "kubernetes/apps/app/values.yaml", Content: []byte("replicas: 2\n")},
				{Path: "kubernetes/apps/app/extra.yaml", Content: []byte("enabled: true\n"), IsNew: true},
			},
			Deletions: []sandbox.FileChange{
				{Path: "kubernetes/apps/app/old.yaml"},
			},
		},
	})
	if err != nil {
		t.Fatalf("SyncPullRequest #1: %v", err)
	}
	if res1.Action != observability.PRActionOpened || res1.Status.Number != 17 || res1.Status.CommitSHA != "gitea-sha-1" {
		t.Fatalf("unexpected SyncPullRequest #1 result: %+v", res1)
	}
	mu.Lock()
	if len(batchCommits) != 1 {
		t.Fatalf("expected 1 batch commit, got %d", len(batchCommits))
	}
	if prCreateCalls[0]["title"] != "WIP: chore(app): tune values" {
		t.Fatalf("draft PR title = %q", prCreateCalls[0]["title"])
	}
	if len(labelIDCalls) != 1 || len(labelIDCalls[0]) != 2 || labelIDCalls[0][0] != 10 || labelIDCalls[0][1] != 11 {
		t.Fatalf("unexpected label IDs: %+v", labelIDCalls)
	}
	mu.Unlock()

	// 3. Second SyncPullRequest: idempotently updates PR #17.
	res2, err := f.SyncPullRequest(ctx, forge.SyncPRRequest{
		PolicyName: "ops-hygiene",
		DedupeKey:  "app-config",
		RunID:      "run-2",
		Title:      "chore(app): tighten cpu",
		Diff: &sandbox.DiffResult{
			Additions: []sandbox.FileChange{
				{Path: "kubernetes/apps/app/values.yaml", Content: []byte("replicas: 2\ncpu: 50m\n")},
			},
		},
	})
	if err != nil {
		t.Fatalf("SyncPullRequest #2: %v", err)
	}
	if res2.Action != observability.PRActionUpdated || res2.Status.Number != 17 || res2.Status.CommitSHA != "gitea-sha-2" {
		t.Fatalf("unexpected SyncPullRequest #2 result: %+v", res2)
	}
	mu.Lock()
	if len(prCreateCalls) != 1 || len(prUpdateCalls) != 1 {
		t.Fatalf("expected 1 create + 1 update, got creates=%d updates=%d", len(prCreateCalls), len(prUpdateCalls))
	}
	mu.Unlock()

	// 4. GetPullRequestInfo, ListPullRequestReviews (REQUEST_CHANGES -> CHANGES_REQUESTED) and inline comments.
	info, err := f.GetPullRequestInfo(ctx, 17)
	if err != nil {
		t.Fatalf("GetPullRequestInfo: %v", err)
	}
	if info.State != faberv1alpha1.PullRequestStateOpen || info.HeadSHA != "gitea-sha-2" {
		t.Fatalf("unexpected PR info: %+v", info)
	}

	reviews, err := f.ListPullRequestReviews(ctx, 17)
	if err != nil {
		t.Fatalf("ListPullRequestReviews: %v", err)
	}
	if len(reviews) != 2 || reviews[0].State != "CHANGES_REQUESTED" || reviews[1].State != "DISMISSED" {
		t.Fatalf("unexpected normalized reviews: %+v", reviews)
	}

	comments, err := f.ListPullRequestReviewComments(ctx, 17)
	if err != nil {
		t.Fatalf("ListPullRequestReviewComments: %v", err)
	}
	if len(comments) != 1 || comments[0].CommentID != 801 || comments[0].Path != "kubernetes/apps/app/values.yaml" || comments[0].Line != 7 {
		t.Fatalf("unexpected review comments: %+v", comments)
	}

	// 5. ClosePullRequestWithComment.
	if err := f.ClosePullRequestWithComment(ctx, 17, "Closing stale PR."); err != nil {
		t.Fatalf("ClosePullRequestWithComment: %v", err)
	}
	closedInfo, err := f.GetPullRequestInfo(ctx, 17)
	if err != nil {
		t.Fatalf("GetPullRequestInfo after close: %v", err)
	}
	if closedInfo.State != faberv1alpha1.PullRequestStateClosed {
		t.Fatalf("state after close = %q, want closed", closedInfo.State)
	}
	mu.Lock()
	if len(commentCalls) != 1 || commentCalls[0] != "Closing stale PR." || closePatchHits != 1 {
		t.Fatalf("unexpected close calls: comments=%v patches=%d", commentCalls, closePatchHits)
	}
	mu.Unlock()
}

func TestGiteaDriverSequentialContentsFallback(t *testing.T) {
	t.Parallel()

	var (
		mu          sync.Mutex
		fileMethods []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		sub := strings.TrimPrefix(r.URL.Path, "/api/v1/repos/o/r")
		switch {
		case r.Method == http.MethodGet && sub == "/branches/main":
			writeJSONResp(t, w, map[string]any{"commit": map[string]string{"id": "base-1"}})
		case r.Method == http.MethodGet && strings.HasPrefix(sub, "/branches/agent/"):
			w.WriteHeader(http.StatusNotFound)
		case r.Method == http.MethodPost && sub == "/branches":
			w.WriteHeader(http.StatusCreated)
			writeJSONResp(t, w, map[string]any{"name": "agent/pol/key"})
		case r.Method == http.MethodGet && strings.HasPrefix(sub, "/contents/"):
			if strings.HasSuffix(sub, "/existing.yaml") {
				writeJSONResp(t, w, map[string]string{"sha": "old-blob"})
				return
			}
			w.WriteHeader(http.StatusNotFound)
		case r.Method == http.MethodPost && sub == "/contents":
			w.WriteHeader(http.StatusMethodNotAllowed)
		case strings.HasPrefix(sub, "/contents/"):
			fileMethods = append(fileMethods, r.Method+" "+strings.TrimPrefix(sub, "/contents/"))
			w.WriteHeader(http.StatusCreated)
			writeJSONResp(t, w, map[string]any{"commit": map[string]string{"sha": "seq-sha-9"}})
		case r.Method == http.MethodGet && sub == "/pulls":
			writeJSONResp(t, w, []any{})
		case r.Method == http.MethodPost && sub == "/pulls":
			w.WriteHeader(http.StatusCreated)
			writeJSONResp(t, w, map[string]any{"number": 3, "html_url": "https://git.local/o/r/pulls/3"})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	drv, err := forgegitea.New(forgegitea.Config{
		Provider:   faberv1alpha1.ForgeProviderGitea,
		BaseURL:    srv.URL,
		Owner:      "o",
		Repo:       "r",
		Token:      "tok",
		HTTPClient: srv.Client(),
	})
	if err != nil {
		t.Fatalf("gitea.New: %v", err)
	}

	res, err := drv.SyncPullRequest(context.Background(), forge.SyncPRRequest{
		PolicyName: "pol",
		DedupeKey:  "key",
		Diff: &sandbox.DiffResult{
			Additions: []sandbox.FileChange{
				{Path: "existing.yaml", Content: []byte("a: 1\n")},
				{Path: "new.yaml", Content: []byte("b: 2\n"), IsNew: true},
			},
		},
	})
	if err != nil {
		t.Fatalf("SyncPullRequest fallback: %v", err)
	}
	if res.Status.CommitSHA != "seq-sha-9" || res.Status.Number != 3 {
		t.Fatalf("unexpected fallback result: %+v", res)
	}
	mu.Lock()
	if len(fileMethods) != 2 || fileMethods[0] != "PUT existing.yaml" || fileMethods[1] != "POST new.yaml" {
		t.Fatalf("unexpected sequential file operations: %v", fileMethods)
	}
	mu.Unlock()
}

type failingRoundTripper struct {
	err error
}

func (f failingRoundTripper) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, f.err
}

func TestGiteaDriverTokenRedaction(t *testing.T) {
	t.Parallel()

	const secret = "gitea-token-do-not-leak-98765"
	drv, err := forgegitea.New(forgegitea.Config{
		Provider: faberv1alpha1.ForgeProviderForgejo,
		BaseURL:  "https://code.example.org",
		Owner:    "infra",
		Repo:     "home-ops",
		Token:    secret,
		HTTPClient: &http.Client{
			Transport: failingRoundTripper{
				err: errors.New("connection reset for Authorization: token " + secret),
			},
		},
	})
	if err != nil {
		t.Fatalf("gitea.New: %v", err)
	}

	_, err = drv.GetPullRequestInfo(context.Background(), 5)
	if err == nil {
		t.Fatal("expected error from failing transport")
	}
	if strings.Contains(err.Error(), secret) {
		t.Fatalf("error leaked secret token: %q", err.Error())
	}
	if !strings.Contains(err.Error(), "[REDACTED]") {
		t.Fatalf("expected [REDACTED] marker in error, got %q", err.Error())
	}
}

func TestGiteaAndForgejoAttributionCommitAndPRBody(t *testing.T) {
	t.Parallel()

	for _, provider := range []faberv1alpha1.ForgeProvider{faberv1alpha1.ForgeProviderGitea, faberv1alpha1.ForgeProviderForgejo} {
		t.Run(string(provider), func(t *testing.T) {
			t.Parallel()

			var (
				mu             sync.Mutex
				commitMessages []string
				prBodies       []string
			)

			writeRaw := func(w http.ResponseWriter, body string) {
				if _, err := w.Write([]byte(body)); err != nil {
					t.Errorf("write response: %v", err)
				}
			}

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/branches/"):
					writeRaw(w, `{"name":"branch","commit":{"id":"base123"}}`)
				case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/contents/"):
					writeRaw(w, `{"sha":"file-sha-1"}`)
				case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/contents"):
					var body struct {
						Message string `json:"message"`
					}
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					mu.Lock()
					commitMessages = append(commitMessages, body.Message)
					mu.Unlock()
					w.WriteHeader(http.StatusCreated)
					writeRaw(w, `{"commit":{"sha":"commit-gitea-1"}}`)
				case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/pulls"):
					writeRaw(w, `[]`)
				case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/pulls"):
					var body struct {
						Body string `json:"body"`
					}
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					mu.Lock()
					prBodies = append(prBodies, body.Body)
					mu.Unlock()
					w.WriteHeader(http.StatusCreated)
					writeRaw(w, `{"number":5,"html_url":"https://code.example.org/infra/home-ops/pulls/5","state":"open"}`)
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer srv.Close()

			drv, err := forgegitea.New(forgegitea.Config{
				Provider: provider,
				BaseURL:  srv.URL,
				Owner:    "infra",
				Repo:     "home-ops",
				Token:    "tok-attr",
			})
			if err != nil {
				t.Fatalf("gitea.New: %v", err)
			}

			req := forge.SyncPRRequest{
				DefaultBranch: "main",
				BranchPrefix:  "agent/",
				PolicyName:    "ops",
				DedupeKey:     "gt-attr",
				RunID:         "run-gt-1",
				Title:         "chore(ops): renew cert",
				Summary:       "Updated certificate issuer ref.",
				Diff: &sandbox.DiffResult{
					Additions: []sandbox.FileChange{{Path: "apps/cert.yaml", Content: []byte("ok: true\n")}},
				},
				Attribution: &forge.Attribution{
					Enabled: true,
					Name:    "FaberOps",
					Email:   "noreply@faberops.dev",
				},
			}
			if _, err := drv.SyncPullRequest(context.Background(), req); err != nil {
				t.Fatalf("SyncPullRequest enabled: %v", err)
			}

			req.Attribution = &forge.Attribution{Enabled: false}
			if _, err := drv.SyncPullRequest(context.Background(), req); err != nil {
				t.Fatalf("SyncPullRequest disabled: %v", err)
			}

			mu.Lock()
			defer mu.Unlock()
			if len(commitMessages) != 2 || len(prBodies) != 2 {
				t.Fatalf("captured commits=%d prs=%d, want 2 each", len(commitMessages), len(prBodies))
			}
			const wantTrailer = "\n\nCo-authored-by: FaberOps <noreply@faberops.dev>"
			if !strings.HasSuffix(commitMessages[0], wantTrailer) {
				t.Fatalf("enabled %s commit message missing trailer:\n%q", provider, commitMessages[0])
			}
			if strings.Contains(commitMessages[1], "Co-authored-by:") {
				t.Fatalf("disabled %s commit message unexpectedly included trailer:\n%q", provider, commitMessages[1])
			}
			if !strings.Contains(prBodies[0], "---\n*Automated by [FaberOps](https://faberops.dev)*") {
				t.Fatalf("enabled %s PR body missing footer:\n%s", provider, prBodies[0])
			}
			if strings.Contains(prBodies[1], "Automated by [FaberOps]") {
				t.Fatalf("disabled %s PR body unexpectedly included footer:\n%s", provider, prBodies[1])
			}
		})
	}
}
