package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestTrustPromoteCLI(t *testing.T) {
	t.Parallel()

	var (
		gotMethod string
		gotPath   string
		gotNS     string
		gotBody   PromoteTrustRequest
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotPath = r.URL.Path
		gotNS = r.URL.Query().Get("namespace")
		if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
			t.Errorf("decode request body: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(PromoteTrustResponse{
			Promoted:   true,
			Automation: "gitops-dependency-upgrader",
			Namespace:  "faber",
			Actions: []PromotedActionTrust{
				{
					Action:         "open-upgrade-pr",
					PreviousEarned: "HITL",
					Earned:         "AITL",
					Effective:      "AITL",
				},
			},
		}); err != nil {
			t.Errorf("encode response: %v", err)
		}
	}))
	defer srv.Close()

	var stdout, stderr bytes.Buffer
	err := Run(context.Background(), []string{
		"--server", srv.URL,
		"trust", "promote", "gitops-dependency-upgrader",
		"--namespace", "faber",
		"--action", "open-upgrade-pr",
		"--level", "AITL",
		"--reason", "verified upgrades",
	}, Options{Stdout: &stdout, Stderr: &stderr, Version: "test"})
	if err != nil {
		t.Fatalf("trust promote failed: %v (stderr=%s)", err, stderr.String())
	}
	if gotMethod != http.MethodPost || gotPath != "/api/v1/automations/gitops-dependency-upgrader/trust/promote" || gotNS != "faber" {
		t.Fatalf("unexpected request: method=%s path=%s ns=%q", gotMethod, gotPath, gotNS)
	}
	if gotBody.Action != "open-upgrade-pr" || gotBody.Level != "AITL" || gotBody.Reason != "verified upgrades" {
		t.Fatalf("unexpected request body: %+v", gotBody)
	}
	if !strings.Contains(stdout.String(), "Trust Promoted: faber/gitops-dependency-upgrader") || !strings.Contains(stdout.String(), "open-upgrade-pr: HITL -> AITL (effective AITL)") {
		t.Fatalf("unexpected stdout: %q", stdout.String())
	}
}
