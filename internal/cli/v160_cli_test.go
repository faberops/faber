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

func TestCLIClustersAndFleetCommands(t *testing.T) {
	now := time.Date(2026, 12, 1, 15, 0, 0, 0, time.UTC)

	var lastApproveBody FleetDecisionRequest
	var lastRejectBody FleetDecisionRequest

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/clusters":
			if err := json.NewEncoder(w).Encode([]ClusterView{
				{
					Name:              "prod-eu",
					Namespace:         "faber",
					Mode:              "endpoint",
					Endpoint:          "https://prod-eu.internal:6443",
					ReadOnly:          true,
					Ready:             true,
					KubernetesVersion: "v1.34.12",
					LastCheckedAt:     &now,
				},
			}); err != nil {
				t.Errorf("encode clusters: %v", err)
			}
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/fleet/clusters":
			if err := json.NewEncoder(w).Encode([]FleetCluster{
				{
					ClusterID:       "spoke-eu",
					DisplayName:     "EU Prod",
					Region:          "eu-central-1",
					Version:         "v1.6.0",
					Status:          "online",
					LastHeartbeatAt: now,
				},
			}); err != nil {
				t.Errorf("encode fleet clusters: %v", err)
			}
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/fleet/runs":
			if r.URL.Query().Get("cluster") != "spoke-eu" || r.URL.Query().Get("status") != "WaitingApproval" || r.URL.Query().Get("limit") != "5" {
				http.Error(w, `{"error":"unexpected query filters"}`, http.StatusBadRequest)
				return
			}
			if err := json.NewEncoder(w).Encode([]FleetRunSummary{
				{
					ClusterID:     "spoke-eu",
					RunID:         "run-999",
					Namespace:     "payments",
					PolicyName:    "drift-fix",
					Phase:         "WaitingApproval",
					ApprovalState: "pending",
					Tier:          1,
					CostUSD:       0.0123,
					StartedAt:     now,
					UpdatedAt:     now,
				},
			}); err != nil {
				t.Errorf("encode fleet runs: %v", err)
			}
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/fleet/clusters/spoke-eu/runs/run-999/approve":
			if err := json.NewDecoder(r.Body).Decode(&lastApproveBody); err != nil {
				t.Errorf("decode approve body: %v", err)
			}
			w.WriteHeader(http.StatusAccepted)
			if err := json.NewEncoder(w).Encode(FleetCommand{
				ID:        "cmd-1",
				ClusterID: "spoke-eu",
				RunID:     "run-999",
				Action:    "approve",
				Actor:     "alice@example.com",
				Reason:    lastApproveBody.Reason,
				Status:    "pending",
				CreatedAt: now,
			}); err != nil {
				t.Errorf("encode approve command: %v", err)
			}
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/fleet/clusters/spoke-eu/runs/run-999/reject":
			if err := json.NewDecoder(r.Body).Decode(&lastRejectBody); err != nil {
				t.Errorf("decode reject body: %v", err)
			}
			w.WriteHeader(http.StatusAccepted)
			if err := json.NewEncoder(w).Encode(FleetCommand{
				ID:        "cmd-2",
				ClusterID: "spoke-eu",
				RunID:     "run-999",
				Action:    "reject",
				Actor:     "alice@example.com",
				Reason:    lastRejectBody.Reason,
				Status:    "pending",
				CreatedAt: now,
			}); err != nil {
				t.Errorf("encode reject command: %v", err)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(ts.Close)

	runCLI := func(args ...string) (string, error) {
		var out, errBuf bytes.Buffer
		fullArgs := append([]string{"--server", ts.URL}, args...)
		err := Run(context.Background(), fullArgs, Options{
			Version: "test",
			Stdout:  &out,
			Stderr:  &errBuf,
		})
		return out.String(), err
	}

	// 1. clusters list (table and -o json).
	out, err := runCLI("clusters", "list")
	if err != nil {
		t.Fatalf("clusters list: %v", err)
	}
	if !strings.Contains(out, "prod-eu") || !strings.Contains(out, "v1.34.12") {
		t.Fatalf("unexpected clusters list table: %s", out)
	}
	jsonOut, err := runCLI("clusters", "list", "-o", "json")
	if err != nil {
		t.Fatalf("clusters list -o json: %v", err)
	}
	if !strings.Contains(jsonOut, `"prod-eu"`) {
		t.Fatalf("unexpected clusters list json: %s", jsonOut)
	}

	// 2. fleet clusters (table and -o json).
	fcOut, err := runCLI("fleet", "clusters")
	if err != nil {
		t.Fatalf("fleet clusters: %v", err)
	}
	if !strings.Contains(fcOut, "spoke-eu") || !strings.Contains(fcOut, "online") {
		t.Fatalf("unexpected fleet clusters table: %s", fcOut)
	}
	fcJSON, err := runCLI("fleet", "clusters", "-o", "json")
	if err != nil {
		t.Fatalf("fleet clusters -o json: %v", err)
	}
	if !strings.Contains(fcJSON, `"spoke-eu"`) {
		t.Fatalf("unexpected fleet clusters json: %s", fcJSON)
	}

	// 3. fleet runs with filters.
	frOut, err := runCLI("fleet", "runs", "--cluster", "spoke-eu", "--status", "WaitingApproval", "--limit", "5")
	if err != nil {
		t.Fatalf("fleet runs: %v", err)
	}
	if !strings.Contains(frOut, "run-999") || !strings.Contains(frOut, "drift-fix") {
		t.Fatalf("unexpected fleet runs table: %s", frOut)
	}

	// 4. fleet approve and reject with positional args before --reason.
	appOut, err := runCLI("fleet", "approve", "spoke-eu", "run-999", "--reason", "looks good")
	if err != nil {
		t.Fatalf("fleet approve: %v", err)
	}
	if !strings.Contains(appOut, "cmd-1") || lastApproveBody.Reason != "looks good" {
		t.Fatalf("unexpected fleet approve output=%q body=%+v", appOut, lastApproveBody)
	}

	rejOut, err := runCLI("fleet", "reject", "spoke-eu", "run-999", "--reason", "too risky")
	if err != nil {
		t.Fatalf("fleet reject: %v", err)
	}
	if !strings.Contains(rejOut, "cmd-2") || lastRejectBody.Reason != "too risky" {
		t.Fatalf("unexpected fleet reject output=%q body=%+v", rejOut, lastRejectBody)
	}
}
