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
	holds     []trigger.UpgradeConcurrencyHold
	triggered []string
}

func (s *stubUpgradeTriggerer) TriggerPackageNow(ctx context.Context, namespace, automationName, _, packageName, _ string, authorize func(context.Context, *faberv1beta1.Automation) error) (*faberv1beta1.AutomationRun, error) {
	if automationName == "" {
		automationName = "gitops-upgrades"
	}
	if err := authorize(ctx, &faberv1beta1.Automation{ObjectMeta: metav1.ObjectMeta{Name: automationName, Namespace: namespace}}); err != nil {
		return nil, err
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

func (s *stubUpgradeTriggerer) UpgradeConcurrencyHolds(namespace string) []trigger.UpgradeConcurrencyHold {
	var out []trigger.UpgradeConcurrencyHold
	for _, hold := range s.holds {
		if namespace == "" || hold.TenantNamespace == namespace {
			out = append(out, hold)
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
		holds: []trigger.UpgradeConcurrencyHold{
			{TenantNamespace: "team-a", Repo: "acme/gitops", AutomationName: "upgrades", OpenPRs: 5, Cap: 5, Held: 3},
			{TenantNamespace: "team-b", Repo: "acme/gitops", AutomationName: "private-upgrades", OpenPRs: 1, Cap: 1, Held: 8},
		},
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
	if len(listResp.ConcurrencyHolds) != 1 || listResp.ConcurrencyHolds[0].TenantNamespace != "team-a" ||
		listResp.ConcurrencyHolds[0].Held != 3 || listResp.ConcurrencyHolds[0].OpenPRs != 5 || listResp.ConcurrencyHolds[0].Cap != 5 {
		t.Fatalf("unexpected tenant-visible concurrency holds in read-only mode: %+v", listResp.ConcurrencyHolds)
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

func TestUpgradesAPIRestartProofSoakAndPreflightView(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 2, 15, 0, 0, 0, time.UTC)
	readyAt := now.Add(48 * time.Hour)

	st, err := store.OpenSQLite(context.Background(), store.SQLiteOptions{Path: filepath.Join(t.TempDir(), "upgrades-restart.db")})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer func() {
		if closeErr := st.Close(); closeErr != nil {
			t.Errorf("close sqlite: %v", closeErr)
		}
	}()

	// 1. Persisted soaking observation with full v2.3.1 metadata.
	if _, err := st.RecordPackageObservation(context.Background(), &store.PackageObservation{
		TenantNamespace: "faber",
		Repo:            "acme/gitops",
		Manager:         "k8s-image",
		PackageName:     "ghcr.io/acme/soaking-app",
		Version:         "1.2.4",
		FirstSeenAt:     now.Add(-24 * time.Hour),
		Metadata: &store.PackageObservationMetadata{
			AutomationName: "gitops-dependency-upgrader",
			CurrentVersion: "1.2.3",
			UpdateType:     "patch",
			SoakReadyAt:    &readyAt,
			ClusterHealth:  "healthy",
		},
	}); err != nil {
		t.Fatalf("seed soaking obs: %v", err)
	}

	// 2. Legacy v2.3.0 observation without metadata_json (must still compute soaking from
	//    first_seen_at + Automation DependencyScanTrigger.MinimumReleaseAge).
	if _, err := st.RecordPackageObservation(context.Background(), &store.PackageObservation{
		TenantNamespace: "faber",
		Repo:            "acme/gitops",
		Manager:         "k8s-image",
		PackageName:     "ghcr.io/acme/legacy-soaking",
		Version:         "2.0.1",
		FirstSeenAt:     now.Add(-24 * time.Hour),
	}); err != nil {
		t.Fatalf("seed legacy obs: %v", err)
	}

	// 3. Deferred observation (unhealthy workload).
	if _, err := st.RecordPackageObservation(context.Background(), &store.PackageObservation{
		TenantNamespace: "faber",
		Repo:            "acme/gitops",
		Manager:         "k8s-image",
		PackageName:     "ghcr.io/acme/unhealthy-app",
		Version:         "3.1.1",
		FirstSeenAt:     now.Add(-96 * time.Hour),
		Metadata: &store.PackageObservationMetadata{
			AutomationName:    "gitops-dependency-upgrader",
			CurrentVersion:    "3.1.0",
			UpdateType:        "patch",
			ClusterHealth:     "unhealthy",
			PreflightDeferred: true,
			PreflightReason:   "unhealthy pod default/unhealthy-app (CrashLoopBackOff)",
		},
	}); err != nil {
		t.Fatalf("seed deferred obs: %v", err)
	}

	// 4. Externally exposed soak-bypassed observation.
	if _, err := st.RecordPackageObservation(context.Background(), &store.PackageObservation{
		TenantNamespace: "faber",
		Repo:            "acme/gitops",
		Manager:         "k8s-image",
		PackageName:     "ghcr.io/acme/plex-next",
		Version:         "1.43.1",
		FirstSeenAt:     now.Add(-1 * time.Hour),
		Metadata: &store.PackageObservationMetadata{
			AutomationName:    "gitops-dependency-upgrader",
			CurrentVersion:    "1.43.0",
			UpdateType:        "patch",
			ClusterHealth:     "healthy",
			ExternallyExposed: true,
			BypassSoak:        true,
			BypassSoakReason:  "external_exposure",
		},
	}); err != nil {
		t.Fatalf("seed bypassed obs: %v", err)
	}

	sch := runtime.NewScheme()
	if err := faberv1beta1.AddToScheme(sch); err != nil {
		t.Fatalf("add faber scheme: %v", err)
	}
	pb := &faberv1beta1.Playbook{
		ObjectMeta: metav1.ObjectMeta{Name: "gitops-dependency-upgrader", Namespace: "faber"},
		Spec: faberv1beta1.PlaybookSpec{
			Source: &faberv1beta1.PlaybookSource{
				OCI: "ghcr.io/faberops/catalog/playbooks/gitops-dependency-upgrader:2",
			},
			Triggers: []faberv1beta1.PlaybookTrigger{
				{
					Name: "dependency-scan",
					DependencyScan: &faberv1beta1.DependencyScanTrigger{
						MinimumReleaseAge: &faberv1beta1.MinimumReleaseAgeConfig{
							Default: &metav1.Duration{Duration: 72 * time.Hour},
						},
					},
				},
			},
		},
	}
	auto := &faberv1beta1.Automation{
		ObjectMeta: metav1.ObjectMeta{Name: "gitops-dependency-upgrader", Namespace: "faber"},
		Spec: faberv1beta1.AutomationSpec{
			Playbook: &faberv1beta1.AutomationPlaybookSource{
				OCI: "ghcr.io/faberops/catalog/playbooks/gitops-dependency-upgrader:2",
			},
		},
	}
	k8sClient := fake.NewClientBuilder().WithScheme(sch).WithObjects(pb, auto).Build()

	// Simulate fresh controller restart: UpgradeTriggerer is nil (empty live snapMap).
	currentNow := now
	srv, err := NewServer(ServerConfig{
		Store:            st,
		K8sReader:        k8sClient,
		K8sClient:        k8sClient,
		WatchNamespaces:  []string{"faber"},
		UpgradeTriggerer: nil,
		Now:              func() time.Time { return currentNow },
	})
	if err != nil {
		t.Fatalf("NewServer after restart: %v", err)
	}

	queryUpgrades := func(t *testing.T) UpgradesListResponse {
		t.Helper()
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/api/v1/upgrades", nil)
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /api/v1/upgrades = %d: %s", rec.Code, rec.Body.String())
		}
		var resp UpgradesListResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode upgrades response: %v", err)
		}
		return resp
	}

	resp := queryUpgrades(t)
	byPkg := make(map[string]UpgradeObservationView, len(resp.Observations))
	for _, o := range resp.Observations {
		byPkg[o.PackageName] = o
	}

	soaking := byPkg["ghcr.io/acme/soaking-app"]
	if soaking.SoakStatus != "soaking" || soaking.SoakRemainingSec != int64((48*time.Hour).Seconds()) ||
		soaking.UpdateType != "patch" || soaking.CurrentVersion != "1.2.3" ||
		soaking.ClusterHealth != "healthy" || soaking.AutomationName != "gitops-dependency-upgrader" ||
		soaking.SoakReadyAt == nil || !soaking.SoakReadyAt.Equal(readyAt) {
		t.Fatalf("persisted soaking observation regressed after restart: %+v", soaking)
	}

	legacy := byPkg["ghcr.io/acme/legacy-soaking"]
	if legacy.SoakStatus != "soaking" || legacy.SoakRemainingSec != int64((48*time.Hour).Seconds()) {
		t.Fatalf("legacy observation without metadata_json must still compute soaking after restart: %+v", legacy)
	}

	deferred := byPkg["ghcr.io/acme/unhealthy-app"]
	if deferred.SoakStatus != "deferred" || deferred.ClusterHealth != "unhealthy" || deferred.PreflightReason == "" {
		t.Fatalf("deferred observation regressed after restart: %+v", deferred)
	}

	bypassed := byPkg["ghcr.io/acme/plex-next"]
	if bypassed.SoakStatus != "bypassed" || !bypassed.ExternallyExposed || !bypassed.BypassSoak || bypassed.ClusterHealth != "healthy" {
		t.Fatalf("bypassed observation regressed after restart: %+v", bypassed)
	}

	if resp.Summary.Soaking != 2 || resp.Summary.Deferred != 1 || resp.Summary.Ready != 1 {
		t.Fatalf("unexpected restart summary: %+v", resp.Summary)
	}

	// Advance clock past 72h soak window: soaking packages dynamically flip to ready!
	currentNow = now.Add(49 * time.Hour)
	afterSoak := queryUpgrades(t)
	afterByPkg := make(map[string]UpgradeObservationView, len(afterSoak.Observations))
	for _, o := range afterSoak.Observations {
		afterByPkg[o.PackageName] = o
	}
	if afterByPkg["ghcr.io/acme/soaking-app"].SoakStatus != "ready" || afterByPkg["ghcr.io/acme/soaking-app"].SoakRemainingSec != 0 {
		t.Fatalf("expected soaking-app ready after soak expiry, got %+v", afterByPkg["ghcr.io/acme/soaking-app"])
	}
	if afterByPkg["ghcr.io/acme/legacy-soaking"].SoakStatus != "ready" || afterByPkg["ghcr.io/acme/legacy-soaking"].SoakRemainingSec != 0 {
		t.Fatalf("expected legacy-soaking ready after soak expiry, got %+v", afterByPkg["ghcr.io/acme/legacy-soaking"])
	}
}

func TestUpgradesAPINeverReportsReadyWithoutSoakDeadline(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	maturedReadyAt := now.Add(-time.Hour)

	st, err := store.OpenSQLite(context.Background(), store.SQLiteOptions{Path: filepath.Join(t.TempDir(), "upgrades-soakdeadline.db")})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer func() {
		if closeErr := st.Close(); closeErr != nil {
			t.Errorf("close sqlite: %v", closeErr)
		}
	}()

	// 1. Observation without a soak deadline and without a resolvable Automation
	//    MinimumReleaseAge: it must not be reported as ready.
	if _, err := st.RecordPackageObservation(context.Background(), &store.PackageObservation{
		TenantNamespace: "faber",
		Repo:            "acme/gitops",
		Manager:         "k8s-image",
		PackageName:     "ghcr.io/acme/no-deadline",
		Version:         "1.2.4",
		FirstSeenAt:     now.Add(-96 * time.Hour),
		Metadata: &store.PackageObservationMetadata{
			CurrentVersion: "1.2.3",
			UpdateType:     "patch",
		},
	}); err != nil {
		t.Fatalf("seed observation without deadline: %v", err)
	}

	// 2. Observation with a matured soak deadline: ready and still reporting it.
	if _, err := st.RecordPackageObservation(context.Background(), &store.PackageObservation{
		TenantNamespace: "faber",
		Repo:            "acme/gitops",
		Manager:         "k8s-image",
		PackageName:     "ghcr.io/acme/matured",
		Version:         "2.0.1",
		FirstSeenAt:     now.Add(-96 * time.Hour),
		Metadata: &store.PackageObservationMetadata{
			AutomationName: "gitops-dependency-upgrader",
			CurrentVersion: "2.0.0",
			UpdateType:     "patch",
			SoakReadyAt:    &maturedReadyAt,
		},
	}); err != nil {
		t.Fatalf("seed matured observation: %v", err)
	}

	sch := runtime.NewScheme()
	if err := faberv1beta1.AddToScheme(sch); err != nil {
		t.Fatalf("add faber scheme: %v", err)
	}
	// No Automation or Playbook exists, so the MinimumReleaseAge of the owning
	// Automation cannot be resolved for the observation without a deadline.
	k8sClient := fake.NewClientBuilder().WithScheme(sch).Build()

	srv, err := NewServer(ServerConfig{
		Store:           st,
		K8sReader:       k8sClient,
		K8sClient:       k8sClient,
		WatchNamespaces: []string{"faber"},
		Now:             func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/upgrades", nil)
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/upgrades = %d: %s", rec.Code, rec.Body.String())
	}
	var resp UpgradesListResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode upgrades response: %v", err)
	}

	byPkg := make(map[string]UpgradeObservationView, len(resp.Observations))
	for _, o := range resp.Observations {
		byPkg[o.PackageName] = o
	}

	noDeadline := byPkg["ghcr.io/acme/no-deadline"]
	if noDeadline.SoakStatus == "ready" {
		t.Fatalf("observation without a soak deadline must not be reported as ready: %+v", noDeadline)
	}
	if noDeadline.SoakStatus != "unknown" {
		t.Fatalf("expected soak status unknown, got %+v", noDeadline)
	}

	matured := byPkg["ghcr.io/acme/matured"]
	if matured.SoakStatus != "ready" || matured.SoakReadyAt == nil || !matured.SoakReadyAt.Equal(maturedReadyAt) {
		t.Fatalf("expected matured observation to be ready with its deadline, got %+v", matured)
	}

	if resp.Summary.Unknown != 1 || resp.Summary.Ready != 1 {
		t.Fatalf("unexpected summary: %+v", resp.Summary)
	}
}
