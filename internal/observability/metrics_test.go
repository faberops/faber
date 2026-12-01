package observability

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

func TestV150CorrelationAndLearningMetrics(t *testing.T) {
	t.Parallel()

	m := NewMetrics()

	// IncCorrelatedEvents adds positive counts and ignores non-positive values.
	m.IncCorrelatedEvents("pg-incident-guard", "signature", 11)
	m.IncCorrelatedEvents("pg-incident-guard", "signature", 3)
	m.IncCorrelatedEvents("pg-incident-guard", "signature", 0)
	m.IncCorrelatedEvents("pg-incident-guard", "signature", -5)
	m.IncCorrelatedEvents("ops-hygiene", "namespace", 2)

	if got := testutil.ToFloat64(m.CorrelatedEventsTotal.WithLabelValues("pg-incident-guard", "signature")); got != 14 {
		t.Fatalf("faber_correlated_events_total{pg-incident-guard,signature} = %v, want 14", got)
	}
	if got := testutil.ToFloat64(m.CorrelatedEventsTotal.WithLabelValues("ops-hygiene", "namespace")); got != 2 {
		t.Fatalf("faber_correlated_events_total{ops-hygiene,namespace} = %v, want 2", got)
	}

	// IncLearningSignal increments per source.
	for _, src := range []string{"pr_review", "pr_closed", "pr_human_edit", "hitl_rejection", "suggested_rule"} {
		m.IncLearningSignal(src)
	}
	m.IncLearningSignal("pr_review")

	if got := testutil.ToFloat64(m.LearningSignalsTotal.WithLabelValues("pr_review")); got != 2 {
		t.Fatalf("faber_learning_signals_total{pr_review} = %v, want 2", got)
	}
	if got := testutil.ToFloat64(m.LearningSignalsTotal.WithLabelValues("hitl_rejection")); got != 1 {
		t.Fatalf("faber_learning_signals_total{hitl_rejection} = %v, want 1", got)
	}

	// IncLearningProposal increments per status.
	for _, st := range []string{"pending", "pr_opened", "merged", "rejected", "superseded"} {
		m.IncLearningProposal(st)
	}
	m.IncLearningProposal("merged")

	if got := testutil.ToFloat64(m.LearningProposalsTotal.WithLabelValues("merged")); got != 2 {
		t.Fatalf("faber_learning_proposals_total{merged} = %v, want 2", got)
	}
	if got := testutil.ToFloat64(m.LearningProposalsTotal.WithLabelValues("pending")); got != 1 {
		t.Fatalf("faber_learning_proposals_total{pending} = %v, want 1", got)
	}

	// Verify Prometheus registry registration and /metrics exposition output.
	families, err := m.Registry().Gather()
	if err != nil {
		t.Fatalf("Gather failed: %v", err)
	}
	seen := make(map[string]bool, len(families))
	for _, f := range families {
		seen[f.GetName()] = true
	}
	wantFamilies := []string{
		"faber_correlated_events_total",
		"faber_learning_signals_total",
		"faber_learning_proposals_total",
	}
	for _, name := range wantFamilies {
		if !seen[name] {
			t.Errorf("expected metric family %q to be registered", name)
		}
	}

	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	rec := httptest.NewRecorder()
	m.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /metrics status = %d, want 200", rec.Code)
	}
	body := rec.Body.String()
	for _, name := range wantFamilies {
		if !strings.Contains(body, name) {
			t.Errorf("GET /metrics output missing %q", name)
		}
	}
}

func TestV150MetricsRegisteredWithNewMetricsFor(t *testing.T) {
	t.Parallel()

	reg := prometheus.NewRegistry()
	m, err := NewMetricsFor(reg)
	if err != nil {
		t.Fatalf("NewMetricsFor: %v", err)
	}

	m.IncCorrelatedEvents("db-healer", "owner", 4)
	m.IncLearningSignal("pr_closed")
	m.IncLearningProposal("pr_opened")

	families, err := reg.Gather()
	if err != nil {
		t.Fatalf("Gather custom registry: %v", err)
	}
	seen := make(map[string]bool, len(families))
	for _, f := range families {
		seen[f.GetName()] = true
	}
	for _, name := range []string{
		"faber_correlated_events_total",
		"faber_learning_signals_total",
		"faber_learning_proposals_total",
	} {
		if !seen[name] {
			t.Errorf("NewMetricsFor registry missing %q", name)
		}
	}
}

func TestV160AuthzAndFleetMetrics(t *testing.T) {
	t.Parallel()

	m := NewMetrics()

	m.IncAuthzDenied("approve", "not_owner")
	m.IncAuthzDenied("approve", "not_owner")
	m.IncAuthzDenied("pause", "missing_role")

	if got := testutil.ToFloat64(m.AuthzDeniedTotal.WithLabelValues("approve", "not_owner")); got != 2 {
		t.Fatalf("faber_authz_denied_total{approve,not_owner} = %v, want 2", got)
	}
	if got := testutil.ToFloat64(m.AuthzDeniedTotal.WithLabelValues("pause", "missing_role")); got != 1 {
		t.Fatalf("faber_authz_denied_total{pause,missing_role} = %v, want 1", got)
	}

	m.SetFleetClustersOnline(3)
	if got := testutil.ToFloat64(m.FleetClustersOnline); got != 3 {
		t.Fatalf("faber_fleet_clusters_online = %v, want 3", got)
	}
	m.SetFleetClustersOnline(-2)
	if got := testutil.ToFloat64(m.FleetClustersOnline); got != 0 {
		t.Fatalf("faber_fleet_clusters_online after negative = %v, want 0", got)
	}
	m.SetFleetClustersOnline(2)

	m.IncFleetCommand("approve", "queued")
	m.IncFleetCommand("approve", "acked")
	m.IncFleetCommand("pause", "failed")
	if got := testutil.ToFloat64(m.FleetCommandsTotal.WithLabelValues("approve", "acked")); got != 1 {
		t.Fatalf("faber_fleet_commands_total{approve,acked} = %v, want 1", got)
	}
	if got := testutil.ToFloat64(m.FleetCommandsTotal.WithLabelValues("pause", "failed")); got != 1 {
		t.Fatalf("faber_fleet_commands_total{pause,failed} = %v, want 1", got)
	}

	// Nil receiver safety.
	var nilMetrics *Metrics
	nilMetrics.IncAuthzDenied("approve", "not_owner")
	nilMetrics.SetFleetClustersOnline(1)
	nilMetrics.IncFleetCommand("approve", "acked")

	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	rec := httptest.NewRecorder()
	m.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /metrics status = %d, want 200", rec.Code)
	}
	body := rec.Body.String()
	for _, name := range []string{
		"faber_authz_denied_total",
		"faber_fleet_clusters_online",
		"faber_fleet_commands_total",
	} {
		if !strings.Contains(body, name) {
			t.Errorf("GET /metrics output missing %q", name)
		}
	}
}

func TestV160MetricsRegisteredWithNewMetricsFor(t *testing.T) {
	t.Parallel()

	reg := prometheus.NewRegistry()
	m, err := NewMetricsFor(reg)
	if err != nil {
		t.Fatalf("NewMetricsFor: %v", err)
	}

	m.IncAuthzDenied("trigger", "distinct_approver")
	m.SetFleetClustersOnline(4)
	m.IncFleetCommand("reject", "acked")

	families, err := reg.Gather()
	if err != nil {
		t.Fatalf("Gather custom registry: %v", err)
	}
	seen := make(map[string]bool, len(families))
	for _, f := range families {
		seen[f.GetName()] = true
	}
	for _, name := range []string{
		"faber_authz_denied_total",
		"faber_fleet_clusters_online",
		"faber_fleet_commands_total",
	} {
		if !seen[name] {
			t.Errorf("NewMetricsFor registry missing %q", name)
		}
	}
}

func TestV170CatalogMetrics(t *testing.T) {
	t.Parallel()

	m := NewMetrics()

	m.IncCatalogSync("embedded", "ok")
	m.IncCatalogSync("oci://ghcr.io/faberops/catalog:v1", "ok")
	m.IncCatalogSync("oci://ghcr.io/faberops/catalog:v1", "error")

	if got := testutil.ToFloat64(m.CatalogSyncTotal.WithLabelValues("embedded", "ok")); got != 1 {
		t.Fatalf("faber_catalog_sync_total{embedded,ok} = %v, want 1", got)
	}
	if got := testutil.ToFloat64(m.CatalogSyncTotal.WithLabelValues("oci://ghcr.io/faberops/catalog:v1", "error")); got != 1 {
		t.Fatalf("faber_catalog_sync_total{oci,error} = %v, want 1", got)
	}

	m.SetCatalogPacksLoaded("recipes", 5)
	m.SetCatalogPacksLoaded("inputs", -3)
	if got := testutil.ToFloat64(m.CatalogPacksLoaded.WithLabelValues("recipes")); got != 5 {
		t.Fatalf("faber_catalog_packs_loaded{recipes} = %v, want 5", got)
	}
	if got := testutil.ToFloat64(m.CatalogPacksLoaded.WithLabelValues("inputs")); got != 0 {
		t.Fatalf("faber_catalog_packs_loaded{inputs} after negative = %v, want 0", got)
	}

	// Nil receiver safety.
	var nilMetrics *Metrics
	nilMetrics.IncCatalogSync("embedded", "ok")
	nilMetrics.SetCatalogPacksLoaded("recipes", 2)

	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	rec := httptest.NewRecorder()
	m.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /metrics status = %d, want 200", rec.Code)
	}
	body := rec.Body.String()
	for _, name := range []string{
		"faber_catalog_sync_total",
		"faber_catalog_packs_loaded",
	} {
		if !strings.Contains(body, name) {
			t.Errorf("GET /metrics output missing %q", name)
		}
	}
}

func TestV170MetricsRegisteredWithNewMetricsFor(t *testing.T) {
	t.Parallel()

	reg := prometheus.NewRegistry()
	m, err := NewMetricsFor(reg)
	if err != nil {
		t.Fatalf("NewMetricsFor: %v", err)
	}

	m.IncCatalogSync("local", "ok")
	m.SetCatalogPacksLoaded("tools", 3)

	families, err := reg.Gather()
	if err != nil {
		t.Fatalf("Gather custom registry: %v", err)
	}
	seen := make(map[string]bool, len(families))
	for _, f := range families {
		seen[f.GetName()] = true
	}
	for _, name := range []string{
		"faber_catalog_sync_total",
		"faber_catalog_packs_loaded",
	} {
		if !seen[name] {
			t.Errorf("NewMetricsFor registry missing %q", name)
		}
	}
}
