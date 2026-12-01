package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestV140CLIOriginHeaderPauseResumeAndScorecard(t *testing.T) {
	var (
		origins    []string
		pauseReqs  []SystemPauseRequest
		daysParams []string
	)
	now := time.Date(2026, 11, 30, 14, 0, 0, 0, time.UTC)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origins = append(origins, r.Header.Get("X-Faber-Origin"))
		w.Header().Set("Content-Type", "application/json")

		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/system/pause":
			var req SystemPauseRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			pauseReqs = append(pauseReqs, req)
			if err := json.NewEncoder(w).Encode(SystemPauseState{
				Paused:    req.Paused,
				Reason:    req.Reason,
				Actor:     "jan@example.com",
				UpdatedAt: now,
			}); err != nil {
				t.Errorf("encode pause response: %v", err)
			}
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/scorecard":
			daysParams = append(daysParams, r.URL.Query().Get("days"))
			if r.URL.Query().Get("format") == "markdown" {
				w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
				if _, err := w.Write([]byte("# Faber Shadow Scorecard (7-Day Executive Report)\n")); err != nil {
					t.Errorf("write scorecard markdown: %v", err)
				}
				return
			}
			if err := json.NewEncoder(w).Encode(ShadowScorecard{
				WindowDays:               7,
				TotalRuns:                12,
				ShadowRuns:               9,
				ProposedActions:          6,
				TotalCostUSD:             0.185,
				ModelSpendUSD:            0.185,
				CostPerRunUSD:            0.0154,
				SaaSBenchmarkPerRunUSD:   4.00,
				SaaSBenchmarkTotalUSD:    48.00,
				EstimatedSavingsUSD:      47.815,
				VerifiedRuns:             4,
				VerifiedOutcomes:         4,
				VerifiedPrecision:        1.0,
				MedianTimeToBriefSeconds: 32.5,
				HumanAckBaselineSeconds:  900,
				TimeSavedVsHumanSeconds:  867.5,
				PreCheckSkippedTriggers:  3,
				PreCheckSkipRate:         0.25,
				ByPolicy: []PolicyShadowSummary{
					{
						PolicyName:      "cert-watch",
						Namespace:       "faber",
						Runs:            9,
						ProposedActions: 6,
						CostUSD:         0.185,
					},
				},
			}); err != nil {
				t.Errorf("encode scorecard response: %v", err)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	// 1. pause without --all fails cleanly.
	var errOut bytes.Buffer
	err := Run(context.Background(), []string{"--server", srv.URL, "pause"}, Options{
		Stdout: &bytes.Buffer{},
		Stderr: &errOut,
	})
	if err == nil || !strings.Contains(err.Error(), "--all") {
		t.Fatalf("expected --all required error, got %v", err)
	}

	// 2. pause --all --reason "..." succeeds and sends X-Faber-Origin: cli.
	var pauseOut bytes.Buffer
	if err := Run(context.Background(), []string{"--server", srv.URL, "pause", "--all", "--reason", "db failover"}, Options{
		Stdout: &pauseOut,
		Stderr: &bytes.Buffer{},
	}); err != nil {
		t.Fatalf("faberctl pause --all failed: %v", err)
	}
	if !strings.Contains(pauseOut.String(), "PAUSED") || !strings.Contains(pauseOut.String(), "db failover") {
		t.Fatalf("unexpected pause output: %s", pauseOut.String())
	}

	// 3. resume --all --reason "..." succeeds.
	var resumeOut bytes.Buffer
	if err := Run(context.Background(), []string{"--server", srv.URL, "resume", "--all", "--reason", "failover done"}, Options{
		Stdout: &resumeOut,
		Stderr: &bytes.Buffer{},
	}); err != nil {
		t.Fatalf("faberctl resume --all failed: %v", err)
	}
	if !strings.Contains(resumeOut.String(), "ACTIVE") || !strings.Contains(resumeOut.String(), "failover done") {
		t.Fatalf("unexpected resume output: %s", resumeOut.String())
	}

	// 4. scorecard table output and --json output.
	var cardTableOut bytes.Buffer
	if err := Run(context.Background(), []string{"--server", srv.URL, "scorecard", "--days", "7"}, Options{
		Stdout: &cardTableOut,
		Stderr: &bytes.Buffer{},
	}); err != nil {
		t.Fatalf("faberctl scorecard failed: %v", err)
	}
	tableText := cardTableOut.String()
	for _, want := range []string{"Shadow Mode Scorecard (7d)", "Shadow Runs: 9", "Proposed Actions: 6", "cert-watch", "$0.1850"} {
		if !strings.Contains(tableText, want) {
			t.Fatalf("expected scorecard table to contain %q, got:\n%s", want, tableText)
		}
	}

	var cardJSONOut bytes.Buffer
	if err := Run(context.Background(), []string{"--server", srv.URL, "scorecard", "--days", "14", "--json"}, Options{
		Stdout: &cardJSONOut,
		Stderr: &bytes.Buffer{},
	}); err != nil {
		t.Fatalf("faberctl scorecard --json failed: %v", err)
	}
	var decodedCard ShadowScorecard
	if err := json.Unmarshal(cardJSONOut.Bytes(), &decodedCard); err != nil {
		t.Fatalf("decode scorecard --json output: %v", err)
	}
	if decodedCard.ShadowRuns != 9 || decodedCard.ProposedActions != 6 {
		t.Fatalf("unexpected scorecard json: %+v", decodedCard)
	}

	var cardMDOut bytes.Buffer
	if err := Run(context.Background(), []string{"--server", srv.URL, "scorecard", "--days", "7", "-o", "markdown"}, Options{
		Stdout: &cardMDOut,
		Stderr: &bytes.Buffer{},
	}); err != nil {
		t.Fatalf("faberctl scorecard -o markdown failed: %v", err)
	}
	if !strings.Contains(cardMDOut.String(), "# Faber Shadow Scorecard (7-Day Executive Report)") {
		t.Fatalf("unexpected scorecard markdown output:\n%s", cardMDOut.String())
	}

	// Verify every HTTP request carried X-Faber-Origin: cli.
	if len(origins) != 5 {
		t.Fatalf("expected 5 HTTP requests, got %d", len(origins))
	}
	for i, origin := range origins {
		if origin != "cli" {
			t.Fatalf("request %d missing X-Faber-Origin: cli, got %q", i, origin)
		}
	}
	if len(pauseReqs) != 2 || !pauseReqs[0].Paused || pauseReqs[1].Paused {
		t.Fatalf("unexpected pause requests: %+v", pauseReqs)
	}
	if len(daysParams) != 3 || daysParams[0] != "7" || daysParams[1] != "14" || daysParams[2] != "7" {
		t.Fatalf("unexpected scorecard days query params: %v", daysParams)
	}
}
