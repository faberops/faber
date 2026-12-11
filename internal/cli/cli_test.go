package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type recordedReq struct {
	Method string
	Path   string
	Query  string
	Auth   string
	Body   string
}

type mockFaberAPI struct {
	mu           sync.Mutex
	requests     []recordedReq
	healthStatus int
	healthBody   map[string]any
	sseEvents    []string
	runDiffFound bool
	syncStatus   int
	syncResp     InvokeResponse
}

func newMockFaberAPI(t *testing.T) (*httptest.Server, *mockFaberAPI) {
	t.Helper()
	m := &mockFaberAPI{
		healthStatus: http.StatusOK,
		healthBody: map[string]any{
			"status":  "ok",
			"version": "v0.5.0-test",
		},
		runDiffFound: true,
		syncStatus:   http.StatusOK,
		syncResp: InvokeResponse{
			RunID:      "run-sync-1",
			RunName:    "ops-hygiene-sync-1",
			Namespace:  "faber",
			Policy:     "ops-hygiene",
			Phase:      "Succeeded",
			Tier:       1,
			Steps:      4,
			DurationMs: 1850,
			PR: &InvokePRResponse{
				URL:      "https://github.com/janpuc/home-ops/pull/42",
				Number:   42,
				Branch:   "agent/ops-hygiene/expired",
				Verified: true,
				State:    "open",
			},
			Usage: InvokeUsageResponse{
				InputTokens:  1200,
				CachedTokens: 900,
				OutputTokens: 180,
				CostUSD:      0.0042,
			},
		},
	}

	now := time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)
	finished := now.Add(42 * time.Second)
	expires := now.Add(24 * time.Hour)

	writeJSONResp := func(w http.ResponseWriter, code int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		if err := json.NewEncoder(w).Encode(v); err != nil {
			t.Errorf("encode mock json: %v", err)
		}
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var bodyBuf bytes.Buffer
		if r.Body != nil {
			if _, err := bodyBuf.ReadFrom(r.Body); err != nil {
				t.Errorf("read request body: %v", err)
			}
		}

		m.mu.Lock()
		m.requests = append(m.requests, recordedReq{
			Method: r.Method,
			Path:   r.URL.Path,
			Query:  r.URL.RawQuery,
			Auth:   r.Header.Get("Authorization"),
			Body:   bodyBuf.String(),
		})
		healthStatus := m.healthStatus
		healthBody := m.healthBody
		sseEvents := append([]string(nil), m.sseEvents...)
		diffFound := m.runDiffFound
		syncStatus := m.syncStatus
		syncResp := m.syncResp
		m.mu.Unlock()

		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/health":
			writeJSONResp(w, healthStatus, healthBody)

		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/overview":
			writeJSONResp(w, http.StatusOK, OverviewStats{
				GeneratedAt: now,
				ActiveRuns:  2,
				ActiveByTier: map[string]int{
					"0": 1,
					"1": 1,
				},
				Runs7d: WindowStats{
					Total:         10,
					ByPhase:       map[string]int{"Succeeded": 9, "Failed": 1},
					CostUSD:       0.1234,
					InputTokens:   50000,
					CachedTokens:  37500,
					CacheHitRatio: 0.75,
				},
				Runs30d: WindowStats{
					Total:         20,
					ByPhase:       map[string]int{"Succeeded": 18, "Failed": 2},
					CostUSD:       0.4567,
					InputTokens:   100000,
					CachedTokens:  80000,
					CacheHitRatio: 0.80,
				},
				PRs: PRStats{
					Opened:   7,
					Open:     2,
					Merged:   4,
					Closed:   1,
					Verified: 7,
				},
				TotalRuns:          25,
				TotalCostUSD:       0.5500,
				TotalInputTokens:   120000,
				TotalCachedTokens:  96000,
				CacheHitRatio:      0.80,
				PolicyDenialsTotal: 1,
				PolicyDenials:      map[string]int{"protected_pod": 1},
				Policies: []PolicySummary{
					{
						PolicyName:    "ops-hygiene",
						RepoName:      "home-ops",
						ActiveRuns:    1,
						Runs30d:       12,
						Succeeded30d:  11,
						Failed30d:     1,
						CostUSD30d:    0.2500,
						CacheHitRatio: 0.82,
						PRsOpened:     5,
					},
				},
			})

		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/runs":
			writeJSONResp(w, http.StatusOK, ListRunsResponse{
				Count: 2,
				Items: []RunRecord{
					{
						ID:         "run-1",
						Namespace:  "faber",
						Name:       "ops-hygiene-001",
						PolicyName: "ops-hygiene",
						RepoName:   "home-ops",
						Phase:      "Succeeded",
						Tier:       1,
						Steps:      5,
						CostUSD:    0.0085,
						PRNumber:   101,
						PRState:    "open",
						StartedAt:  now,
					},
					{
						ID:         "run-2",
						Namespace:  "faber",
						Name:       "alert-triage-002",
						PolicyName: "alert-triage",
						RepoName:   "home-ops",
						Phase:      "WaitingApproval",
						Tier:       0,
						Steps:      3,
						CostUSD:    0.0012,
						StartedAt:  now.Add(-time.Hour),
					},
				},
			})

		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/runs/run-1":
			artifacts := []ArtifactMeta{}
			if diffFound {
				artifacts = append(artifacts, ArtifactMeta{
					ID:          "art-diff-1",
					RunID:       "run-1",
					Kind:        "git_diff",
					ContentType: "text/x-diff",
					SizeBytes:   92,
					CreatedAt:   finished,
				})
			}
			writeJSONResp(w, http.StatusOK, RunDetailResponse{
				Run: RunRecord{
					ID:            "run-1",
					Namespace:     "faber",
					Name:          "ops-hygiene-001",
					PolicyName:    "ops-hygiene",
					RepoName:      "home-ops",
					DedupeKey:     "silences",
					TriggerSource: "cron",
					Phase:         "WaitingApproval",
					Tier:          1,
					ModelPrimary:  "opencode-go/deepseek-v4.1-flash",
					ModelVerifier: "opencode-go/deepseek-v4-pro",
					Steps:         3,
					InputTokens:   2400,
					CachedTokens:  1800,
					OutputTokens:  310,
					CostUSD:       0.0085,
					PRURL:         "https://github.com/janpuc/home-ops/pull/101",
					PRNumber:      101,
					PRBranch:      "agent/ops-hygiene/silences",
					PRVerified:    true,
					PRState:       "open",
					SuggestedRule: "Always remove expired silences after 7d",
					StartedAt:     now,
					FinishedAt:    &finished,
				},
				Approval: &RunApprovalView{
					Required:  true,
					State:     "Pending",
					Decision:  "pending",
					ExpiresAt: expires,
				},
				Steps: []RunStep{
					{
						ID:           "step-1",
						RunID:        "run-1",
						Seq:          1,
						Kind:         "llm_turn",
						Model:        "opencode-go/deepseek-v4.1-flash",
						Name:         "read_file",
						DurationMs:   420,
						InputTokens:  1200,
						OutputTokens: 110,
						CostUSD:      0.0021,
						CreatedAt:    now,
					},
					{
						ID:          "step-2",
						RunID:       "run-1",
						Seq:         2,
						Kind:        "verifier",
						Model:       "opencode-go/deepseek-v4-pro",
						Name:        "independent_verifier",
						PayloadJSON: `{"approved":true,"summary":"diff cleanly removes only expired silence","issues":[]}`,
						DurationMs:  980,
						CostUSD:     0.0040,
						CreatedAt:   now.Add(10 * time.Second),
					},
				},
				Artifacts: artifacts,
			})

		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/artifacts/art-diff-1":
			w.Header().Set("Content-Type", "text/x-diff")
			w.WriteHeader(http.StatusOK)
			if _, err := w.Write([]byte("--- a/kubernetes/apps/silences.yaml\n+++ b/kubernetes/apps/silences.yaml\n@@ -1,2 +1 @@\n-expired: true\n")); err != nil {
				t.Errorf("write diff artifact: %v", err)
			}

		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/events":
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			flusher, ok := w.(http.Flusher)
			if _, err := w.Write([]byte(": keepalive\n\n")); err != nil {
				t.Errorf("write sse keepalive: %v", err)
			}
			if ok {
				flusher.Flush()
			}
			for _, chunk := range sseEvents {
				if _, err := w.Write([]byte(chunk)); err != nil {
					t.Errorf("write sse chunk: %v", err)
				}
				if ok {
					flusher.Flush()
				}
			}

		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/policies/ops-hygiene/runs":
			writeJSONResp(w, http.StatusCreated, TriggerRunResponse{
				RunID:      "run-async-9",
				Name:       "ops-hygiene-async-9",
				Namespace:  "faber",
				PolicyName: "ops-hygiene",
				DedupeKey:  "dk-1",
				DryRun:     true,
				Phase:      "Pending",
			})

		case r.Method == http.MethodPost && r.URL.Path == "/v1/invoke/ops-hygiene":
			writeJSONResp(w, syncStatus, syncResp)

		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/runs/run-1/cancel":
			writeJSONResp(w, http.StatusOK, CancelRunResponse{
				RunID:           "run-1",
				Phase:           "Cancelled",
				CancelRequested: true,
			})

		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/runs/run-1/approve":
			decidedAt := now.Add(time.Minute)
			writeJSONResp(w, http.StatusOK, ApprovalDecisionResponse{
				RunID:     "run-1",
				Decision:  "approved",
				State:     "Approved",
				DecidedBy: "jan",
				DecidedAt: &decidedAt,
				Comment:   "looks good",
				ExpiresAt: expires,
			})

		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/runs/run-1/reject":
			decidedAt := now.Add(time.Minute)
			writeJSONResp(w, http.StatusOK, ApprovalDecisionResponse{
				RunID:     "run-1",
				Decision:  "rejected",
				State:     "Rejected",
				DecidedBy: "jan",
				DecidedAt: &decidedAt,
				Comment:   "too broad",
				ExpiresAt: expires,
			})

		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/policies":
			p1 := PolicyView{
				Name:              "ops-hygiene",
				Namespace:         "faber",
				CreationTimestamp: now,
				Status:            PolicyStatusView{Ready: true, ActiveRuns: 1},
			}
			p1.Spec.RepositoryRef.Name = "home-ops"
			p1.Spec.Model.Primary = "opencode-go/deepseek-v4.1-flash"
			p1.Spec.Tools.Sandbox = &struct {
				Enabled bool `json:"enabled"`
			}{Enabled: true}
			writeJSONResp(w, http.StatusOK, ListPoliciesResponse{
				Count: 1,
				Items: []PolicyView{p1},
			})

		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/repositories":
			r1 := RepositoryView{
				Name:               "home-ops",
				Namespace:          "faber",
				CreationTimestamp:  now,
				EffectiveDenyPaths: []string{"talos/**", ".github/workflows/**", "flux/**"},
				Status:             RepositoryStatusView{Ready: true},
			}
			r1.Spec.GitHub.Owner = "janpuc"
			r1.Spec.GitHub.Repo = "home-ops"
			r1.Spec.GitHub.DefaultBranch = "main"
			r1.Spec.GitHub.BranchPrefix = "agent/"
			writeJSONResp(w, http.StatusOK, ListRepositoriesResponse{
				Count: 1,
				Items: []RepositoryView{r1},
			})

		case r.URL.Path == "/api/v1/runs/missing":
			writeJSONResp(w, http.StatusNotFound, map[string]string{"error": "run not found"})

		case r.URL.Path == "/api/v1/runs/echo-token-err":
			tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
			writeJSONResp(w, http.StatusUnauthorized, map[string]string{"error": "rejected token " + tok})

		default:
			writeJSONResp(w, http.StatusNotFound, map[string]string{"error": "not found"})
		}
	}))
	t.Cleanup(srv.Close)
	return srv, m
}

func runCLI(t *testing.T, args []string, env map[string]string) (string, string, error) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	err := Run(context.Background(), args, Options{
		Version: "v0.5.0-cli",
		Stdout:  &stdout,
		Stderr:  &stderr,
		EnvLookup: func(key string) (string, bool) {
			if env == nil {
				return "", false
			}
			v, ok := env[key]
			return v, ok
		},
	})
	return stdout.String(), stderr.String(), err
}

func TestVersionAndAuthHeaderAndTokenRedaction(t *testing.T) {
	srv, mock := newMockFaberAPI(t)
	secretToken := "faber_super_secret_token_987654"

	// Table mode via env vars.
	out, stderr, err := runCLI(t, []string{"version"}, map[string]string{
		"FABER_SERVER": srv.URL,
		"FABER_TOKEN":  secretToken,
	})
	if err != nil {
		t.Fatalf("version failed: %v (stderr=%s)", err, stderr)
	}
	if !strings.Contains(out, "v0.5.0-cli") || !strings.Contains(out, "v0.5.0-test") || !strings.Contains(out, "ok") {
		t.Fatalf("unexpected version output:\n%s", out)
	}
	if strings.Contains(out, secretToken) || strings.Contains(stderr, secretToken) {
		t.Fatalf("token leaked in version output")
	}

	mock.mu.Lock()
	if len(mock.requests) != 1 || mock.requests[0].Auth != "Bearer "+secretToken {
		t.Fatalf("expected Authorization Bearer header, got %+v", mock.requests)
	}
	mock.mu.Unlock()

	// JSON mode with explicit --token flag.
	out, _, err = runCLI(t, []string{"--server", srv.URL, "--token", secretToken, "--json", "version"}, nil)
	if err != nil {
		t.Fatalf("version --json failed: %v", err)
	}
	if strings.Contains(out, secretToken) {
		t.Fatalf("token leaked in version --json output")
	}
	var report VersionReport
	if err := json.Unmarshal([]byte(out), &report); err != nil {
		t.Fatalf("decode version json: %v\n%s", err, out)
	}
	if report.CLIVersion != "v0.5.0-cli" || report.Health == nil || report.Health.Status != "ok" {
		t.Fatalf("unexpected version report: %+v", report)
	}

	// Degraded health (503) returns error after printing status.
	mock.mu.Lock()
	mock.healthStatus = http.StatusServiceUnavailable
	mock.healthBody = map[string]any{"status": "degraded", "version": "v0.5.0-test", "error": "sqlite locked"}
	mock.mu.Unlock()
	out, _, err = runCLI(t, []string{"--server", srv.URL, "version"}, nil)
	if err == nil {
		t.Fatal("expected error for degraded health")
	}
	if !strings.Contains(out, "degraded") {
		t.Fatalf("expected degraded status in output:\n%s", out)
	}

	// Error response echoing token must redact token completely.
	out, stderr, err = runCLI(t, []string{"--server", srv.URL, "--token", secretToken, "runs", "get", "echo-token-err"}, nil)
	if err == nil {
		t.Fatal("expected 401 error")
	}
	if strings.Contains(err.Error(), secretToken) || strings.Contains(out, secretToken) || strings.Contains(stderr, secretToken) {
		t.Fatalf("secret token leaked in error: err=%q out=%q stderr=%q", err.Error(), out, stderr)
	}
	if !strings.Contains(err.Error(), "[REDACTED]") {
		t.Fatalf("expected [REDACTED] in error message, got %q", err.Error())
	}
}

func TestOverviewTableAndJSON(t *testing.T) {
	srv, _ := newMockFaberAPI(t)

	out, _, err := runCLI(t, []string{"--server", srv.URL, "overview"}, nil)
	if err != nil {
		t.Fatalf("overview failed: %v", err)
	}
	for _, want := range []string{"Active Runs:", "90.0% (18/20)", "open=2 merged=4 closed=1 verified=7", "$0.4567", "80.0%", "ops-hygiene"} {
		if !strings.Contains(out, want) {
			t.Fatalf("overview output missing %q:\n%s", want, out)
		}
	}

	out, _, err = runCLI(t, []string{"overview", "--server", srv.URL, "--json"}, nil)
	if err != nil {
		t.Fatalf("overview --json failed: %v", err)
	}
	var stats OverviewStats
	if err := json.Unmarshal([]byte(out), &stats); err != nil {
		t.Fatalf("decode overview json: %v", err)
	}
	if stats.ActiveRuns != 2 || stats.PRs.Merged != 4 {
		t.Fatalf("unexpected overview stats: %+v", stats)
	}
}

func TestRunsListGetDiffCancelApproveReject(t *testing.T) {
	srv, mock := newMockFaberAPI(t)

	// runs list with all filters including --tier 0.
	out, _, err := runCLI(t, []string{
		"--server", srv.URL,
		"runs", "list",
		"--policy", "ops-hygiene",
		"--phase", "Succeeded",
		"--tier", "0",
		"--pr-state", "open",
		"--since", "7d",
		"--limit", "25",
	}, nil)
	if err != nil {
		t.Fatalf("runs list failed: %v", err)
	}
	if !strings.Contains(out, "run-1") || !strings.Contains(out, "#101 (open)") {
		t.Fatalf("unexpected runs list table:\n%s", out)
	}
	mock.mu.Lock()
	q := mock.requests[len(mock.requests)-1].Query
	mock.mu.Unlock()
	for _, want := range []string{"policy=ops-hygiene", "phase=Succeeded", "tier=0", "prState=open", "since=7d", "limit=25"} {
		if !strings.Contains(q, want) {
			t.Fatalf("runs list query %q missing %q", q, want)
		}
	}

	// runs list --json.
	out, _, err = runCLI(t, []string{"--server", srv.URL, "--json", "runs", "list"}, nil)
	if err != nil {
		t.Fatalf("runs list --json failed: %v", err)
	}
	var listResp ListRunsResponse
	if err := json.Unmarshal([]byte(out), &listResp); err != nil || listResp.Count != 2 {
		t.Fatalf("decode runs list json: err=%v resp=%+v", err, listResp)
	}

	// runs get table + verifier + approval + PR + steps.
	out, _, err = runCLI(t, []string{"--server", srv.URL, "runs", "get", "run-1"}, nil)
	if err != nil {
		t.Fatalf("runs get failed: %v", err)
	}
	for _, want := range []string{
		"ID:", "run-1",
		"Approval:", "state=Pending decision=pending",
		"Pull Request:", "https://github.com/janpuc/home-ops/pull/101",
		"Verifier:", "approved | diff cleanly removes only expired silence",
		"SEQ", "llm_turn", "independent_verifier",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("runs get output missing %q:\n%s", want, out)
		}
	}

	// runs get --json (flag after positional arg).
	out, _, err = runCLI(t, []string{"--server", srv.URL, "runs", "get", "run-1", "--json"}, nil)
	if err != nil {
		t.Fatalf("runs get --json failed: %v", err)
	}
	var detail RunDetailResponse
	if err := json.Unmarshal([]byte(out), &detail); err != nil || detail.Run.ID != "run-1" || len(detail.Steps) != 2 {
		t.Fatalf("decode runs get json: err=%v detail=%+v", err, detail)
	}

	// runs diff table & json.
	out, _, err = runCLI(t, []string{"--server", srv.URL, "runs", "diff", "run-1"}, nil)
	if err != nil {
		t.Fatalf("runs diff failed: %v", err)
	}
	if !strings.Contains(out, "-expired: true") {
		t.Fatalf("unexpected diff output:\n%s", out)
	}
	out, _, err = runCLI(t, []string{"--server", srv.URL, "--json", "runs", "diff", "run-1"}, nil)
	if err != nil {
		t.Fatalf("runs diff --json failed: %v", err)
	}
	var diffRes RunDiffResult
	if err := json.Unmarshal([]byte(out), &diffRes); err != nil || diffRes.ArtifactID != "art-diff-1" {
		t.Fatalf("decode runs diff json: err=%v res=%+v", err, diffRes)
	}

	// runs diff when no git_diff artifact exists returns a clean error.
	mock.mu.Lock()
	mock.runDiffFound = false
	mock.mu.Unlock()
	if _, _, err := runCLI(t, []string{"--server", srv.URL, "runs", "diff", "run-1"}, nil); err == nil || !strings.Contains(err.Error(), "no git_diff artifact") {
		t.Fatalf("expected missing git_diff error, got %v", err)
	}

	// runs cancel table & json.
	out, _, err = runCLI(t, []string{"--server", srv.URL, "runs", "cancel", "run-1"}, nil)
	if err != nil {
		t.Fatalf("runs cancel failed: %v", err)
	}
	if !strings.Contains(out, "Cancel Requested:") || !strings.Contains(out, "true") {
		t.Fatalf("unexpected cancel output:\n%s", out)
	}
	out, _, err = runCLI(t, []string{"--server", srv.URL, "--json", "runs", "cancel", "run-1"}, nil)
	if err != nil {
		t.Fatalf("runs cancel --json failed: %v", err)
	}
	var cancelResp CancelRunResponse
	if err := json.Unmarshal([]byte(out), &cancelResp); err != nil || !cancelResp.CancelRequested {
		t.Fatalf("decode cancel json: err=%v resp=%+v", err, cancelResp)
	}

	// runs approve & reject table + json.
	out, _, err = runCLI(t, []string{"--server", srv.URL, "runs", "approve", "run-1", "--actor", "jan", "--comment", "looks good"}, nil)
	if err != nil {
		t.Fatalf("runs approve failed: %v", err)
	}
	if !strings.Contains(out, "approved") || !strings.Contains(out, "jan") || !strings.Contains(out, "looks good") {
		t.Fatalf("unexpected approve output:\n%s", out)
	}
	out, _, err = runCLI(t, []string{"--server", srv.URL, "--json", "runs", "reject", "run-1", "--actor", "jan", "--comment", "too broad"}, nil)
	if err != nil {
		t.Fatalf("runs reject --json failed: %v", err)
	}
	var rejResp ApprovalDecisionResponse
	if err := json.Unmarshal([]byte(out), &rejResp); err != nil || rejResp.Decision != "rejected" {
		t.Fatalf("decode reject json: err=%v resp=%+v", err, rejResp)
	}
}

func TestRunsTriggerAsyncAndSyncAndInputFile(t *testing.T) {
	srv, mock := newMockFaberAPI(t)

	// Async trigger with inline --input.
	out, _, err := runCLI(t, []string{
		"--server", srv.URL,
		"runs", "trigger", "ops-hygiene",
		"--namespace", "faber",
		"--dry-run",
		"--dedupe-key", "dk-1",
		"--input", `{"target":"silences"}`,
	}, nil)
	if err != nil {
		t.Fatalf("runs trigger async failed: %v", err)
	}
	if !strings.Contains(out, "run-async-9") || !strings.Contains(out, "Pending") {
		t.Fatalf("unexpected async trigger output:\n%s", out)
	}
	mock.mu.Lock()
	last := mock.requests[len(mock.requests)-1]
	mock.mu.Unlock()
	if last.Path != "/api/v1/policies/ops-hygiene/runs" || !strings.Contains(last.Body, `"dryRun":true`) || !strings.Contains(last.Body, `"target":"silences"`) {
		t.Fatalf("unexpected async trigger request: %+v", last)
	}

	// Sync trigger with --input-file.
	inputPath := filepath.Join(t.TempDir(), "input.json")
	if err := os.WriteFile(inputPath, []byte(`{"alert":"HighCPU"}`), 0o600); err != nil {
		t.Fatalf("write input file: %v", err)
	}
	out, _, err = runCLI(t, []string{
		"--server", srv.URL,
		"runs", "trigger", "ops-hygiene",
		"--sync",
		"--input-file", inputPath,
	}, nil)
	if err != nil {
		t.Fatalf("runs trigger --sync failed: %v", err)
	}
	if !strings.Contains(out, "run-sync-1") || !strings.Contains(out, "Succeeded") || !strings.Contains(out, "#42") {
		t.Fatalf("unexpected sync trigger output:\n%s", out)
	}
	mock.mu.Lock()
	last = mock.requests[len(mock.requests)-1]
	mock.mu.Unlock()
	if last.Path != "/v1/invoke/ops-hygiene" || !strings.Contains(last.Body, `"alert":"HighCPU"`) {
		t.Fatalf("unexpected sync trigger request: %+v", last)
	}

	// Sync trigger returning 202 WaitingApproval in --json mode.
	mock.mu.Lock()
	mock.syncStatus = http.StatusAccepted
	mock.syncResp.Phase = "WaitingApproval"
	mock.syncResp.Approval = &InvokeApprovalResponse{Required: true, State: "Pending", Decision: "pending"}
	mock.mu.Unlock()
	out, _, err = runCLI(t, []string{"--server", srv.URL, "--json", "runs", "trigger", "ops-hygiene", "--sync"}, nil)
	if err != nil {
		t.Fatalf("runs trigger --sync 202 failed: %v", err)
	}
	var inv InvokeResponse
	if err := json.Unmarshal([]byte(out), &inv); err != nil || inv.Phase != "WaitingApproval" {
		t.Fatalf("decode sync invoke 202 json: err=%v resp=%+v", err, inv)
	}

	// Mutually exclusive --input and --input-file rejected cleanly.
	if _, _, err := runCLI(t, []string{"--server", srv.URL, "runs", "trigger", "ops-hygiene", "--input", `{}`, "--input-file", inputPath}, nil); err == nil {
		t.Fatal("expected error when both --input and --input-file are set")
	}
}

func TestRunsWatchSSEStreamsUntilTerminalAndWaitingApproval(t *testing.T) {
	srv, mock := newMockFaberAPI(t)

	// Case 1: streams steps until run.updated with terminal phase Succeeded.
	mock.mu.Lock()
	mock.sseEvents = []string{
		"id: 1\nevent: run.step\ndata: {\"id\":1,\"runId\":\"run-w1\",\"type\":\"run.step\",\"payloadJson\":\"{\\\"seq\\\":1,\\\"kind\\\":\\\"llm_turn\\\",\\\"name\\\":\\\"inspect\\\"}\"}\n\n",
		"id: 2\nevent: run.completed\ndata: {\"id\":2,\"runId\":\"run-w1\",\"type\":\"run.completed\",\"payloadJson\":\"{\\\"steps\\\":1,\\\"costUsd\\\":0.002}\"}\n\n",
		"id: 3\nevent: run.updated\ndata: {\"id\":3,\"runId\":\"run-w1\",\"type\":\"run.updated\",\"payloadJson\":\"{\\\"phase\\\":\\\"Succeeded\\\",\\\"steps\\\":1,\\\"costUsd\\\":0.002}\"}\n\n",
		"id: 4\nevent: run.step\ndata: {\"id\":4,\"runId\":\"run-w1\",\"type\":\"run.step\",\"payloadJson\":\"{\\\"seq\\\":99,\\\"name\\\":\\\"should_not_print\\\"}\"}\n\n",
	}
	mock.mu.Unlock()

	out, _, err := runCLI(t, []string{"--server", srv.URL, "runs", "watch", "run-w1"}, nil)
	if err != nil {
		t.Fatalf("runs watch terminal failed: %v", err)
	}
	if !strings.Contains(out, "run.step") || !strings.Contains(out, "phase=Succeeded") {
		t.Fatalf("unexpected watch output:\n%s", out)
	}
	if strings.Contains(out, "should_not_print") {
		t.Fatalf("watch should have stopped on terminal phase, got:\n%s", out)
	}

	// Case 2: streams until run.waiting_approval in --json (NDJSON) mode.
	mock.mu.Lock()
	mock.sseEvents = []string{
		"id: 10\nevent: run.step\ndata: {\"id\":10,\"runId\":\"run-w2\",\"type\":\"run.step\",\"payloadJson\":\"{\\\"seq\\\":1,\\\"kind\\\":\\\"diff_gate\\\"}\"}\n\n",
		"id: 11\nevent: run.waiting_approval\ndata: {\"id\":11,\"runId\":\"run-w2\",\"type\":\"run.waiting_approval\",\"payloadJson\":\"{\\\"phase\\\":\\\"WaitingApproval\\\"}\"}\n\n",
		"id: 12\nevent: run.step\ndata: {\"id\":12,\"runId\":\"run-w2\",\"type\":\"run.step\",\"payloadJson\":\"{\\\"name\\\":\\\"after_pause\\\"}\"}\n\n",
	}
	mock.mu.Unlock()

	out, _, err = runCLI(t, []string{"--server", srv.URL, "--json", "runs", "watch", "run-w2", "--after-id", "5"}, nil)
	if err != nil {
		t.Fatalf("runs watch WaitingApproval failed: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) != 2 {
		t.Fatalf("expected 2 NDJSON lines before WaitingApproval stop, got %d:\n%s", len(lines), out)
	}
	var ev2 RunEvent
	if err := json.Unmarshal([]byte(lines[1]), &ev2); err != nil || ev2.Type != "run.waiting_approval" {
		t.Fatalf("unexpected second NDJSON event: err=%v ev=%+v", err, ev2)
	}
	mock.mu.Lock()
	last := mock.requests[len(mock.requests)-1]
	mock.mu.Unlock()
	if !strings.Contains(last.Query, "runId=run-w2") || !strings.Contains(last.Query, "afterId=5") {
		t.Fatalf("unexpected watch query: %q", last.Query)
	}
}

func TestPoliciesAndReposList(t *testing.T) {
	srv, mock := newMockFaberAPI(t)

	out, _, err := runCLI(t, []string{"--server", srv.URL, "policies", "list", "--namespace", "faber"}, nil)
	if err != nil {
		t.Fatalf("policies list failed: %v", err)
	}
	if !strings.Contains(out, "ops-hygiene") || !strings.Contains(out, "home-ops") {
		t.Fatalf("unexpected policies table:\n%s", out)
	}
	mock.mu.Lock()
	if mock.requests[len(mock.requests)-1].Query != "namespace=faber" {
		t.Fatalf("expected namespace=faber query, got %q", mock.requests[len(mock.requests)-1].Query)
	}
	mock.mu.Unlock()

	out, _, err = runCLI(t, []string{"--server", srv.URL, "--json", "policies", "list"}, nil)
	if err != nil {
		t.Fatalf("policies list --json failed: %v", err)
	}
	var polResp ListPoliciesResponse
	if err := json.Unmarshal([]byte(out), &polResp); err != nil || polResp.Count != 1 {
		t.Fatalf("decode policies json: err=%v resp=%+v", err, polResp)
	}

	out, _, err = runCLI(t, []string{"--server", srv.URL, "repos", "list", "--namespace", "faber"}, nil)
	if err != nil {
		t.Fatalf("repos list failed: %v", err)
	}
	if !strings.Contains(out, "janpuc/home-ops") || !strings.Contains(out, "agent/") {
		t.Fatalf("unexpected repos table:\n%s", out)
	}

	out, _, err = runCLI(t, []string{"--server", srv.URL, "--json", "repos", "list"}, nil)
	if err != nil {
		t.Fatalf("repos list --json failed: %v", err)
	}
	var repoResp ListRepositoriesResponse
	if err := json.Unmarshal([]byte(out), &repoResp); err != nil || repoResp.Count != 1 {
		t.Fatalf("decode repos json: err=%v resp=%+v", err, repoResp)
	}
}

func TestErrorHandlingAndValidation(t *testing.T) {
	srv, _ := newMockFaberAPI(t)

	// 404 returns APIError.
	_, _, err := runCLI(t, []string{"--server", srv.URL, "runs", "get", "missing"}, nil)
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusNotFound || apiErr.Message != "run not found" {
		t.Fatalf("expected 404 APIError, got %v", err)
	}

	// Missing subcommand and unknown subcommands.
	for _, tc := range [][]string{
		{},
		{"nope"},
		{"runs"},
		{"runs", "unknown"},
		{"runs", "get"},
		{"runs", "diff"},
		{"runs", "watch"},
		{"runs", "trigger"},
		{"runs", "cancel"},
		{"runs", "approve"},
		{"runs", "reject"},
		{"policies"},
		{"policies", "delete"},
		{"repos"},
		{"repos", "delete"},
		{"audit"},
		{"audit", "delete"},
		{"audit", "export", "--format", "xml"},
		{"--server", "ftp://invalid", "overview"},
	} {
		if _, _, err := runCLI(t, tc, nil); err == nil {
			t.Fatalf("expected error for args %v, got nil", tc)
		}
	}

	// Help commands succeed cleanly.
	for _, tc := range [][]string{
		{"help"},
		{"--help"},
		{"runs", "--help"},
		{"policies", "--help"},
		{"repos", "--help"},
		{"audit", "--help"},
	} {
		if _, _, err := runCLI(t, tc, nil); err != nil {
			t.Fatalf("expected nil error for help args %v, got %v", tc, err)
		}
	}

	// Ensure default server URL never references forbidden domain.
	if DefaultServerURL != "https://faber.example.com" {
		t.Fatalf("unexpected DefaultServerURL: %q", DefaultServerURL)
	}
	if strings.Contains(DefaultServerURL, "home-operations.com") {
		t.Fatal("DefaultServerURL must never reference home-operations.com")
	}
}

func TestAuditExportJSONLTableAndAuthToken(t *testing.T) {
	var (
		gotAuth   string
		gotQuery  string
		gotAccept string
	)
	ts := time.Date(2026, 11, 29, 2, 0, 0, 0, time.UTC)
	events := []AuditEvent{
		{
			Timestamp: ts,
			EventType: "approval.decided",
			Namespace: "faber",
			Policy:    "ops-hygiene",
			RunID:     "run-42",
			Actor:     "jan@example.com",
			Outcome:   "approved",
			Reason:    "lgtm",
		},
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/audit" {
			http.NotFound(w, r)
			return
		}
		gotAuth = r.Header.Get("Authorization")
		gotQuery = r.URL.RawQuery
		gotAccept = r.Header.Get("Accept")

		if r.URL.Query().Get("format") == "jsonl" {
			w.Header().Set("Content-Type", "application/x-ndjson")
			enc := json.NewEncoder(w)
			for _, ev := range events {
				if err := enc.Encode(ev); err != nil {
					t.Errorf("encode jsonl: %v", err)
				}
			}
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(AuditListResponse{Items: events, Count: len(events)}); err != nil {
			t.Errorf("encode json: %v", err)
		}
	}))
	defer srv.Close()

	// 1. Default format jsonl with --token and query filters.
	out, _, err := runCLI(t, []string{
		"--server", srv.URL,
		"--token", "oidc-jwt-123",
		"audit", "export",
		"--policy", "ops-hygiene",
		"--namespace", "faber",
		"--type", "approval.decided",
		"--since", "2026-11-29T00:00:00Z",
		"--limit", "25",
	}, nil)
	if err != nil {
		t.Fatalf("audit export jsonl failed: %v", err)
	}
	if gotAuth != "Bearer oidc-jwt-123" {
		t.Fatalf("Authorization = %q, want Bearer oidc-jwt-123", gotAuth)
	}
	if gotAccept != "application/x-ndjson" {
		t.Fatalf("Accept = %q, want application/x-ndjson", gotAccept)
	}
	for _, want := range []string{"policy=ops-hygiene", "namespace=faber", "eventType=approval.decided", "limit=25", "format=jsonl"} {
		if !strings.Contains(gotQuery, want) {
			t.Errorf("query %q missing %q", gotQuery, want)
		}
	}
	var decoded AuditEvent
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &decoded); err != nil {
		t.Fatalf("unmarshal jsonl output: %v (raw=%q)", err, out)
	}
	if decoded.Actor != "jan@example.com" || decoded.EventType != "approval.decided" {
		t.Fatalf("unexpected decoded audit event: %+v", decoded)
	}

	// 2. Table format using FABER_TOKEN env variable.
	out, _, err = runCLI(t, []string{
		"--server", srv.URL,
		"audit", "export",
		"--format", "table",
	}, map[string]string{"FABER_TOKEN": "env-tok-999"})
	if err != nil {
		t.Fatalf("audit export table failed: %v", err)
	}
	if gotAuth != "Bearer env-tok-999" {
		t.Fatalf("FABER_TOKEN Authorization = %q, want Bearer env-tok-999", gotAuth)
	}
	for _, want := range []string{"TIMESTAMP", "approval.decided", "jan@example.com", "ops-hygiene"} {
		if !strings.Contains(out, want) {
			t.Errorf("table output missing %q:\n%s", want, out)
		}
	}
}

func TestRunsRetryAndGetArtifacts(t *testing.T) {
	now := time.Date(2026, 11, 28, 21, 0, 0, 0, time.UTC)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/runs/run-failed/retry":
			w.WriteHeader(http.StatusCreated)
			if err := json.NewEncoder(w).Encode(TriggerRunResponse{
				RunID:            "run-retry-2",
				Name:             "ops-hygiene-retry-2",
				Namespace:        "faber",
				PolicyName:       "ops-hygiene",
				Phase:            "Pending",
				RetriedFromRunID: "run-failed",
			}); err != nil {
				t.Errorf("encode retry response: %v", err)
			}
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/runs/run-failed":
			if err := json.NewEncoder(w).Encode(RunDetailResponse{
				Run: RunRecord{
					ID:         "run-failed",
					Namespace:  "faber",
					Name:       "ops-hygiene-failed",
					PolicyName: "ops-hygiene",
					Phase:      "Failed",
					StartedAt:  now,
				},
				Steps: []RunStep{
					{
						ID:          "step-1",
						RunID:       "run-failed",
						Seq:         1,
						Kind:        "validator",
						Name:        "helm-lint",
						PayloadJSON: `{"error":"chart lint failed","exitCode":1}`,
						DurationMs:  420,
						CreatedAt:   now,
					},
				},
				Artifacts: []ArtifactMeta{
					{
						ID:          "art-log-1",
						RunID:       "run-failed",
						Kind:        "validation_log",
						ContentType: "text/plain",
						SizeBytes:   2048,
						CreatedAt:   now,
					},
				},
			}); err != nil {
				t.Errorf("encode run detail response: %v", err)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	// runs retry table output
	out, _, err := runCLI(t, []string{"--server", srv.URL, "runs", "retry", "run-failed"}, nil)
	if err != nil {
		t.Fatalf("runs retry failed: %v", err)
	}
	for _, want := range []string{"Run ID:", "run-retry-2", "Retried From:", "run-failed"} {
		if !strings.Contains(out, want) {
			t.Errorf("runs retry output missing %q:\n%s", want, out)
		}
	}

	// runs retry --json
	out, _, err = runCLI(t, []string{"--server", srv.URL, "runs", "retry", "run-failed", "--json"}, nil)
	if err != nil {
		t.Fatalf("runs retry --json failed: %v", err)
	}
	var retryResp TriggerRunResponse
	if err := json.Unmarshal([]byte(out), &retryResp); err != nil || retryResp.RunID != "run-retry-2" || retryResp.RetriedFromRunID != "run-failed" {
		t.Fatalf("unexpected retry json: err=%v resp=%+v", err, retryResp)
	}

	// runs get prints step summaries and artifacts table
	out, _, err = runCLI(t, []string{"--server", srv.URL, "runs", "get", "run-failed"}, nil)
	if err != nil {
		t.Fatalf("runs get failed: %v", err)
	}
	for _, want := range []string{"SUMMARY", "error=chart lint failed", "ARTIFACT", "art-log-1", "validation_log", "2048B"} {
		if !strings.Contains(out, want) {
			t.Errorf("runs get output missing %q:\n%s", want, out)
		}
	}
}
