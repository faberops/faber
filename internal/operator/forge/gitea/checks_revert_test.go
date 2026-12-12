package gitea_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/operator/forge"
	"github.com/faberops/faber/internal/operator/forge/forgetypes"
	forgegitea "github.com/faberops/faber/internal/operator/forge/gitea"
)

func TestGiteaGetPRChecksStates(t *testing.T) {
	t.Parallel()

	var mode atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method != http.MethodGet || r.URL.Path != "/api/v1/repos/infra/platform/commits/head9/status" {
			http.Error(w, "unexpected "+r.Method+" "+r.URL.Path, http.StatusNotFound)
			return
		}
		st := "success"
		if mode.Load() == 1 {
			st = "pending"
		} else if mode.Load() == 2 {
			st = "failure"
		}
		if err := json.NewEncoder(w).Encode(map[string]any{
			"state":       st,
			"total_count": 1,
			"statuses": []map[string]any{
				{"context": "woodpecker/ci", "status": st, "description": "ci"},
			},
		}); err != nil {
			t.Errorf("encode status: %v", err)
		}
	}))
	defer srv.Close()

	drv, err := forgegitea.New(forgegitea.Config{
		Provider:   faberv1beta1.ForgeProviderGitea,
		BaseURL:    srv.URL,
		Owner:      "infra",
		Repo:       "platform",
		Token:      "gitea-token",
		HTTPClient: srv.Client(),
	})
	if err != nil {
		t.Fatalf("gitea.New: %v", err)
	}
	var fc forge.Client = drv

	res, err := fc.GetPRChecks(context.Background(), 9, "head9")
	if err != nil || res.State != forgetypes.PRCheckStatePassing {
		t.Fatalf("expected passing, got res=%+v err=%v", res, err)
	}

	mode.Store(1)
	res, err = fc.GetPRChecks(context.Background(), 9, "head9")
	if err != nil || res.State != forgetypes.PRCheckStatePending {
		t.Fatalf("expected pending, got res=%+v err=%v", res, err)
	}

	mode.Store(2)
	res, err = fc.GetPRChecks(context.Background(), 9, "head9")
	if err != nil || res.State != forgetypes.PRCheckStateFailing {
		t.Fatalf("expected failing, got res=%+v err=%v", res, err)
	}
}

func TestGiteaCreateRevertPRAndIdempotency(t *testing.T) {
	t.Parallel()

	var (
		prOpened    atomic.Bool
		createCalls atomic.Int32
		lastPRBody  string
	)

	mustEncode := func(w http.ResponseWriter, v any) {
		if err := json.NewEncoder(w).Encode(v); err != nil {
			t.Errorf("encode json: %v", err)
		}
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/repos/infra/platform/pulls":
			if prOpened.Load() {
				mustEncode(w, []map[string]any{
					{
						"number":   55,
						"html_url": "https://gitea.example.com/infra/platform/pulls/55",
						"state":    "open",
						"head":     map[string]any{"ref": "faber/revert/pr-9"},
						"base":     map[string]any{"ref": "main"},
					},
				})
				return
			}
			mustEncode(w, []map[string]any{})

		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/repos/infra/platform/pulls/9":
			mustEncode(w, map[string]any{
				"merged_commit_sha": "merge9sha",
				"base":              map[string]any{"sha": "base8sha"},
			})

		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/repos/infra/platform/git/commits/merge9sha":
			mustEncode(w, map[string]any{
				"parents": []map[string]any{{"sha": "parent8sha"}},
			})

		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/repos/infra/platform/pulls/9/files":
			mustEncode(w, []map[string]any{
				{"filename": "apps/demo/helmrelease.yaml", "status": "changed"},
			})

		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/repos/infra/platform/raw/apps/demo/helmrelease.yaml":
			w.Header().Set("Content-Type", "text/plain")
			if _, err := w.Write([]byte("tag: v1.0.0\n")); err != nil {
				t.Errorf("write raw file: %v", err)
			}

		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/repos/infra/platform/contents/apps/demo/helmrelease.yaml":
			mustEncode(w, map[string]any{"sha": "filesha1", "content": "dGFnOiB2MS4wLjEK"})

		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/repos/infra/platform/branches/main":
			mustEncode(w, map[string]any{"commit": map[string]any{"id": "mainsha1"}})

		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/repos/infra/platform/branches/faber/revert/pr-9":
			if prOpened.Load() {
				mustEncode(w, map[string]any{"commit": map[string]any{"id": "revsha55"}})
				return
			}
			http.Error(w, "not found", http.StatusNotFound)

		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/repos/infra/platform/branches":
			w.WriteHeader(http.StatusCreated)
			mustEncode(w, map[string]any{"name": "faber/revert/pr-9"})

		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/repos/infra/platform/contents":
			w.WriteHeader(http.StatusCreated)
			mustEncode(w, map[string]any{"commit": map[string]any{"sha": "revsha55"}})

		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/repos/infra/platform/pulls":
			createCalls.Add(1)
			prOpened.Store(true)
			var body struct {
				Body string `json:"body"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode create PR body: %v", err)
			}
			lastPRBody = body.Body
			w.WriteHeader(http.StatusCreated)
			mustEncode(w, map[string]any{
				"number":   55,
				"html_url": "https://gitea.example.com/infra/platform/pulls/55",
			})

		default:
			http.Error(w, "unexpected "+r.Method+" "+r.URL.Path, http.StatusNotFound)
		}
	}))
	defer srv.Close()

	drv, err := forgegitea.New(forgegitea.Config{
		Provider:   faberv1beta1.ForgeProviderGitea,
		BaseURL:    srv.URL,
		Owner:      "infra",
		Repo:       "platform",
		Token:      "gitea-token",
		HTTPClient: srv.Client(),
	})
	if err != nil {
		t.Fatalf("gitea.New: %v", err)
	}

	req := forgetypes.RevertPRRequest{
		PRNumber:            9,
		Reason:              "OOMKilled during rollout",
		QuarantinedVersions: []string{"ghcr.io/acme/demo@3.1.0"},
	}

	first, err := drv.CreateRevertPR(context.Background(), req)
	if err != nil {
		t.Fatalf("CreateRevertPR first: %v", err)
	}
	if first.Number != 55 || first.Branch != "faber/revert/pr-9" || first.Deduplicated {
		t.Fatalf("unexpected first revert PR: %+v", first)
	}
	if !strings.Contains(lastPRBody, "ghcr.io/acme/demo@3.1.0") {
		t.Fatalf("expected quarantine notice in PR body, got:\n%s", lastPRBody)
	}

	second, err := drv.CreateRevertPR(context.Background(), req)
	if err != nil {
		t.Fatalf("CreateRevertPR second: %v", err)
	}
	if !second.Deduplicated || second.Number != 55 || createCalls.Load() != 1 {
		t.Fatalf("expected idempotent deduplication, got second=%+v calls=%d", second, createCalls.Load())
	}
}
