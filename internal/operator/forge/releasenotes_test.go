package forge_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/faberops/faber/internal/operator/forge"
)

func releaseNotesServer(t *testing.T, releases []map[string]any, authHeader *string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if authHeader != nil {
			*authHeader = r.Header.Get("Authorization")
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasPrefix(r.URL.Path, "/repos/faberops/demo/releases"):
			mustWriteReleaseNotesJSON(t, w, releases)
		case strings.HasPrefix(r.URL.Path, "/repos/faberops/demo/compare/"):
			mustWriteReleaseNotesJSON(t, w, map[string]any{
				"ahead_by": 4,
				"files": []map[string]any{
					{"filename": "charts/faber/values.yaml"},
					{"filename": "charts/faber/Chart.yaml"},
				},
			})
		default:
			http.Error(w, "unexpected request", http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func mustWriteReleaseNotesJSON(t *testing.T, w http.ResponseWriter, v any) {
	t.Helper()
	if err := json.NewEncoder(w).Encode(v); err != nil {
		t.Errorf("encode json: %v", err)
	}
}

func TestFetchReleaseNotesSelectsTagRange(t *testing.T) {
	t.Parallel()

	srv := releaseNotesServer(t, []map[string]any{
		{"tag_name": "v3.0.0", "name": "Three", "body": "Breaking change."},
		{"tag_name": "v2.1.0", "name": "Two One", "body": "Fixes."},
		{"tag_name": "v2.0.0", "name": "Two", "body": "Baseline."},
		{"tag_name": "v1.0.0", "name": "One", "body": "Old."},
	}, nil)

	notes, err := forge.FetchReleaseNotes(context.Background(), srv.Client(), forge.ReleaseNotesRequest{
		Owner:        "faberops",
		Repo:         "demo",
		FromTag:      "v2.0.0",
		ToTag:        "v3.0.0",
		AllowedHosts: []string{srv.Listener.Addr().String()},
		BaseURL:      srv.URL,
	})
	if err != nil {
		t.Fatalf("FetchReleaseNotes: %v", err)
	}
	if notes.Degraded {
		t.Fatalf("expected complete fetch, got degraded: %s", notes.Reason)
	}
	if len(notes.Releases) != 2 {
		t.Fatalf("expected two releases in range, got %d: %+v", len(notes.Releases), notes.Releases)
	}
	if notes.Releases[0].Tag != "v3.0.0" || notes.Releases[1].Tag != "v2.1.0" {
		t.Fatalf("unexpected release selection: %+v", notes.Releases)
	}
	if notes.Commits != 4 || notes.Files != 2 {
		t.Fatalf("unexpected compare summary: commits=%d files=%d", notes.Commits, notes.Files)
	}

	markdown := notes.Markdown()
	if !strings.Contains(markdown, "Untrusted upstream text") {
		t.Fatalf("markdown missing untrusted upstream notice:\n%s", markdown)
	}
	if !strings.Contains(markdown, "v3.0.0") || strings.Contains(markdown, "Baseline.") {
		t.Fatalf("markdown release range wrong:\n%s", markdown)
	}
}

func TestFetchReleaseNotesRefusesHostOutsideAllowlist(t *testing.T) {
	t.Parallel()

	srv := releaseNotesServer(t, []map[string]any{}, nil)

	_, err := forge.FetchReleaseNotes(context.Background(), srv.Client(), forge.ReleaseNotesRequest{
		Owner:        "faberops",
		Repo:         "demo",
		AllowedHosts: []string{"api.github.com"},
		BaseURL:      srv.URL,
	})
	if err == nil {
		t.Fatal("expected host outside the allowlist to be refused")
	}
	if !errors.Is(err, forge.ErrHostNotAllowed) {
		t.Fatalf("expected ErrHostNotAllowed, got %v", err)
	}
}

func TestFetchReleaseNotesTruncatesAtByteCap(t *testing.T) {
	t.Parallel()

	large := strings.Repeat("a", 4096)
	srv := releaseNotesServer(t, []map[string]any{
		{"tag_name": "v1.0.0", "name": "One", "body": large},
	}, nil)

	notes, err := forge.FetchReleaseNotes(context.Background(), srv.Client(), forge.ReleaseNotesRequest{
		Owner:        "faberops",
		Repo:         "demo",
		MaxBytes:     512,
		AllowedHosts: []string{srv.Listener.Addr().String()},
		BaseURL:      srv.URL,
	})
	if err != nil {
		t.Fatalf("FetchReleaseNotes: %v", err)
	}
	if !notes.Truncated {
		t.Fatal("expected truncated flag to be set")
	}
	if !notes.Degraded {
		t.Fatal("expected a truncated upstream response to degrade the fetch")
	}
}

func TestFetchReleaseNotesDegradesOnTimeout(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(200 * time.Millisecond)
		mustWriteReleaseNotesJSON(t, w, []map[string]any{})
	}))
	defer srv.Close()

	notes, err := forge.FetchReleaseNotes(context.Background(), srv.Client(), forge.ReleaseNotesRequest{
		Owner:        "faberops",
		Repo:         "demo",
		Timeout:      20 * time.Millisecond,
		AllowedHosts: []string{srv.Listener.Addr().String()},
		BaseURL:      srv.URL,
	})
	if err != nil {
		t.Fatalf("expected degraded fetch to return no error, got %v", err)
	}
	if !notes.Degraded {
		t.Fatal("expected degraded flag to be set")
	}
	if notes.Reason == "" {
		t.Fatal("expected degraded reason to be set")
	}
}

func TestFetchReleaseNotesDegradesOnUpstreamError(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusBadGateway)
	}))
	defer srv.Close()

	notes, err := forge.FetchReleaseNotes(context.Background(), srv.Client(), forge.ReleaseNotesRequest{
		Owner:        "faberops",
		Repo:         "demo",
		AllowedHosts: []string{srv.Listener.Addr().String()},
		BaseURL:      srv.URL,
	})
	if err != nil {
		t.Fatalf("expected degraded fetch to return no error, got %v", err)
	}
	if !notes.Degraded {
		t.Fatal("expected degraded flag to be set")
	}
	if !strings.Contains(notes.Reason, "502") {
		t.Fatalf("expected upstream status in reason, got %q", notes.Reason)
	}
}

func TestFetchReleaseNotesSendsNoAuthorizationHeader(t *testing.T) {
	t.Parallel()

	authHeader := ""
	srv := releaseNotesServer(t, []map[string]any{
		{"tag_name": "v1.0.0", "name": "One", "body": "Notes."},
	}, &authHeader)

	if _, err := forge.FetchReleaseNotes(context.Background(), srv.Client(), forge.ReleaseNotesRequest{
		Owner:        "faberops",
		Repo:         "demo",
		AllowedHosts: []string{srv.Listener.Addr().String()},
		BaseURL:      srv.URL,
	}); err != nil {
		t.Fatalf("FetchReleaseNotes: %v", err)
	}
	if authHeader != "" {
		t.Fatalf("expected no Authorization header, got %q", authHeader)
	}
}

func TestFetchReleaseNotesSanitizesControlCharacters(t *testing.T) {
	t.Parallel()

	srv := releaseNotesServer(t, []map[string]any{
		{"tag_name": "v1.0.0", "name": "One", "body": "safe\x00text\x07more"},
	}, nil)

	notes, err := forge.FetchReleaseNotes(context.Background(), srv.Client(), forge.ReleaseNotesRequest{
		Owner:        "faberops",
		Repo:         "demo",
		AllowedHosts: []string{srv.Listener.Addr().String()},
		BaseURL:      srv.URL,
	})
	if err != nil {
		t.Fatalf("FetchReleaseNotes: %v", err)
	}
	if len(notes.Releases) != 1 {
		t.Fatalf("expected one release, got %d", len(notes.Releases))
	}
	if strings.ContainsAny(notes.Releases[0].Body, "\x00\x07") {
		t.Fatalf("expected control characters to be stripped, got %q", notes.Releases[0].Body)
	}
}
