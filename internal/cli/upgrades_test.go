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

func TestFaberctlUpgradesCommands(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 2, 14, 0, 0, 0, time.UTC)
	var lastPath, lastMethod string
	var lastBody map[string]any

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lastPath = r.URL.Path
		lastMethod = r.Method
		lastBody = nil
		if r.Body != nil {
			if err := json.NewDecoder(r.Body).Decode(&lastBody); err != nil {
				lastBody = nil
			}
		}
		w.Header().Set("Content-Type", "application/json")
		writeResp := func(v any) {
			if err := json.NewEncoder(w).Encode(v); err != nil {
				t.Errorf("encode test response: %v", err)
			}
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/upgrades":
			writeResp(UpgradesListResponse{
				Observations: []UpgradeObservationView{
					{
						TenantNamespace:  "faber",
						Repo:             "acme/gitops",
						Manager:          "k8s-image",
						PackageName:      "ghcr.io/acme/web",
						Version:          "1.2.1",
						FirstSeenAt:      now,
						UpdatedAt:        now,
						SoakStatus:       "soaking",
						SoakRemainingSec: 3600,
						ClusterHealth:    "healthy",
					},
				},
				ActiveRuns: []UpgradeActiveRunView{
					{
						RunID:       "run-1",
						Name:        "upgrade-1",
						Namespace:   "faber",
						Automation:  "gitops-upgrades",
						PackageName: "ghcr.io/acme/api",
						Phase:       "WaitingApproval",
						PRNumber:    15,
						PRState:     "open",
						StartedAt:   now,
					},
				},
				Quarantines: []VersionQuarantineView{
					{
						ID:              "q-123",
						TenantNamespace: "faber",
						Repo:            "acme/gitops",
						PackageName:     "ghcr.io/acme/bad",
						Version:         "2.0.0",
						Reason:          "crashloop",
						CreatedAt:       now,
					},
				},
				Summary: UpgradesSummary{
					Observations: 1,
					Soaking:      1,
					ActiveRuns:   1,
					OpenPRs:      1,
					Quarantines:  1,
				},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/upgrades/quarantine":
			w.WriteHeader(http.StatusCreated)
			writeResp(VersionQuarantineView{
				ID:              "q-999",
				TenantNamespace: "faber",
				Repo:            "acme/gitops",
				PackageName:     "ghcr.io/acme/web",
				Version:         "1.2.1",
				Reason:          "regression",
				CreatedAt:       now,
			})
		case r.Method == http.MethodDelete && r.URL.Path == "/api/v1/upgrades/quarantine/q-999":
			writeResp(UpgradeQuarantineDeleteResponse{
				Status: "deleted",
				ID:     "q-999",
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/upgrades/trigger":
			w.WriteHeader(http.StatusCreated)
			writeResp(UpgradeTriggerResponse{
				Status:        "triggered",
				Namespace:     "faber",
				Automation:    "gitops-upgrades",
				RunName:       "gitops-upgrades-manual-1",
				PackageName:   "ghcr.io/acme/web",
				TargetVersion: "1.2.1",
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer ts.Close()

	runCLI := func(args ...string) (string, error) {
		var out, errBuf bytes.Buffer
		full := append([]string{"--server", ts.URL}, args...)
		err := Run(context.Background(), full, Options{Stdout: &out, Stderr: &errBuf, HTTPClient: ts.Client()})
		return out.String(), err
	}

	// 1. upgrades list (text and --json)
	txt, err := runCLI("upgrades", "list", "--namespace", "faber")
	if err != nil {
		t.Fatalf("upgrades list: %v", err)
	}
	for _, want := range []string{"observations=1", "ghcr.io/acme/web", "upgrade-1", "q-123"} {
		if !strings.Contains(txt, want) {
			t.Fatalf("upgrades list output missing %q:\n%s", want, txt)
		}
	}

	jsonOut, err := runCLI("upgrades", "list", "--json")
	if err != nil {
		t.Fatalf("upgrades list --json: %v", err)
	}
	var decoded UpgradesListResponse
	if err := json.Unmarshal([]byte(jsonOut), &decoded); err != nil || decoded.Summary.Quarantines != 1 {
		t.Fatalf("decode upgrades list json: %v (%s)", err, jsonOut)
	}

	// 2. upgrades quarantine
	qOut, err := runCLI("upgrades", "quarantine", "--repo", "acme/gitops", "--package", "ghcr.io/acme/web", "--version", "1.2.1", "--reason", "regression", "--ttl", "168h")
	if err != nil {
		t.Fatalf("upgrades quarantine: %v", err)
	}
	if lastMethod != http.MethodPost || lastPath != "/api/v1/upgrades/quarantine" || lastBody["version"] != "1.2.1" {
		t.Fatalf("unexpected quarantine request: %s %s %+v", lastMethod, lastPath, lastBody)
	}
	if !strings.Contains(qOut, "q-999") {
		t.Fatalf("expected quarantine ID in output: %s", qOut)
	}

	// 3. upgrades unquarantine
	uOut, err := runCLI("upgrades", "unquarantine", "q-999")
	if err != nil {
		t.Fatalf("upgrades unquarantine: %v", err)
	}
	if lastMethod != http.MethodDelete || lastPath != "/api/v1/upgrades/quarantine/q-999" {
		t.Fatalf("unexpected unquarantine request: %s %s", lastMethod, lastPath)
	}
	if !strings.Contains(uOut, "q-999") {
		t.Fatalf("expected q-999 in unquarantine output: %s", uOut)
	}

	// 4. upgrades trigger (--json)
	tOut, err := runCLI("upgrades", "trigger", "--package", "ghcr.io/acme/web", "--version", "1.2.1", "--json")
	if err != nil {
		t.Fatalf("upgrades trigger: %v", err)
	}
	if lastMethod != http.MethodPost || lastPath != "/api/v1/upgrades/trigger" || lastBody["packageName"] != "ghcr.io/acme/web" {
		t.Fatalf("unexpected trigger request: %s %s %+v", lastMethod, lastPath, lastBody)
	}
	var trigResp UpgradeTriggerResponse
	if err := json.Unmarshal([]byte(tOut), &trigResp); err != nil || trigResp.RunName != "gitops-upgrades-manual-1" {
		t.Fatalf("decode trigger json: %v (%s)", err, tOut)
	}
}
