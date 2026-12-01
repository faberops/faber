package ui

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/faberops/faber/internal/store"
)

func TestScorecardV2APIJSONAndMarkdownExport(t *testing.T) {
	st := newCatalogTestStore(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)

	f1 := now.Add(-1*time.Hour + 35*time.Second)
	if err := st.CreateRun(ctx, &store.Run{
		ID:         "api-sc-1",
		Namespace:  "faber",
		Name:       "run-1",
		PolicyName: "oomkill-rightsizer",
		RepoName:   "cluster-gitops",
		Phase:      "Succeeded",
		DryRun:     true,
		Steps:      2,
		CostUSD:    0.04,
		PRVerified: true,
		PRState:    "merged",
		OutputJSON: `{"shadowMode":true,"proposedActions":["open_pr"]}`,
		StartedAt:  now.Add(-1 * time.Hour),
		FinishedAt: &f1,
		UpdatedAt:  f1,
	}); err != nil {
		t.Fatalf("CreateRun: %v", err)
	}

	srv, err := NewServer(ServerConfig{Store: st})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	// JSON endpoint returns v2 scorecard metrics.
	recJSON := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recJSON, httptest.NewRequest(http.MethodGet, "/api/v1/scorecard?days=7", nil))
	if recJSON.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/scorecard = %d: %s", recJSON.Code, recJSON.Body.String())
	}
	var card store.ShadowScorecard
	if err := json.Unmarshal(recJSON.Body.Bytes(), &card); err != nil {
		t.Fatalf("decode scorecard JSON: %v", err)
	}
	if card.VerifiedRuns != 1 || card.VerifiedOutcomes != 1 || card.VerifiedPrecision != 1.0 {
		t.Fatalf("unexpected verified precision: %+v", card)
	}
	if card.MedianTimeToBriefSeconds != 35.0 {
		t.Fatalf("MedianTimeToBriefSeconds = %f, want 35.0", card.MedianTimeToBriefSeconds)
	}
	if card.EstimatedSavingsUSD < 3.95 {
		t.Fatalf("EstimatedSavingsUSD = %f, want ~3.96", card.EstimatedSavingsUSD)
	}

	// Markdown export returns text/markdown with executive report headings.
	recMD := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recMD, httptest.NewRequest(http.MethodGet, "/api/v1/scorecard?days=7&format=markdown", nil))
	if recMD.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/scorecard?format=markdown = %d: %s", recMD.Code, recMD.Body.String())
	}
	if ct := recMD.Header().Get("Content-Type"); !strings.Contains(ct, "text/markdown") {
		t.Fatalf("Content-Type = %q, want text/markdown", ct)
	}
	md := recMD.Body.String()
	for _, want := range []string{"# Faber Shadow Scorecard (7-Day Executive Report)", "Verified Precision", "Median Time to Brief", "Pre-Check Skip Rate", "Estimated Savings vs SaaS"} {
		if !strings.Contains(md, want) {
			t.Errorf("markdown export missing %q:\n%s", want, md)
		}
	}

	// Invalid format returns HTTP 400.
	recBad := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recBad, httptest.NewRequest(http.MethodGet, "/api/v1/scorecard?days=7&format=xml", nil))
	if recBad.Code != http.StatusBadRequest {
		t.Fatalf("GET /api/v1/scorecard?format=xml = %d, want 400", recBad.Code)
	}
}
