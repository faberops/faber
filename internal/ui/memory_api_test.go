package ui

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/faberops/faber/internal/observability"
	"github.com/faberops/faber/internal/store"
)

func TestMemoryEndpointsListSearchPromoteForgetAndOpenAPI(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	st, err := store.OpenSQLite(ctx, store.SQLiteOptions{
		Path: filepath.Join(t.TempDir(), "memory-api.db"),
	})
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Errorf("close sqlite: %v", err)
		}
	})

	now := time.Date(2026, 12, 1, 16, 0, 0, 0, time.UTC)
	if err := st.PutMemoryEntry(ctx, &store.MemoryEntry{
		ID:              "mem-1",
		TenantNamespace: "team-a",
		AutomationName:  "oom-fixer",
		Tier:            store.MemoryTierBronze,
		Source:          "learned_fact",
		Summary:         "flaresolverr chromium flag note",
		Content:         "Avoid headless-old flag on flaresolverr pods",
		CreatedAt:       now,
		UpdatedAt:       now,
	}); err != nil {
		t.Fatalf("PutMemoryEntry mem-1: %v", err)
	}
	if err := st.PutMemoryEntry(ctx, &store.MemoryEntry{
		ID:              "mem-child",
		TenantNamespace: "team-a",
		AutomationName:  "oom-fixer",
		Tier:            store.MemoryTierSilver,
		Source:          "auto_verified",
		Summary:         "Derived child entry",
		Content:         "Child memory derived from mem-1",
		ParentID:        "mem-1",
		CreatedAt:       now.Add(time.Minute),
		UpdatedAt:       now.Add(time.Minute),
	}); err != nil {
		t.Fatalf("PutMemoryEntry mem-child: %v", err)
	}
	if err := st.PutMemoryEntry(ctx, &store.MemoryEntry{
		ID:              "mem-other",
		TenantNamespace: "team-b",
		AutomationName:  "oom-fixer",
		Tier:            store.MemoryTierGold,
		Source:          "pinned",
		Summary:         "Other tenant memory",
		Content:         "Should be hidden when watching only team-a",
		CreatedAt:       now,
		UpdatedAt:       now,
	}); err != nil {
		t.Fatalf("PutMemoryEntry mem-other: %v", err)
	}

	audit, err := observability.NewAuditLogger(observability.AuditLoggerConfig{})
	if err != nil {
		t.Fatalf("NewAuditLogger: %v", err)
	}

	srv, err := NewServer(ServerConfig{
		Store:           st,
		Audit:           audit,
		MemoryEnabled:   true,
		WatchNamespaces: []string{"team-a"},
		UIReadOnly:      true,
		Now:             func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	// 1. GET /api/v1/memory respects watchNamespaces (only team-a).
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/memory", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/memory status=%d body=%s", rec.Code, rec.Body.String())
	}
	var listResp MemoryListResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &listResp); err != nil {
		t.Fatalf("decode list response: %v", err)
	}
	if !listResp.Enabled || len(listResp.Entries) != 2 {
		t.Fatalf("expected enabled=true and 2 entries in team-a, got %+v", listResp)
	}

	// 2. GET /api/v1/memory?q=flaresolverr runs FTS5 search.
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/memory?q=flaresolverr", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/memory?q= status=%d body=%s", rec.Code, rec.Body.String())
	}
	var searchResp MemoryListResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &searchResp); err != nil {
		t.Fatalf("decode search response: %v", err)
	}
	if len(searchResp.Entries) != 1 || searchResp.Entries[0].ID != "mem-1" {
		t.Fatalf("expected search hit mem-1, got %+v", searchResp.Entries)
	}

	// 3. UIReadOnly blocks UI-origin mutations on promote and delete with 403.
	uiPromReq := httptest.NewRequest(http.MethodPost, "/api/v1/memory/mem-1/promote", nil)
	uiPromReq.Header.Set("X-Faber-Origin", "ui")
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, uiPromReq)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for read-only UI promote, got %d", rec.Code)
	}
	uiDelReq := httptest.NewRequest(http.MethodDelete, "/api/v1/memory/mem-1", nil)
	uiDelReq.Header.Set("X-Faber-Origin", "ui")
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, uiDelReq)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for read-only UI delete, got %d", rec.Code)
	}

	// 4. Non-watched tenant mutation is refused with 403.
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/memory/mem-other/promote", nil))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for unwatched namespace promote, got %d", rec.Code)
	}

	// 5. POST /api/v1/memory/{id}/promote pins mem-1 to Gold.
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/memory/mem-1/promote", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("POST promote status=%d body=%s", rec.Code, rec.Body.String())
	}
	var promoted store.MemoryEntry
	if err := json.Unmarshal(rec.Body.Bytes(), &promoted); err != nil {
		t.Fatalf("decode promoted entry: %v", err)
	}
	if promoted.Tier != store.MemoryTierGold {
		t.Fatalf("expected Gold tier after promote, got %s", promoted.Tier)
	}

	// 6. DELETE /api/v1/memory/{id} cascades to mem-child and purges FTS5.
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, "/api/v1/memory/mem-1", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("DELETE memory status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, err := st.GetMemoryEntry(ctx, "mem-child"); err == nil {
		t.Fatal("expected mem-child cascade-deleted")
	}

	// 7. Deleting missing entry returns 404.
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, "/api/v1/memory/mem-1", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 on second delete, got %d", rec.Code)
	}

	// 8. OpenAPI document advertises all three memory endpoints.
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/openapi.json", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /openapi.json status=%d", rec.Code)
	}
	var doc map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
		t.Fatalf("decode openapi: %v", err)
	}
	paths, ok := doc["paths"].(map[string]any)
	if !ok {
		t.Fatalf("OpenAPI paths missing or not an object: %T", doc["paths"])
	}
	for _, p := range []string{"/api/v1/memory", "/api/v1/memory/{id}/promote", "/api/v1/memory/{id}"} {
		if _, ok := paths[p]; !ok {
			t.Fatalf("OpenAPI missing path %s", p)
		}
	}
}
