package ui

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/observability"
	"github.com/faberops/faber/internal/operator/trigger"
	"github.com/faberops/faber/internal/store"
	"github.com/faberops/faber/internal/upgrades"
)

type stubUpgradeTriggerer struct {
	snapshots []trigger.PackageScanSnapshot
	triggered []string
}

func (s *stubUpgradeTriggerer) TriggerPackageNow(_ context.Context, namespace, automationName, _, packageName, _ string) (*faberv1beta1.AutomationRun, error) {
	if automationName == "" {
		automationName = "gitops-upgrades"
	}
	s.triggered = append(s.triggered, namespace+"/"+automationName+"/"+packageName)
	return &faberv1beta1.AutomationRun{
		ObjectMeta: metav1.ObjectMeta{Name: "manual-upgrade-run-1", Namespace: namespace},
		Spec: faberv1beta1.AutomationRunSpec{
			AutomationRef: faberv1beta1.LocalObjectRef{Name: automationName},
		},
	}, nil
}

func (s *stubUpgradeTriggerer) PackageHealthSnapshots(namespace string) []trigger.PackageScanSnapshot {
	if namespace == "" {
		return append([]trigger.PackageScanSnapshot(nil), s.snapshots...)
	}
	var out []trigger.PackageScanSnapshot
	for _, sn := range s.snapshots {
		if sn.TenantNamespace == namespace {
			out = append(out, sn)
		}
	}
	return out
}

func TestUpgradesAPICRUDRBACReadOnlyAndAudit(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 2, 14, 0, 0, 0, time.UTC)
	readyAt := now.Add(48 * time.Hour)

	st, err := store.OpenSQLite(context.Background(), store.SQLiteOptions{Path: filepath.Join(t.TempDir(), "upgrades-api.db")})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer func() {
		if closeErr := st.Close(); closeErr != nil {
			t.Errorf("close sqlite: %v", closeErr)
		}
	}()

	// Seed observations in team-a (watched) and team-b (unwatched).
	if _, err := st.RecordPackageObservation(context.Background(), &store.PackageObservation{
		TenantNamespace: "team-a",
		Repo:            "acme/gitops",
		Manager:         "k8s-image",
		PackageName:     "ghcr.io/acme/web",
		Version:         "1.2.1",
		FirstSeenAt:     now.Add(-24 * time.Hour),
	}); err != nil {
		t.Fatalf("seed obs team-a: %v", err)
	}
	if _, err := st.RecordPackageObservation(context.Background(), &store.PackageObservation{
		TenantNamespace: "team-b",
		Repo:            "acme/secret-repo",
		Manager:         "k8s-image",
		PackageName:     "ghcr.io/acme/secret",
		Version:         "9.9.9",
		FirstSeenAt:     now.Add(-24 * time.Hour),
	}); err != nil {
		t.Fatalf("seed obs team-b: %v", err)
	}

	sch := runtime.NewScheme()
	if err := faberv1beta1.AddToScheme(sch); err != nil {
		t.Fatalf("add faber scheme: %v", err)
	}
	activeRun := &faberv1beta1.AutomationRun{
		ObjectMeta: metav1.ObjectMeta{Name: "upgrade-active-1", Namespace: "team-a"},
		Spec: faberv1beta1.AutomationRunSpec{
			AutomationRef: faberv1beta1.LocalObjectRef{Name: "gitops-upgrades"},
			TriggerSource: trigger.TriggerSourceDependencyScan,
		},
		Status: faberv1beta1.AutomationRunStatus{
			Phase: faberv1beta1.RunPhaseWaitingApproval,
			PR: &faberv1beta1.PullRequestStatus{
				Number: 12,
				URL:    "https://github.com/acme/gitops/pull/12",
				State:  faberv1beta1.PullRequestStateOpen,
			},
			Verification: &faberv1beta1.VerificationStatus{
				State:               faberv1beta1.VerificationStatePending,
				RevertPRURL:         "https://github.com/acme/gitops/pull/99",
				QuarantinedVersions: []string{"ghcr.io/acme/web@1.2.1"},
				AITLGatekeeper: &faberv1beta1.AITLGatekeeperStatus{
					Decision: faberv1beta1.AITLGatekeeperDecisionEscalateHITL,
				},
			},
		},
	}
	k8sClient := fake.NewClientBuilder().WithScheme(sch).WithObjects(activeRun).Build()

	audit, err := observability.NewAuditLogger(observability.AuditLoggerConfig{Now: func() time.Time { return now }})
	if err != nil {
		t.Fatalf("NewAuditLogger: %v", err)
	}
	defer func() {
		if closeErr := audit.Close(); closeErr != nil {
			t.Errorf("close audit: %v", closeErr)
		}
	}()

	trig := &stubUpgradeTriggerer{
		snapshots: []trigger.PackageScanSnapshot{
			{
				TenantNamespace: "team-a",
				AutomationName:  "gitops-upgrades",
				Repo:            "acme/gitops",
				Manager:         "k8s-image",
				PackageName:     "ghcr.io/acme/web",
				CurrentVersion:  "1.2.0",
				TargetVersion:   "1.2.1",
				UpdateType:      upgrades.UpdateTypePatch,
				SoakRemaining:   48 * time.Hour,
				ReadyAt:         &readyAt,
				Preflight:       upgrades.PreflightSignals{Healthy: true},
				ScannedAt:       now,
			},
		},
	}

	srv, err := NewServer(ServerConfig{
		Store:            st,
		K8sReader:        k8sClient,
		K8sClient:        k8sClient,
		Audit:            audit,
		WatchNamespaces:  []string{"team-a"},
		UIReadOnly:       true,
		UpgradeTriggerer: trig,
		Now:              func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	// 1. GET /api/v1/upgrades returns ONLY team-a (tenant isolation), enriched with soak & health.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/upgrades", nil)
	req.Header.Set(HeaderFaberOrigin, string(faberv1beta1.TriggerOriginUI))
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/upgrades = %d: %s", rec.Code, rec.Body.String())
	}
	var listResp UpgradesListResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &listResp); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	if len(listResp.Observations) != 1 || listResp.Observations[0].TenantNamespace != "team-a" {
		t.Fatalf("expected 1 team-a observation, got %+v", listResp.Observations)
	}
	if listResp.Observations[0].SoakStatus != "soaking" || listResp.Observations[0].ClusterHealth != "healthy" || listResp.Observations[0].SoakRemainingSec <= 0 {
		t.Fatalf("expected soaking + healthy enrichment, got %+v", listResp.Observations[0])
	}
	if len(listResp.ActiveRuns) != 1 || listResp.Summary.OpenPRs != 1 || listResp.Summary.Soaking != 1 {
		t.Fatalf("unexpected activeRuns/summary: runs=%+v summary=%+v", listResp.ActiveRuns, listResp.Summary)
	}
	gotRun := listResp.ActiveRuns[0]
	if gotRun.VerificationState != string(faberv1beta1.VerificationStatePending) ||
		gotRun.RevertPRURL != "https://github.com/acme/gitops/pull/99" ||
		len(gotRun.QuarantinedVersions) != 1 || gotRun.QuarantinedVersions[0] != "ghcr.io/acme/web@1.2.1" ||
		gotRun.AITLDecision != faberv1beta1.AITLGatekeeperDecisionEscalateHITL {
		t.Fatalf("expected Phase 3 verification fields on UpgradeActiveRunView, got %+v", gotRun)
	}

	// 2. UIReadOnly blocks X-Faber-Origin: ui mutations with 403.
	uiQReq := httptest.NewRequest(http.MethodPost, "/api/v1/upgrades/quarantine", bytes.NewBufferString(`{"repo":"acme/gitops","packageName":"ghcr.io/acme/web","version":"1.2.1"}`))
	uiQReq.Header.Set(HeaderFaberOrigin, string(faberv1beta1.TriggerOriginUI))
	uiQRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(uiQRec, uiQReq)
	if uiQRec.Code != http.StatusForbidden {
		t.Fatalf("UIReadOnly POST /api/v1/upgrades/quarantine = %d, want 403", uiQRec.Code)
	}

	uiTrigReq := httptest.NewRequest(http.MethodPost, "/api/v1/upgrades/trigger", bytes.NewBufferString(`{"packageName":"ghcr.io/acme/web"}`))
	uiTrigReq.Header.Set(HeaderFaberOrigin, string(faberv1beta1.TriggerOriginUI))
	uiTrigRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(uiTrigRec, uiTrigReq)
	if uiTrigRec.Code != http.StatusForbidden {
		t.Fatalf("UIReadOnly POST /api/v1/upgrades/trigger = %d, want 403", uiTrigRec.Code)
	}

	// 3. Out-of-scope tenant namespace mutation returns 403.
	badNSReq := httptest.NewRequest(http.MethodPost, "/api/v1/upgrades/quarantine", bytes.NewBufferString(`{"namespace":"team-b","repo":"acme/gitops","packageName":"ghcr.io/acme/web","version":"1.2.1"}`))
	badNSReq.Header.Set(HeaderFaberOrigin, string(faberv1beta1.TriggerOriginCLI))
	badNSRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(badNSRec, badNSReq)
	if badNSRec.Code != http.StatusForbidden {
		t.Fatalf("unwatched namespace POST quarantine = %d, want 403", badNSRec.Code)
	}

	// 4. CLI-origin POST /api/v1/upgrades/quarantine succeeds (201) and writes audit event.
	cliQReq := httptest.NewRequest(http.MethodPost, "/api/v1/upgrades/quarantine", bytes.NewBufferString(`{"repo":"acme/gitops","packageName":"ghcr.io/acme/web","version":"1.2.1","reason":"bad rollout","ttl":"168h"}`))
	cliQReq.Header.Set(HeaderFaberOrigin, string(faberv1beta1.TriggerOriginCLI))
	cliQRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(cliQRec, cliQReq)
	if cliQRec.Code != http.StatusCreated {
		t.Fatalf("CLI POST /api/v1/upgrades/quarantine = %d: %s", cliQRec.Code, cliQRec.Body.String())
	}
	var createdQ store.VersionQuarantine
	if err := json.Unmarshal(cliQRec.Body.Bytes(), &createdQ); err != nil || createdQ.ID == "" {
		t.Fatalf("decode created quarantine: %+v err=%v", createdQ, err)
	}

	// 5. CLI-origin POST /api/v1/upgrades/trigger succeeds (201) and writes audit event.
	cliTrigReq := httptest.NewRequest(http.MethodPost, "/api/v1/upgrades/trigger", bytes.NewBufferString(`{"packageName":"ghcr.io/acme/web","targetVersion":"1.2.2"}`))
	cliTrigReq.Header.Set(HeaderFaberOrigin, string(faberv1beta1.TriggerOriginCLI))
	cliTrigRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(cliTrigRec, cliTrigReq)
	if cliTrigRec.Code != http.StatusCreated {
		t.Fatalf("CLI POST /api/v1/upgrades/trigger = %d: %s", cliTrigRec.Code, cliTrigRec.Body.String())
	}
	if len(trig.triggered) != 1 {
		t.Fatalf("expected 1 triggered upgrade, got %v", trig.triggered)
	}

	// 6. CLI-origin DELETE /api/v1/upgrades/quarantine/{id} succeeds (200) and writes audit event.
	delReq := httptest.NewRequest(http.MethodDelete, "/api/v1/upgrades/quarantine/"+createdQ.ID, nil)
	delReq.Header.Set(HeaderFaberOrigin, string(faberv1beta1.TriggerOriginCLI))
	delRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(delRec, delReq)
	if delRec.Code != http.StatusOK {
		t.Fatalf("DELETE /api/v1/upgrades/quarantine/%s = %d: %s", createdQ.ID, delRec.Code, delRec.Body.String())
	}

	// Verify all three audit events were logged.
	events, err := audit.Query(observability.AuditQuery{Limit: 20})
	if err != nil {
		t.Fatalf("audit.Query: %v", err)
	}
	seenTypes := make(map[string]bool)
	for _, ev := range events {
		seenTypes[ev.EventType] = true
	}
	for _, want := range []string{
		observability.AuditEventUpgradeQuarantined,
		observability.AuditEventUpgradeUnquarantined,
		observability.AuditEventUpgradeTriggered,
	} {
		if !seenTypes[want] {
			t.Fatalf("missing audit event %q, got %+v", want, seenTypes)
		}
	}

	// 7. UIDisabled blocks even GET /api/v1/upgrades from X-Faber-Origin: ui with 403.
	srvDisabled, err := NewServer(ServerConfig{
		Store:      st,
		UIDisabled: true,
	})
	if err != nil {
		t.Fatalf("NewServer(UIDisabled): %v", err)
	}
	disReq := httptest.NewRequest(http.MethodGet, "/api/v1/upgrades", nil)
	disReq.Header.Set(HeaderFaberOrigin, string(faberv1beta1.TriggerOriginUI))
	disRec := httptest.NewRecorder()
	srvDisabled.Handler().ServeHTTP(disRec, disReq)
	if disRec.Code != http.StatusForbidden {
		t.Fatalf("UIDisabled GET /api/v1/upgrades = %d, want 403", disRec.Code)
	}
}
