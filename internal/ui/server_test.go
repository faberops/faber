package ui

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/janpuc/faber/internal/store"
)

func newTestServer(t *testing.T) (*Server, *store.SQLiteStore) {
	t.Helper()
	st, err := store.OpenSQLite(context.Background(), store.SQLiteOptions{
		Path: filepath.Join(t.TempDir(), "ui.db"),
	})
	if err != nil {
		t.Fatalf("OpenSQLite failed: %v", err)
	}
	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Errorf("close store failed: %v", err)
		}
	})

	srv, err := NewServer(ServerConfig{
		Version: "test",
		Store:   st,
	})
	if err != nil {
		t.Fatalf("NewServer failed: %v", err)
	}
	return srv, st
}

func TestAPIHealthAndRuns(t *testing.T) {
	srv, st := newTestServer(t)

	// Health endpoint.
	req := httptest.NewRequest(http.MethodGet, "/api/v1/health", nil)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/health status = %d, want 200", rec.Code)
	}

	// Empty runs list returns [] rather than null.
	req = httptest.NewRequest(http.MethodGet, "/api/v1/runs", nil)
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/runs status = %d, want 200", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), `"items":[]`) {
		t.Fatalf("expected empty items array, got: %s", rec.Body.String())
	}

	// Seed a run and query it via list and detail endpoints.
	if err := st.CreateRun(context.Background(), &store.Run{
		ID:         "run-ui-1",
		Namespace:  "faber",
		Name:       "ops-hygiene-ui-1",
		PolicyName: "ops-hygiene",
		RepoName:   "home-ops",
		Phase:      "Succeeded",
		Tier:       1,
	}); err != nil {
		t.Fatalf("CreateRun: %v", err)
	}

	req = httptest.NewRequest(http.MethodGet, "/api/v1/runs?policy=ops-hygiene&tier=1", nil)
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/runs filtered status = %d", rec.Code)
	}
	var listResp struct {
		Items []store.Run `json:"items"`
		Count int         `json:"count"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &listResp); err != nil {
		t.Fatalf("decode list response: %v", err)
	}
	if listResp.Count != 1 || len(listResp.Items) != 1 || listResp.Items[0].ID != "run-ui-1" {
		t.Fatalf("unexpected list response: %+v", listResp)
	}

	req = httptest.NewRequest(http.MethodGet, "/api/v1/runs/run-ui-1", nil)
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/runs/run-ui-1 status = %d", rec.Code)
	}
}

func TestAPIEventsSSEStream(t *testing.T) {
	srv, st := newTestServer(t)

	if err := st.CreateRun(context.Background(), &store.Run{
		ID:         "run-sse",
		Namespace:  "faber",
		Name:       "run-sse",
		PolicyName: "ops-hygiene",
		RepoName:   "home-ops",
		Phase:      "Running",
	}); err != nil {
		t.Fatalf("CreateRun: %v", err)
	}

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	reqCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, ts.URL+"/api/v1/events?runId=run-sse", nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET /api/v1/events: %v", err)
	}
	defer func() {
		if err := resp.Body.Close(); err != nil {
			t.Errorf("close response body: %v", err)
		}
	}()

	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("Content-Type = %q, want text/event-stream", ct)
	}

	// Publish a live event after the stream is connected.
	pubErrCh := make(chan error, 1)
	go func() {
		time.Sleep(50 * time.Millisecond)
		_, err := st.Publish(context.Background(), store.RunEvent{
			RunID:       "run-sse",
			PolicyName:  "ops-hygiene",
			Type:        "run.step",
			PayloadJSON: `{"seq":1}`,
		})
		pubErrCh <- err
	}()

	scanner := bufio.NewScanner(resp.Body)
	var lines []string
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			break
		}
		lines = append(lines, line)
	}
	if err := scanner.Err(); err != nil {
		t.Fatalf("scan SSE stream: %v", err)
	}
	if err := <-pubErrCh; err != nil {
		t.Fatalf("Publish SSE event: %v", err)
	}
	joined := strings.Join(lines, "\n")
	if !strings.Contains(joined, "event: run.step") || !strings.Contains(joined, `"runId":"run-sse"`) {
		t.Fatalf("unexpected SSE frame:\n%s", joined)
	}
}
