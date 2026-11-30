package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/faberops/faber/internal/cli"
)

func TestLearningListAndProposeCommands(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 11, 30, 20, 30, 0, 0, time.UTC)
	var (
		gotQuery      string
		gotProposeReq cli.LearningProposeRequest
		returnNoop    bool
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/learning":
			gotQuery = r.URL.RawQuery
			if err := json.NewEncoder(w).Encode(cli.LearningResponse{
				Enabled: true,
				Signals: []cli.LearningSignal{
					{
						ID:            "sig-111122223333",
						RepoNamespace: "faber",
						RepoName:      "home-ops",
						PolicyName:    "ops-hygiene",
						Source:        "pr_review",
						Actor:         "jan",
						Summary:       "PR #12 review",
						RuleCandidate: "Keep CiliumNetworkPolicy egress blocks sorted",
						Fingerprint:   "fp-1",
						CreatedAt:     now,
					},
				},
				Proposals: []cli.LearningProposal{
					{
						ID:            "prop-999988887777",
						RepoNamespace: "faber",
						RepoName:      "home-ops",
						RulesFile:     ".faber/rules.md",
						SignalIDs:     []string{"sig-0"},
						PRNumber:      42,
						PRURL:         "https://github.com/janpuc/home-ops/pull/42",
						Status:        "pr_opened",
						CreatedAt:     now,
						UpdatedAt:     now,
					},
				},
			}); err != nil {
				t.Errorf("encode learning response: %v", err)
			}
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/learning/propose":
			if err := json.NewDecoder(r.Body).Decode(&gotProposeReq); err != nil {
				t.Errorf("decode propose request: %v", err)
			}
			if returnNoop {
				w.WriteHeader(http.StatusOK)
				if err := json.NewEncoder(w).Encode(cli.LearningProposeResponse{
					Status: "noop",
					Reason: "cooldown active",
				}); err != nil {
					t.Errorf("encode noop response: %v", err)
				}
				return
			}
			w.WriteHeader(http.StatusCreated)
			if err := json.NewEncoder(w).Encode(cli.LearningProposeResponse{
				ID:            "prop-1234",
				RepoNamespace: "faber",
				RepoName:      gotProposeReq.Repo,
				RulesFile:     ".faber/rules.md",
				SignalIDs:     []string{"sig-111122223333"},
				PRNumber:      55,
				PRURL:         "https://github.com/janpuc/home-ops/pull/55",
				Status:        "pr_opened",
				CreatedAt:     now,
				UpdatedAt:     now,
			}); err != nil {
				t.Errorf("encode propose response: %v", err)
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	// 1. faberctl learning list table output + query filters.
	var stdout, stderr bytes.Buffer
	err := cli.Run(context.Background(), []string{
		"--server", srv.URL,
		"learning", "list", "--repo", "home-ops", "--namespace", "faber", "--unconsumed",
	}, cli.Options{Stdout: &stdout, Stderr: &stderr, HTTPClient: srv.Client()})
	if err != nil {
		t.Fatalf("learning list: %v (stderr=%s)", err, stderr.String())
	}
	if !strings.Contains(gotQuery, "repo=home-ops") || !strings.Contains(gotQuery, "namespace=faber") || !strings.Contains(gotQuery, "unconsumed=true") {
		t.Fatalf("unexpected query %q", gotQuery)
	}
	if !strings.Contains(stdout.String(), "Active Learning: enabled") || !strings.Contains(stdout.String(), "Keep CiliumNetworkPolicy") {
		t.Fatalf("unexpected table output:\n%s", stdout.String())
	}

	// 2. faberctl learning list --json.
	stdout.Reset()
	stderr.Reset()
	if err := cli.Run(context.Background(), []string{
		"--server", srv.URL,
		"learning", "list", "--json",
	}, cli.Options{Stdout: &stdout, Stderr: &stderr, HTTPClient: srv.Client()}); err != nil {
		t.Fatalf("learning list --json: %v", err)
	}
	var decoded cli.LearningResponse
	if err := json.Unmarshal(stdout.Bytes(), &decoded); err != nil {
		t.Fatalf("decode json list: %v", err)
	}
	if !decoded.Enabled || len(decoded.Signals) != 1 || len(decoded.Proposals) != 1 {
		t.Fatalf("unexpected JSON response: %+v", decoded)
	}

	// 3. faberctl learning propose --repo home-ops --namespace faber --force.
	stdout.Reset()
	stderr.Reset()
	if err := cli.Run(context.Background(), []string{
		"--server", srv.URL,
		"learning", "propose", "--repo", "home-ops", "--namespace", "faber", "--force",
	}, cli.Options{Stdout: &stdout, Stderr: &stderr, HTTPClient: srv.Client()}); err != nil {
		t.Fatalf("learning propose: %v", err)
	}
	if gotProposeReq.Repo != "home-ops" || gotProposeReq.Namespace != "faber" || !gotProposeReq.Force {
		t.Fatalf("unexpected propose request: %+v", gotProposeReq)
	}
	if !strings.Contains(stdout.String(), "https://github.com/janpuc/home-ops/pull/55") {
		t.Fatalf("unexpected propose output:\n%s", stdout.String())
	}

	// 4. faberctl learning propose noop + --json.
	returnNoop = true
	stdout.Reset()
	stderr.Reset()
	if err := cli.Run(context.Background(), []string{
		"--server", srv.URL,
		"learning", "propose", "--repo", "home-ops", "--json",
	}, cli.Options{Stdout: &stdout, Stderr: &stderr, HTTPClient: srv.Client()}); err != nil {
		t.Fatalf("learning propose noop: %v", err)
	}
	if !strings.Contains(stdout.String(), `"status": "noop"`) && !strings.Contains(stdout.String(), `"status":"noop"`) {
		t.Fatalf("expected noop JSON, got:\n%s", stdout.String())
	}

	// 5. Missing --repo fails cleanly.
	stdout.Reset()
	stderr.Reset()
	if err := cli.Run(context.Background(), []string{
		"--server", srv.URL,
		"learning", "propose",
	}, cli.Options{Stdout: &stdout, Stderr: &stderr, HTTPClient: srv.Client()}); err == nil {
		t.Fatal("expected error when --repo is omitted")
	}
}
