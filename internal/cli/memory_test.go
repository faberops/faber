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

func TestMemoryCLICommands(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 1, 16, 0, 0, 0, time.UTC)
	var (
		lastQuery   string
		lastMethod  string
		lastPath    string
		deleteCount int
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lastMethod = r.Method
		lastPath = r.URL.Path
		lastQuery = r.URL.RawQuery
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/memory":
			resp := MemoryListResponse{
				Enabled: true,
				Entries: []MemoryEntry{
					{
						ID:                 "mem-1234567890",
						TenantNamespace:    "team-a",
						AutomationName:     "oom-fixer",
						Tier:               "gold",
						Source:             "pr_remember",
						Summary:            "Keep flaresolverr above 1Gi",
						Content:            "Keep flaresolverr memory >= 1Gi",
						ReinforcementCount: 2,
						CreatedAt:          now,
						UpdatedAt:          now,
					},
				},
			}
			if err := json.NewEncoder(w).Encode(resp); err != nil {
				t.Errorf("encode memory list response: %v", err)
			}
		case r.Method == http.MethodDelete && r.URL.Path == "/api/v1/memory/mem-1234567890":
			deleteCount++
			if err := json.NewEncoder(w).Encode(MemoryDeleteResponse{
				Status: "deleted",
				ID:     "mem-1234567890",
			}); err != nil {
				t.Errorf("encode memory delete response: %v", err)
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	runCLI := func(args ...string) (string, error) {
		var out, errBuf bytes.Buffer
		err := Run(context.Background(), append([]string{"--server", srv.URL}, args...), Options{
			Stdout:     &out,
			Stderr:     &errBuf,
			HTTPClient: srv.Client(),
		})
		return out.String(), err
	}

	// 1. faberctl memory list
	out, err := runCLI("memory", "list", "--namespace", "team-a", "--tier", "gold", "--limit", "10")
	if err != nil {
		t.Fatalf("memory list: %v", err)
	}
	if !strings.Contains(out, "Operational Memory: enabled") || !strings.Contains(out, "Keep flaresolverr above 1Gi") {
		t.Fatalf("unexpected memory list output:\n%s", out)
	}
	if !strings.Contains(lastQuery, "namespace=team-a") || !strings.Contains(lastQuery, "tier=gold") {
		t.Fatalf("unexpected list query: %s", lastQuery)
	}

	// 2. faberctl memory search
	out, err = runCLI("memory", "search", "flaresolverr", "--namespace", "team-a", "--include-bronze=false", "--json")
	if err != nil {
		t.Fatalf("memory search: %v", err)
	}
	if !strings.Contains(out, `"tenantNamespace": "team-a"`) && !strings.Contains(out, `"tenantNamespace":"team-a"`) {
		t.Fatalf("expected JSON memory search output, got:\n%s", out)
	}
	if !strings.Contains(lastQuery, "q=flaresolverr") || !strings.Contains(lastQuery, "includeBronze=false") {
		t.Fatalf("unexpected search query: %s", lastQuery)
	}

	// 3. faberctl memory forget
	out, err = runCLI("memory", "forget", "mem-1234567890")
	if err != nil {
		t.Fatalf("memory forget: %v", err)
	}
	if lastMethod != http.MethodDelete || lastPath != "/api/v1/memory/mem-1234567890" || deleteCount != 1 {
		t.Fatalf("unexpected forget request: method=%s path=%s count=%d", lastMethod, lastPath, deleteCount)
	}
	if !strings.Contains(out, "Forgotten memory entry mem-1234567890") {
		t.Fatalf("unexpected forget output: %s", out)
	}

	// 4. Missing query / missing id fail cleanly.
	if _, err := runCLI("memory", "search"); err == nil {
		t.Fatal("expected error when memory search has no query")
	}
	if _, err := runCLI("memory", "forget"); err == nil {
		t.Fatal("expected error when memory forget has no id")
	}
}
