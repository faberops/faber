package gitlab_test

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
	forgegitlab "github.com/faberops/faber/internal/operator/forge/gitlab"
)

func TestGitLabGetPRChecksStates(t *testing.T) {
	t.Parallel()

	var mode atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("PRIVATE-TOKEN") != "glpat-secret" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		rawPath := r.URL.EscapedPath()

		switch {
		case r.Method == http.MethodGet && rawPath == "/api/v4/projects/faberops%2Fdemo/repository/commits/sha123/statuses":
			if err := json.NewEncoder(w).Encode([]map[string]any{
				{"name": "unit", "status": "success", "description": "ok"},
			}); err != nil {
				t.Errorf("encode statuses: %v", err)
			}
		case r.Method == http.MethodGet && rawPath == "/api/v4/projects/faberops%2Fdemo/pipelines":
			status := "success"
			if mode.Load() == 1 {
				status = "running"
			} else if mode.Load() == 2 {
				status = "failed"
			}
			if err := json.NewEncoder(w).Encode([]map[string]any{
				{"id": 77, "status": status, "web_url": "https://gitlab.example.com/pipelines/77"},
			}); err != nil {
				t.Errorf("encode pipelines: %v", err)
			}
		default:
			http.Error(w, "unexpected "+r.Method+" "+rawPath, http.StatusNotFound)
		}
	}))
	defer srv.Close()

	drv, err := forgegitlab.New(forgegitlab.Config{
		BaseURL:    srv.URL,
		Owner:      "faberops",
		Repo:       "demo",
		Token:      "glpat-secret",
		HTTPClient: srv.Client(),
	})
	if err != nil {
		t.Fatalf("gitlab.New: %v", err)
	}
	var fc forge.Client = drv

	res, err := fc.GetPRChecks(context.Background(), 10, "sha123")
	if err != nil || res.State != forgetypes.PRCheckStatePassing {
		t.Fatalf("expected passing, got res=%+v err=%v", res, err)
	}

	mode.Store(1)
	res, err = fc.GetPRChecks(context.Background(), 10, "sha123")
	if err != nil || res.State != forgetypes.PRCheckStatePending {
		t.Fatalf("expected pending, got res=%+v err=%v", res, err)
	}

	mode.Store(2)
	res, err = fc.GetPRChecks(context.Background(), 10, "sha123")
	if err != nil || res.State != forgetypes.PRCheckStateFailing {
		t.Fatalf("expected failing, got res=%+v err=%v", res, err)
	}
}

func TestGitLabCreateRevertPRAndIdempotency(t *testing.T) {
	t.Parallel()

	var (
		mrOpened    atomic.Bool
		revertCalls atomic.Int32
		mrCalls     atomic.Int32
		lastMRDesc  string
	)

	mustEncode := func(w http.ResponseWriter, v any) {
		if err := json.NewEncoder(w).Encode(v); err != nil {
			t.Errorf("encode json: %v", err)
		}
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("PRIVATE-TOKEN") != "glpat-secret" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		rawPath := r.URL.EscapedPath()

		switch {
		case r.Method == http.MethodGet && rawPath == "/api/v4/projects/faberops%2Fdemo/merge_requests":
			if mrOpened.Load() {
				mustEncode(w, []map[string]any{
					{"iid": 88, "web_url": "https://gitlab.example.com/faberops/demo/-/merge_requests/88", "state": "opened"},
				})
				return
			}
			mustEncode(w, []map[string]any{})

		case r.Method == http.MethodGet && rawPath == "/api/v4/projects/faberops%2Fdemo/repository/branches/main":
			mustEncode(w, map[string]any{"commit": map[string]any{"id": "mainsha1"}})

		case r.Method == http.MethodGet && rawPath == "/api/v4/projects/faberops%2Fdemo/repository/branches/faber%2Frevert%2Fpr-10":
			if mrOpened.Load() {
				mustEncode(w, map[string]any{"commit": map[string]any{"id": "revcommit1"}})
				return
			}
			http.Error(w, "not found", http.StatusNotFound)

		case r.Method == http.MethodPost && rawPath == "/api/v4/projects/faberops%2Fdemo/repository/branches":
			w.WriteHeader(http.StatusCreated)
			mustEncode(w, map[string]any{"name": "faber/revert/pr-10"})

		case r.Method == http.MethodGet && rawPath == "/api/v4/projects/faberops%2Fdemo/merge_requests/10":
			mustEncode(w, map[string]any{"merge_commit_sha": "merge10sha"})

		case r.Method == http.MethodPost && rawPath == "/api/v4/projects/faberops%2Fdemo/repository/commits/merge10sha/revert":
			revertCalls.Add(1)
			w.WriteHeader(http.StatusCreated)
			mustEncode(w, map[string]any{"id": "revcommit1"})

		case r.Method == http.MethodPost && rawPath == "/api/v4/projects/faberops%2Fdemo/merge_requests":
			mrCalls.Add(1)
			mrOpened.Store(true)
			var body struct {
				Description string `json:"description"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode create MR body: %v", err)
			}
			lastMRDesc = body.Description
			w.WriteHeader(http.StatusCreated)
			mustEncode(w, map[string]any{
				"iid":     88,
				"web_url": "https://gitlab.example.com/faberops/demo/-/merge_requests/88",
			})

		default:
			http.Error(w, "unexpected "+r.Method+" "+rawPath, http.StatusNotFound)
		}
	}))
	defer srv.Close()

	drv, err := forgegitlab.New(forgegitlab.Config{
		BaseURL:    srv.URL,
		Owner:      "faberops",
		Repo:       "demo",
		Token:      "glpat-secret",
		HTTPClient: srv.Client(),
	})
	if err != nil {
		t.Fatalf("gitlab.New: %v", err)
	}

	req := forgetypes.RevertPRRequest{
		PRNumber:            10,
		Reason:              "HelmRelease Ready=False",
		QuarantinedVersions: []string{"ghcr.io/acme/demo@2.0.0"},
	}

	first, err := drv.CreateRevertPR(context.Background(), req)
	if err != nil {
		t.Fatalf("CreateRevertPR first: %v", err)
	}
	if first.Number != 88 || first.Deduplicated || first.CommitSHA != "revcommit1" {
		t.Fatalf("unexpected first revert MR: %+v", first)
	}
	if !strings.Contains(lastMRDesc, "ghcr.io/acme/demo@2.0.0") {
		t.Fatalf("expected quarantine notice in MR description, got:\n%s", lastMRDesc)
	}

	second, err := drv.CreateRevertPR(context.Background(), req)
	if err != nil {
		t.Fatalf("CreateRevertPR second: %v", err)
	}
	if !second.Deduplicated || second.Number != 88 || revertCalls.Load() != 1 || mrCalls.Load() != 1 {
		t.Fatalf("expected idempotent deduplication, got second=%+v revertCalls=%d mrCalls=%d", second, revertCalls.Load(), mrCalls.Load())
	}
}
