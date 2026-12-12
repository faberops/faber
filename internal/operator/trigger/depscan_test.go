package trigger

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/operator/forge"
	"github.com/faberops/faber/internal/store"
	"github.com/faberops/faber/internal/upgrades"
	"github.com/faberops/faber/internal/upgrades/datasource"
)

func newDepScanTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	sch := runtime.NewScheme()
	if err := corev1.AddToScheme(sch); err != nil {
		t.Fatalf("add corev1 scheme: %v", err)
	}
	if err := networkingv1.AddToScheme(sch); err != nil {
		t.Fatalf("add networkingv1 scheme: %v", err)
	}
	if err := faberv1beta1.AddToScheme(sch); err != nil {
		t.Fatalf("add faber scheme: %v", err)
	}
	return sch
}

func makeUnstructured(gvk schema.GroupVersionKind, ns, name string, labels map[string]string, body map[string]any) *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: body}
	u.SetGroupVersionKind(gvk)
	u.SetNamespace(ns)
	u.SetName(name)
	if len(labels) > 0 {
		u.SetLabels(labels)
	}
	return u
}

func TestDependencyScanPollerClusterPreflightAndSoakBypass(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	st, err := store.OpenSQLite(context.Background(), store.SQLiteOptions{Path: filepath.Join(t.TempDir(), "depscan.db")})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer func() {
		if closeErr := st.Close(); closeErr != nil {
			t.Errorf("close sqlite: %v", closeErr)
		}
	}()

	sch := newDepScanTestScheme(t)

	repoObj := &faberv1beta1.Repository{
		ObjectMeta: metav1.ObjectMeta{Name: "gitops", Namespace: "faber"},
		Spec: faberv1beta1.RepositorySpec{
			URL: "https://github.com/acme/gitops",
			Forge: faberv1beta1.ForgeConfig{
				Provider:      faberv1beta1.ForgeProviderGitHub,
				Owner:         "acme",
				Repo:          "gitops",
				DefaultBranch: "main",
			},
		},
	}

	pbObj := &faberv1beta1.Playbook{
		ObjectMeta: metav1.ObjectMeta{Name: "dep-upgrader", Namespace: "faber"},
		Spec: faberv1beta1.PlaybookSpec{
			Triggers: []faberv1beta1.PlaybookTrigger{
				{
					Name: "scan-6h",
					DependencyScan: &faberv1beta1.DependencyScanTrigger{
						Interval: &metav1.Duration{Duration: 6 * time.Hour},
						MinimumReleaseAge: &faberv1beta1.MinimumReleaseAgeConfig{
							Default: &metav1.Duration{Duration: 72 * time.Hour},
						},
					},
				},
			},
		},
	}

	autoObj := &faberv1beta1.Automation{
		ObjectMeta: metav1.ObjectMeta{Name: "gitops-upgrades", Namespace: "faber"},
		Spec: faberv1beta1.AutomationSpec{
			PlaybookRef:    &faberv1beta1.LocalObjectRef{Name: "dep-upgrader"},
			RepositoryRefs: []faberv1beta1.LocalObjectRef{{Name: "gitops"}},
		},
	}

	// 1. Unhealthy Flux HelmRelease for "broken-app".
	brokenHR := makeUnstructured(
		schema.GroupVersionKind{Group: "helm.toolkit.fluxcd.io", Version: "v2", Kind: "HelmRelease"},
		"default", "broken-app", nil,
		map[string]any{
			"status": map[string]any{
				"conditions": []any{
					map[string]any{
						"type":    "Ready",
						"status":  "False",
						"reason":  "UpgradeFailed",
						"message": "values schema error",
					},
				},
			},
		},
	)

	// 2. CrashLooping Pod for "crash-app".
	crashPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "crash-app-6f98c-abcde",
			Namespace: "default",
			Labels:    map[string]string{"app.kubernetes.io/name": "crash-app"},
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "app", Image: "ghcr.io/acme/crash-app:1.0.0"}},
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			ContainerStatuses: []corev1.ContainerStatus{
				{
					Name:  "app",
					Ready: false,
					State: corev1.ContainerState{
						Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"},
					},
				},
			},
		},
	}

	// 3. Externally exposed HTTPRoute for "public-web".
	extRoute := makeUnstructured(
		schema.GroupVersionKind{Group: "gateway.networking.k8s.io", Version: "v1", Kind: "HTTPRoute"},
		"default", "public-web", nil,
		map[string]any{
			"spec": map[string]any{
				"hostnames": []any{"app.example.com"},
				"parentRefs": []any{
					map[string]any{"name": "envoy-external"},
				},
				"rules": []any{
					map[string]any{
						"backendRefs": []any{
							map[string]any{"name": "public-web"},
						},
					},
				},
			},
		},
	)

	// 4. Trivy VulnerabilityReport with active CRITICAL CVE for "cve-api".
	trivyRep := makeUnstructured(
		schema.GroupVersionKind{Group: "aquasecurity.github.io", Version: "v1alpha1", Kind: "VulnerabilityReport"},
		"default", "replicaset-cve-api-app",
		map[string]string{
			"trivy-operator.resource.name":  "cve-api",
			"trivy-operator.container.name": "app",
		},
		map[string]any{
			"report": map[string]any{
				"registry": map[string]any{"server": "ghcr.io"},
				"artifact": map[string]any{"repository": "acme/cve-api"},
				"summary": map[string]any{
					"criticalCount": int64(1),
					"highCount":     int64(2),
				},
				"vulnerabilities": []any{
					map[string]any{
						"vulnerabilityID": "CVE-2026-99999",
						"severity":        "CRITICAL",
					},
				},
			},
		},
	)

	k8sClient := fake.NewClientBuilder().
		WithScheme(sch).
		WithObjects(repoObj, pbObj, autoObj, brokenHR, crashPod, extRoute, trivyRep).
		Build()

	repoFiles := map[string][]byte{
		"kubernetes/apps/default/broken-app/app/helmrelease.yaml": []byte(`apiVersion: helm.toolkit.fluxcd.io/v2
kind: HelmRelease
metadata:
  name: broken-app
  namespace: default
spec:
  values:
    controllers:
      broken-app:
        containers:
          app:
            image:
              repository: ghcr.io/acme/broken-app
              tag: 1.0.0
`),
		"kubernetes/apps/default/crash-app/app/helmrelease.yaml": []byte(`apiVersion: helm.toolkit.fluxcd.io/v2
kind: HelmRelease
metadata:
  name: crash-app
  namespace: default
spec:
  values:
    controllers:
      crash-app:
        containers:
          app:
            image:
              repository: ghcr.io/acme/crash-app
              tag: 1.0.0
`),
		"kubernetes/apps/default/public-web/app/helmrelease.yaml": []byte(`apiVersion: helm.toolkit.fluxcd.io/v2
kind: HelmRelease
metadata:
  name: public-web
  namespace: default
spec:
  values:
    controllers:
      public-web:
        containers:
          app:
            image:
              repository: ghcr.io/acme/public-web
              tag: 1.2.0
            env:
              APP_PORT: "8080"
`),
		"kubernetes/apps/default/cve-api/app/helmrelease.yaml": []byte(`apiVersion: helm.toolkit.fluxcd.io/v2
kind: HelmRelease
metadata:
  name: cve-api
  namespace: default
spec:
  values:
    controllers:
      cve-api:
        containers:
          app:
            image:
              repository: ghcr.io/acme/cve-api
              tag: 2.0.0
`),
		"kubernetes/apps/default/internal-worker/app/helmrelease.yaml": []byte(`apiVersion: helm.toolkit.fluxcd.io/v2
kind: HelmRelease
metadata:
  name: internal-worker
  namespace: default
spec:
  values:
    controllers:
      internal-worker:
        containers:
          app:
            image:
              repository: ghcr.io/acme/internal-worker
              tag: 3.1.0
`),
	}

	recentPub := now.Add(-2 * time.Hour)
	poller, err := NewDependencyScanPoller(DependencyScanPollerConfig{
		K8sClient: k8sClient,
		Store:     st,
		RepoFileReader: RepoFileTreeReaderFunc(func(_ context.Context, _ *faberv1beta1.Repository, _ string) (map[string][]byte, error) {
			return repoFiles, nil
		}),
		DatasourceResolver: DatasourceResolverFunc(func(_ context.Context, _ string, _ *faberv1beta1.Automation, dep upgrades.Dependency) (DatasourceResolution, error) {
			switch dep.PackageName {
			case "ghcr.io/acme/broken-app":
				return DatasourceResolution{Releases: []datasource.Release{{Version: "1.0.1", PublishedAt: &recentPub}}}, nil
			case "ghcr.io/acme/crash-app":
				return DatasourceResolution{Releases: []datasource.Release{{Version: "1.0.1", PublishedAt: &recentPub}}}, nil
			case "ghcr.io/acme/public-web":
				return DatasourceResolution{
					Releases:  []datasource.Release{{Version: "1.2.1", PublishedAt: &recentPub, SourceURL: "https://github.com/acme/public-web"}},
					SourceURL: "https://github.com/acme/public-web",
				}, nil
			case "ghcr.io/acme/cve-api":
				return DatasourceResolution{Releases: []datasource.Release{{Version: "2.0.1", PublishedAt: &recentPub}}}, nil
			case "ghcr.io/acme/internal-worker":
				return DatasourceResolution{Releases: []datasource.Release{{Version: "3.1.1", PublishedAt: &recentPub}}}, nil
			default:
				return DatasourceResolution{}, nil
			}
		}),
		Now: func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewDependencyScanPoller: %v", err)
	}
	if !poller.NeedLeaderElection() {
		t.Fatal("expected NeedLeaderElection() == true")
	}

	res, err := poller.ScanOnce(context.Background(), "faber", "gitops-upgrades", "scan-6h", nil)
	if err != nil {
		t.Fatalf("ScanOnce: %v", err)
	}

	// Unhealthy broken-app (Flux Ready=False) and crash-app (CrashLoopBackOff) must be deferred.
	if len(res.PreflightDeferred) != 2 {
		t.Fatalf("PreflightDeferred = %d, want 2: %+v", len(res.PreflightDeferred), res.PreflightDeferred)
	}
	deferredReasons := make(map[string]string)
	for _, d := range res.PreflightDeferred {
		deferredReasons[d.Dependency.PackageName] = d.Signals.DeferReason
	}
	if !strings.Contains(deferredReasons["ghcr.io/acme/broken-app"], "helmrelease") {
		t.Fatalf("expected flux helmrelease defer reason for broken-app, got %q", deferredReasons["ghcr.io/acme/broken-app"])
	}
	if !strings.Contains(deferredReasons["ghcr.io/acme/crash-app"], "CrashLoopBackOff") {
		t.Fatalf("expected CrashLoopBackOff defer reason for crash-app, got %q", deferredReasons["ghcr.io/acme/crash-app"])
	}

	// internal-worker is healthy and not exposed/CVE -> must remain soaking (72h minimumReleaseAge).
	if res.Plan == nil || len(res.Plan.Soaking) != 1 || res.Plan.Soaking[0].Candidate.Dependency.PackageName != "ghcr.io/acme/internal-worker" {
		t.Fatalf("expected internal-worker to soak, got %+v", res.Plan)
	}

	// public-web (HTTPRoute) and cve-api (Trivy CRITICAL CVE) bypass soak and create AutomationRuns!
	if len(res.CreatedRuns) != 2 {
		t.Fatalf("CreatedRuns = %v, want 2 (cve-api and public-web)", res.CreatedRuns)
	}

	var runList faberv1beta1.AutomationRunList
	if err := k8sClient.List(context.Background(), &runList); err != nil {
		t.Fatalf("list runs: %v", err)
	}
	if len(runList.Items) != 2 {
		t.Fatalf("AutomationRun count = %d, want 2", len(runList.Items))
	}

	byPkg := make(map[string]*upgrades.RunInput)
	for i := range runList.Items {
		r := &runList.Items[i]
		if r.Spec.TriggerSource != TriggerSourceDependencyScan {
			t.Fatalf("run %s TriggerSource = %q, want %q", r.Name, r.Spec.TriggerSource, TriggerSourceDependencyScan)
		}
		if r.Spec.Input == nil {
			t.Fatalf("run %s missing Spec.Input", r.Name)
		}
		in, ok := upgrades.ParseRunInput(r.Spec.Input.Raw)
		if !ok {
			t.Fatalf("run %s failed ParseRunInput: %s", r.Name, string(r.Spec.Input.Raw))
		}
		byPkg[in.PackageName] = in
	}

	cveIn := byPkg["ghcr.io/acme/cve-api"]
	if cveIn == nil || !cveIn.SoakBypassed || !strings.Contains(cveIn.BypassSoakReason, "active_cve") || len(cveIn.PreflightSignals.ActiveCVEs) == 0 {
		t.Fatalf("unexpected cve-api RunInput: %+v", cveIn)
	}
	if !cveIn.FastPathEligible {
		t.Fatalf("expected cve-api patch bump to be fastPathEligible, got %+v", cveIn)
	}

	webIn := byPkg["ghcr.io/acme/public-web"]
	if webIn == nil || !webIn.SoakBypassed || !webIn.PreflightSignals.ExternallyExposed || !strings.Contains(webIn.BypassSoakReason, "external_exposure") {
		t.Fatalf("unexpected public-web RunInput: %+v", webIn)
	}
	if len(webIn.DeployedEnvKeys) == 0 || webIn.DeployedEnvKeys[0] != "APP_PORT" {
		t.Fatalf("expected deployedEnvKeys [APP_PORT], got %v", webIn.DeployedEnvKeys)
	}
	if len(webIn.UpstreamRepoHints) == 0 || webIn.UpstreamRepoHints[0] != "https://github.com/acme/public-web" {
		t.Fatalf("expected upstreamRepoHints, got %v", webIn.UpstreamRepoHints)
	}

	// Verify TriggerCursor persisted.
	cur, err := st.GetTriggerCursor(context.Background(), DependencyScanCursorStorageKey("faber", "gitops-upgrades", "scan-6h"))
	if err != nil || cur == nil || cur.Cursor == "" {
		t.Fatalf("expected persisted TriggerCursor, got cur=%+v err=%v", cur, err)
	}

	// Verify package observations were recorded in UpgradeStore.
	obsList, err := st.ListPackageObservations(context.Background(), store.PackageObservationFilter{
		TenantNamespace: "faber",
		Repo:            "acme/gitops",
	})
	if err != nil || len(obsList) != 5 {
		t.Fatalf("expected 5 recorded package observations, got %d (err=%v)", len(obsList), err)
	}

	// Verify TriggerPackageNow bypasses soak for internal-worker immediately.
	manualRun, err := poller.TriggerPackageNow(context.Background(), "faber", "gitops-upgrades", "acme/gitops", "ghcr.io/acme/internal-worker", "3.1.1", func(context.Context, *faberv1beta1.Automation) error { return nil })
	if err != nil {
		t.Fatalf("TriggerPackageNow: %v", err)
	}
	manualIn, ok := upgrades.ParseRunInput(manualRun.Spec.Input.Raw)
	if !ok || !manualIn.ManualTrigger || !manualIn.SoakBypassed || manualIn.PackageName != "ghcr.io/acme/internal-worker" {
		t.Fatalf("unexpected manual trigger RunInput: %+v", manualIn)
	}
}

func TestVerifiedUpgradePRSuppressesDuplicateWebhookReviewAndAllowsHumanPush(t *testing.T) {
	t.Parallel()

	sch := newDepScanTestScheme(t)
	now := time.Date(2026, 12, 2, 13, 0, 0, 0, time.UTC)

	repoObj := &faberv1beta1.Repository{
		ObjectMeta: metav1.ObjectMeta{Name: "gitops", Namespace: "faber"},
		Spec: faberv1beta1.RepositorySpec{
			URL: "https://github.com/acme/gitops",
			Forge: faberv1beta1.ForgeConfig{
				Provider:      faberv1beta1.ForgeProviderGitHub,
				Owner:         "acme",
				Repo:          "gitops",
				DefaultBranch: "main",
			},
		},
	}

	pbObj := &faberv1beta1.Playbook{
		ObjectMeta: metav1.ObjectMeta{Name: "pr-change-reviewer", Namespace: "faber"},
		Spec: faberv1beta1.PlaybookSpec{
			Triggers: []faberv1beta1.PlaybookTrigger{
				{
					Name: "pr-webhook",
					Webhook: &faberv1beta1.WebhookTrigger{
						Path: "/webhooks/github-pr",
						PullRequest: &faberv1beta1.PRTriggerControls{
							PostSkippedStatus:   true,
							CommitStatusContext: "faber/review",
							CommentCommands:     []string{"@faberops-bot review"},
						},
					},
				},
			},
		},
	}

	autoObj := &faberv1beta1.Automation{
		ObjectMeta: metav1.ObjectMeta{Name: "pr-reviewer", Namespace: "faber"},
		Spec: faberv1beta1.AutomationSpec{
			PlaybookRef:    &faberv1beta1.LocalObjectRef{Name: "pr-change-reviewer"},
			RepositoryRefs: []faberv1beta1.LocalObjectRef{{Name: "gitops"}},
		},
	}

	const verifiedSHA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const verifiedDigest = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

	upgradeRun := &faberv1beta1.AutomationRun{
		ObjectMeta: metav1.ObjectMeta{Name: "upgrade-run-99", Namespace: "faber"},
		Spec: faberv1beta1.AutomationRunSpec{
			AutomationRef: faberv1beta1.LocalObjectRef{Name: "gitops-upgrades"},
		},
		Status: faberv1beta1.AutomationRunStatus{
			Phase: faberv1beta1.RunPhaseSucceeded,
			Evidence: &faberv1beta1.EvidenceStatus{
				VerdictDigest: verifiedDigest,
			},
			PR: &faberv1beta1.PullRequestStatus{
				Number:    77,
				CommitSHA: verifiedSHA,
				State:     faberv1beta1.PullRequestStateOpen,
			},
		},
	}

	k8sClient := fake.NewClientBuilder().
		WithScheme(sch).
		WithObjects(repoObj, pbObj, autoObj, upgradeRun).
		Build()

	mockForge := &stubPRForgeClient{
		perms: map[string]forge.CollaboratorPermission{
			"alice": forge.CollaboratorPermissionWrite,
		},
	}

	handler, err := NewWebhookHandler(WebhookHandlerConfig{
		K8sClient: k8sClient,
		ForgeFactory: func(context.Context, *faberv1beta1.Repository) (forge.Client, error) {
			return mockForge, nil
		},
		Now: func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewWebhookHandler: %v", err)
	}
	handler.SyncAutomation(context.Background(), autoObj, pbObj)

	marker := upgrades.FormatVerifiedRunMarker("upgrade-run-99", verifiedDigest)

	sendPR := func(t *testing.T, prNum int, sha, body, author string) (int, map[string]any) {
		t.Helper()
		payload := map[string]any{
			"action": "synchronize",
			"pull_request": map[string]any{
				"number": prNum,
				"title":  "chore(deps): update demo",
				"body":   body,
				"user":   map[string]any{"login": author},
				"labels": []any{map[string]any{"name": upgrades.VerifiedUpgradeLabel}},
				"head":   map[string]any{"sha": sha, "ref": "agent/gitops-upgrades/demo"},
				"base":   map[string]any{"ref": "main"},
			},
		}
		raw, merr := json.Marshal(payload)
		if merr != nil {
			t.Fatalf("marshal PR payload: %v", merr)
		}
		req := httptest.NewRequest(http.MethodPost, "/webhooks/github-pr", bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-GitHub-Event", "pull_request")
		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, req)
		var resp map[string]any
		if uerr := json.Unmarshal(rr.Body.Bytes(), &resp); uerr != nil {
			t.Fatalf("unmarshal webhook response: %v (%s)", uerr, rr.Body.String())
		}
		return rr.Code, resp
	}

	// 1. Faber verified upgrade PR at matching HeadSHA -> suppressed at $0 + skipped commit status posted!
	code, resp := sendPR(t, 77, verifiedSHA, "Automated upgrade\n\n"+marker, "faberops-bot")
	if code != http.StatusAccepted || resp["status"] != "skipped" || resp["reason"] != "faber_verified_upgrade" {
		t.Fatalf("expected faber_verified_upgrade skip, got code=%d resp=%+v", code, resp)
	}
	if resp["statusPosted"] != true || len(mockForge.statusCalls) != 1 {
		t.Fatalf("expected skipped commit status posted, got resp=%+v statuses=%+v", resp, mockForge.statusCalls)
	}

	// 2. Subsequent human push on top of Faber PR (new HeadSHA) -> MUST NOT skip!
	code2, resp2 := sendPR(t, 77, "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", "Automated upgrade\n\n"+marker, "faberops-bot")
	if code2 != http.StatusCreated || resp2["status"] != "accepted" {
		t.Fatalf("expected human follow-up commit to trigger review (201 accepted), got code=%d resp=%+v", code2, resp2)
	}

	// 3. Forged verified-run marker in a Renovate/human PR -> fails closed, MUST NOT skip!
	forgedMarker := upgrades.FormatVerifiedRunMarker("upgrade-run-99", "deadbeefdeadbeefdeadbeefdeadbeef")
	code3, resp3 := sendPR(t, 78, "cccccccccccccccccccccccccccccccccccccccc", "Renovate bump\n"+forgedMarker, "renovate[bot]")
	if code3 != http.StatusCreated || resp3["status"] != "accepted" {
		t.Fatalf("expected forged marker / Renovate PR to trigger review (201 accepted), got code=%d resp=%+v", code3, resp3)
	}

	// 4. Normal human PR without marker -> triggers review.
	code4, resp4 := sendPR(t, 79, "dddddddddddddddddddddddddddddddddddddddd", "Fix deployment", "alice")
	if code4 != http.StatusCreated || resp4["status"] != "accepted" {
		t.Fatalf("expected human PR to trigger review (201 accepted), got code=%d resp=%+v", code4, resp4)
	}
}

func TestDependencyScanCustomDatasourcesPyPIAndGracefulUnsupportedSkip(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 2, 15, 0, 0, 0, time.UTC)
	st, err := store.OpenSQLite(context.Background(), store.SQLiteOptions{Path: filepath.Join(t.TempDir(), "depscan-ds.db")})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer func() {
		if closeErr := st.Close(); closeErr != nil {
			t.Errorf("close sqlite: %v", closeErr)
		}
	}()

	talosSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/versions" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if _, werr := w.Write([]byte(`["v1.9.1","v1.9.2"]`)); werr != nil {
			t.Errorf("write talos mock: %v", werr)
		}
	}))
	defer talosSrv.Close()

	grafSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/dashboards/1860/revisions" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if _, werr := w.Write([]byte(`{"items":[{"revision":37,"createdAt":"2026-11-01T00:00:00Z"},{"revision":38,"createdAt":"2026-12-02T14:00:00Z"}]}`)); werr != nil {
			t.Errorf("write grafana mock: %v", werr)
		}
	}))
	defer grafSrv.Close()

	pypiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/pypi/requests/json" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if _, werr := w.Write([]byte(`{"info":{"version":"2.32.3"},"releases":{"2.32.2":[{"upload_time_iso_8601":"2026-11-01T00:00:00Z"}],"2.32.3":[{"upload_time_iso_8601":"2026-12-02T14:00:00Z"}]}}`)); werr != nil {
			t.Errorf("write pypi mock: %v", werr)
		}
	}))
	defer pypiSrv.Close()

	sch := newDepScanTestScheme(t)
	repoObj := &faberv1beta1.Repository{
		ObjectMeta: metav1.ObjectMeta{Name: "gitops", Namespace: "faber"},
		Spec: faberv1beta1.RepositorySpec{
			URL: "https://github.com/acme/gitops",
			Forge: faberv1beta1.ForgeConfig{
				Provider:      faberv1beta1.ForgeProviderGitHub,
				Owner:         "acme",
				Repo:          "gitops",
				DefaultBranch: "main",
			},
		},
	}
	pbObj := &faberv1beta1.Playbook{
		ObjectMeta: metav1.ObjectMeta{Name: "dep-upgrader", Namespace: "faber"},
		Spec: faberv1beta1.PlaybookSpec{
			Triggers: []faberv1beta1.PlaybookTrigger{
				{
					Name: "scan-1h",
					DependencyScan: &faberv1beta1.DependencyScanTrigger{
						Interval: &metav1.Duration{Duration: time.Hour},
						MinimumReleaseAge: &faberv1beta1.MinimumReleaseAgeConfig{
							Default: &metav1.Duration{Duration: 72 * time.Hour},
						},
					},
				},
			},
		},
	}
	talosConn := &faberv1beta1.Connector{
		ObjectMeta: metav1.ObjectMeta{Name: "ds-talos", Namespace: "faber"},
		Spec: faberv1beta1.ConnectorSpec{
			Type:   faberv1beta1.ConnectorTypeDatasource,
			URL:    talosSrv.URL,
			Config: map[string]string{"kind": "talos-factory"},
		},
	}
	grafConn := &faberv1beta1.Connector{
		ObjectMeta: metav1.ObjectMeta{Name: "ds-grafana", Namespace: "faber"},
		Spec: faberv1beta1.ConnectorSpec{
			Type:   faberv1beta1.ConnectorTypeDatasource,
			URL:    grafSrv.URL,
			Config: map[string]string{"kind": "grafana-dashboards"},
		},
	}
	autoObj := &faberv1beta1.Automation{
		ObjectMeta: metav1.ObjectMeta{Name: "gitops-upgrades", Namespace: "faber"},
		Spec: faberv1beta1.AutomationSpec{
			PlaybookRef:    &faberv1beta1.LocalObjectRef{Name: "dep-upgrader"},
			RepositoryRefs: []faberv1beta1.LocalObjectRef{{Name: "gitops"}},
			ConnectorRefs:  []faberv1beta1.LocalObjectRef{{Name: "ds-talos"}, {Name: "ds-grafana"}},
		},
	}

	repoFiles := map[string][]byte{
		"scripts/versions.yaml": []byte(`# renovate: datasource=custom.talos-factory depName=siderolabs/talos
talos_version: v1.9.1
# faber: datasource=custom.grafana-dashboards depName=1860
dashboard_rev: 37
# renovate: datasource=pypi depName=requests
requests_version: 2.32.2
# renovate: datasource=rubygems depName=rails
rails_version: 7.2.0
`),
	}

	// Case 1: Without a pypi connector, custom.talos-factory + custom.grafana-dashboards resolve,
	// while pypi and rubygems are skipped at Debug without warning spam or scan failure.
	var warnLogs bytes.Buffer
	warnLogger := slog.New(slog.NewTextHandler(&warnLogs, &slog.HandlerOptions{Level: slog.LevelWarn}))

	k8sClient := fake.NewClientBuilder().
		WithScheme(sch).
		WithObjects(repoObj, pbObj, autoObj, talosConn, grafConn).
		Build()

	poller, err := NewDependencyScanPoller(DependencyScanPollerConfig{
		K8sClient:       k8sClient,
		PreflightReader: k8sClient,
		UpgradeStore:    st,
		RepoFileReader: RepoFileTreeReaderFunc(func(context.Context, *faberv1beta1.Repository, string) (map[string][]byte, error) {
			return repoFiles, nil
		}),
		Logger:                         warnLogger,
		Now:                            func() time.Time { return now },
		AllowPrivateNetworksForTesting: true,
	})
	if err != nil {
		t.Fatalf("NewDependencyScanPoller: %v", err)
	}

	scanRes, err := poller.ScanOnce(context.Background(), "faber", "gitops-upgrades", "scan-1h", nil)
	if err != nil {
		t.Fatalf("ScanOnce without pypi connector: %v", err)
	}
	if scanRes.CandidatesFound != 2 {
		t.Fatalf("CandidatesFound = %d, want 2 (talos + grafana); warnLogs=%s", scanRes.CandidatesFound, warnLogs.String())
	}
	if warnLogs.Len() > 0 {
		t.Fatalf("expected 0 Warn/Error logs for unconfigured pypi and unsupported rubygems, got:\n%s", warnLogs.String())
	}

	// Verify persisted observations carry restart-proof soak + preflight metadata!
	obsList, err := st.ListPackageObservations(context.Background(), store.PackageObservationFilter{TenantNamespace: "faber"})
	if err != nil || len(obsList) != 2 {
		t.Fatalf("ListPackageObservations = (%d, %v), want 2", len(obsList), err)
	}
	for _, obs := range obsList {
		if obs.Metadata == nil || obs.Metadata.AutomationName != "gitops-upgrades" || obs.Metadata.UpdateType != "patch" ||
			obs.Metadata.ClusterHealth != "healthy" || obs.Metadata.SoakReadyAt == nil || !now.Before(*obs.Metadata.SoakReadyAt) {
			t.Fatalf("expected persisted soaking metadata on %s, got %+v", obs.PackageName, obs.Metadata)
		}
	}

	// Case 2: With a kind=pypi datasource connector, pypi resolves cleanly too!
	pypiConn := &faberv1beta1.Connector{
		ObjectMeta: metav1.ObjectMeta{Name: "ds-pypi", Namespace: "faber"},
		Spec: faberv1beta1.ConnectorSpec{
			Type:   faberv1beta1.ConnectorTypeDatasource,
			URL:    pypiSrv.URL,
			Config: map[string]string{"kind": "pypi"},
		},
	}
	if err := k8sClient.Create(context.Background(), pypiConn); err != nil {
		t.Fatalf("create pypi connector: %v", err)
	}
	scanRes2, err := poller.ScanOnce(context.Background(), "faber", "gitops-upgrades", "scan-1h", nil)
	if err != nil {
		t.Fatalf("ScanOnce with pypi connector: %v", err)
	}
	if scanRes2.CandidatesFound != 3 {
		t.Fatalf("CandidatesFound with pypi connector = %d, want 3 (talos + grafana + pypi)", scanRes2.CandidatesFound)
	}
	if warnLogs.Len() > 0 {
		t.Fatalf("expected 0 Warn/Error logs with pypi enabled and rubygems skipped, got:\n%s", warnLogs.String())
	}
}

func TestDependencyScanSoakScopeFailureCooldownAndObservationPruning(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 2, 18, 0, 0, 0, time.UTC)
	st, err := store.OpenSQLite(context.Background(), store.SQLiteOptions{Path: filepath.Join(t.TempDir(), "depscan-v232.db")})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer func() {
		if closeErr := st.Close(); closeErr != nil {
			t.Errorf("close sqlite: %v", closeErr)
		}
	}()
	sch := newDepScanTestScheme(t)

	repoObj := &faberv1beta1.Repository{
		ObjectMeta: metav1.ObjectMeta{Name: "gitops", Namespace: "faber"},
		Spec: faberv1beta1.RepositorySpec{
			URL: "https://github.com/acme/gitops",
			Forge: faberv1beta1.ForgeConfig{
				Provider:      faberv1beta1.ForgeProviderGitHub,
				Owner:         "acme",
				Repo:          "gitops",
				DefaultBranch: "main",
			},
		},
	}
	pbObj := &faberv1beta1.Playbook{
		ObjectMeta: metav1.ObjectMeta{Name: "gitops-dependency-upgrader", Namespace: "faber"},
		Spec: faberv1beta1.PlaybookSpec{
			Version: "2.2.0",
			Triggers: []faberv1beta1.PlaybookTrigger{{
				Name: "scan-1h",
				DependencyScan: &faberv1beta1.DependencyScanTrigger{
					Interval: &metav1.Duration{Duration: time.Hour},
					Managers: []faberv1beta1.DependencyManager{faberv1beta1.DependencyManagerK8sImage},
					MinimumReleaseAge: &faberv1beta1.MinimumReleaseAgeConfig{
						Patch: &metav1.Duration{Duration: 72 * time.Hour},
						Minor: &metav1.Duration{Duration: 168 * time.Hour},
					},
				},
			}},
			Prompt: "upgrade",
		},
	}
	autoObj := &faberv1beta1.Automation{
		ObjectMeta: metav1.ObjectMeta{Name: "gitops-upgrades", Namespace: "faber"},
		Spec: faberv1beta1.AutomationSpec{
			PlaybookRef:    &faberv1beta1.LocalObjectRef{Name: "gitops-dependency-upgrader"},
			RepositoryRefs: []faberv1beta1.LocalObjectRef{{Name: "gitops"}},
			Trust:          faberv1beta1.TrustLevelObserve,
		},
	}
	// External HTTPRoute exposing BOTH minor-app and patch-app.
	extRoute := makeUnstructured(
		schema.GroupVersionKind{Group: "gateway.networking.k8s.io", Version: "v1", Kind: "HTTPRoute"},
		"default", "public-routes",
		nil,
		map[string]any{
			"spec": map[string]any{
				"parentRefs": []any{map[string]any{"name": "envoy-external"}},
				"rules": []any{
					map[string]any{
						"backendRefs": []any{
							map[string]any{"name": "minor-app"},
							map[string]any{"name": "patch-app"},
						},
					},
				},
			},
		},
	)

	// Pre-seed a stale orphan observation that no longer has an update.
	if _, err := st.RecordPackageObservation(context.Background(), &store.PackageObservation{
		TenantNamespace: "faber",
		Repo:            "acme/gitops",
		Manager:         "flux-oci",
		PackageName:     "ghcr.io/faberops/charts/faber",
		Version:         "2.3.0",
		FirstSeenAt:     now.Add(-4 * time.Hour),
		UpdatedAt:       now.Add(-4 * time.Hour),
	}); err != nil {
		t.Fatalf("seed stale observation: %v", err)
	}

	k8sClient := fake.NewClientBuilder().
		WithScheme(sch).
		WithObjects(repoObj, pbObj, autoObj, extRoute).
		Build()

	repoFiles := map[string][]byte{
		"kubernetes/apps/default/minor-app/app/helmrelease.yaml": []byte(`apiVersion: helm.toolkit.fluxcd.io/v2
kind: HelmRelease
metadata:
  name: minor-app
  namespace: default
spec:
  values:
    controllers:
      minor-app:
        containers:
          app:
            image:
              repository: ghcr.io/acme/minor-app
              tag: 1.23.0
`),
		"kubernetes/apps/default/patch-app/app/helmrelease.yaml": []byte(`apiVersion: helm.toolkit.fluxcd.io/v2
kind: HelmRelease
metadata:
  name: patch-app
  namespace: default
spec:
  values:
    controllers:
      patch-app:
        containers:
          app:
            image:
              repository: ghcr.io/acme/patch-app
              tag: 1.43.5
`),
	}
	recentPub := now.Add(-1 * time.Hour)
	curNow := now
	poller, err := NewDependencyScanPoller(DependencyScanPollerConfig{
		K8sClient:             k8sClient,
		Store:                 st,
		FailedUpgradeCooldown: 6 * time.Hour,
		RepoFileReader: RepoFileTreeReaderFunc(func(_ context.Context, _ *faberv1beta1.Repository, _ string) (map[string][]byte, error) {
			return repoFiles, nil
		}),
		DatasourceResolver: DatasourceResolverFunc(func(_ context.Context, _ string, _ *faberv1beta1.Automation, dep upgrades.Dependency) (DatasourceResolution, error) {
			switch dep.PackageName {
			case "ghcr.io/acme/minor-app":
				return DatasourceResolution{Releases: []datasource.Release{{Version: "1.24.0", PublishedAt: &recentPub}}}, nil
			case "ghcr.io/acme/patch-app":
				return DatasourceResolution{Releases: []datasource.Release{{Version: "1.43.6", PublishedAt: &recentPub}}}, nil
			default:
				return DatasourceResolution{}, nil
			}
		}),
		Now: func() time.Time { return curNow },
	})
	if err != nil {
		t.Fatalf("NewDependencyScanPoller: %v", err)
	}

	// Scan 1: patch-app bypasses soak via external_exposure and creates 1 run;
	// minor-app does NOT bypass soak despite external_exposure; stale faber 2.3.0 is pruned.
	res1, err := poller.ScanOnce(context.Background(), "faber", "gitops-upgrades", "scan-1h", nil)
	if err != nil {
		t.Fatalf("ScanOnce 1: %v", err)
	}
	if len(res1.CreatedRuns) != 1 {
		t.Fatalf("expected 1 created run (patch-app only, minor-app must soak), got %v", res1.CreatedRuns)
	}
	if res1.Plan == nil || len(res1.Plan.Soaking) != 1 || res1.Plan.Soaking[0].Candidate.Dependency.PackageName != "ghcr.io/acme/minor-app" {
		t.Fatalf("expected minor-app to soak despite external exposure, got %+v", res1.Plan)
	}
	obsAfter1, err := st.ListPackageObservations(context.Background(), store.PackageObservationFilter{TenantNamespace: "faber", Repo: "acme/gitops"})
	if err != nil || len(obsAfter1) != 2 {
		t.Fatalf("expected stale observation pruned leaving 2 active observations, got %d (err=%v)", len(obsAfter1), err)
	}

	// Mark patch-app's run as Failed at now+5m.
	var failedRun faberv1beta1.AutomationRun
	if err := k8sClient.Get(context.Background(), client.ObjectKey{Namespace: "faber", Name: res1.CreatedRuns[0]}, &failedRun); err != nil {
		t.Fatalf("get created run: %v", err)
	}
	failedRun.Status.Phase = faberv1beta1.RunPhaseFailed
	fin := metav1.NewTime(now.Add(5 * time.Minute))
	failedRun.Status.FinishedAt = &fin
	if err := k8sClient.Update(context.Background(), &failedRun); err != nil {
		t.Fatalf("update failed run status: %v", err)
	}

	// Scan 2 at +1h (within 6h cooldown): must NOT re-create a run for patch-app.
	curNow = now.Add(1 * time.Hour)
	res2, err := poller.ScanOnce(context.Background(), "faber", "gitops-upgrades", "scan-1h", nil)
	if err != nil {
		t.Fatalf("ScanOnce 2: %v", err)
	}
	if len(res2.CreatedRuns) != 0 {
		t.Fatalf("expected failed upgrade suppressed during cooldown, got %v", res2.CreatedRuns)
	}

	// Scan 3 at +7h (past 6h cooldown): retries cleanly.
	curNow = now.Add(7 * time.Hour)
	res3, err := poller.ScanOnce(context.Background(), "faber", "gitops-upgrades", "scan-1h", nil)
	if err != nil {
		t.Fatalf("ScanOnce 3: %v", err)
	}
	if len(res3.CreatedRuns) != 1 {
		t.Fatalf("expected failed upgrade retried after cooldown, got %v", res3.CreatedRuns)
	}
}

func TestCountOpenUpgradeRuns(t *testing.T) {
	t.Parallel()
	scheme := newDepScanTestScheme(t)
	open := &faberv1beta1.PullRequestStatus{State: faberv1beta1.PullRequestStateOpen}
	closed := &faberv1beta1.PullRequestStatus{State: faberv1beta1.PullRequestStateClosed}
	makeRun := func(name string, phase faberv1beta1.RunPhase, pr *faberv1beta1.PullRequestStatus) *faberv1beta1.AutomationRun {
		return &faberv1beta1.AutomationRun{
			ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: name},
			Spec:       faberv1beta1.AutomationRunSpec{AutomationRef: faberv1beta1.LocalObjectRef{Name: "upgrades"}},
			Status:     faberv1beta1.AutomationRunStatus{Phase: phase, PR: pr},
		}
	}
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		makeRun("approved-or-waiting", faberv1beta1.RunPhaseWaitingApproval, open),
		makeRun("expired", faberv1beta1.RunPhaseCancelled, open),
		makeRun("failed", faberv1beta1.RunPhaseFailed, open),
		makeRun("running", faberv1beta1.RunPhaseRunning, nil),
		makeRun("closed", faberv1beta1.RunPhaseWaitingApproval, closed),
	).Build()
	p := &DependencyScanPoller{emitter: &triggerRunEmitter{k8sClient: k8sClient}}
	if got := p.countOpenUpgradeRuns(context.Background(), "ns", "upgrades"); got != 1 {
		t.Fatalf("open upgrade runs = %d, want 1", got)
	}
}

type supersededUpgradeForge struct {
	stubPRForgeClient
	number  int
	comment string
}

func (f *supersededUpgradeForge) ClosePullRequestWithComment(_ context.Context, number int, comment string) error {
	f.number, f.comment = number, comment
	return nil
}

func TestDependencyScanActiveGateDedupeAndSupersede(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 3, 2, 0, 0, 0, time.UTC)
	oldPub := now.Add(-72 * time.Hour)

	scheme := newDepScanTestScheme(t)
	st, err := store.OpenSQLite(context.Background(), store.SQLiteOptions{Path: filepath.Join(t.TempDir(), "depscan-dedupe.db")})
	if err != nil {
		t.Fatalf("store.OpenSQLite: %v", err)
	}
	t.Cleanup(func() {
		if closeErr := st.Close(); closeErr != nil {
			t.Errorf("close sqlite: %v", closeErr)
		}
	})

	repo := &faberv1beta1.Repository{
		ObjectMeta: metav1.ObjectMeta{Namespace: "faber", Name: "home-ops"},
		Spec: faberv1beta1.RepositorySpec{
			URL: "https://github.com/acme/home-ops",
			Forge: faberv1beta1.ForgeConfig{
				Provider:      faberv1beta1.ForgeProviderGitHub,
				Owner:         "acme",
				Repo:          "home-ops",
				DefaultBranch: "main",
			},
		},
	}
	maxPRs := int32(5)
	pb := &faberv1beta1.Playbook{
		ObjectMeta: metav1.ObjectMeta{Namespace: "faber", Name: "gitops-dependency-upgrader"},
		Spec: faberv1beta1.PlaybookSpec{
			Version: "2.2.1",
			Triggers: []faberv1beta1.PlaybookTrigger{
				{
					Name: "scan-1h",
					DependencyScan: &faberv1beta1.DependencyScanTrigger{
						Interval:         &metav1.Duration{Duration: time.Hour},
						Managers:         []faberv1beta1.DependencyManager{faberv1beta1.DependencyManagerK8sImage},
						MaxConcurrentPRs: &maxPRs,
					},
				},
			},
			Prompt: "upgrade",
		},
	}
	auto := &faberv1beta1.Automation{
		ObjectMeta: metav1.ObjectMeta{Namespace: "faber", Name: "gitops-dependency-upgrader"},
		Spec: faberv1beta1.AutomationSpec{
			RepositoryRefs: []faberv1beta1.LocalObjectRef{{Name: "home-ops"}},
			PlaybookRef:    &faberv1beta1.LocalObjectRef{Name: "gitops-dependency-upgrader"},
			Trust:          faberv1beta1.TrustLevelHITL,
		},
	}

	// Pre-seed a manual WaitingApproval run with a custom #hitl-demo-1 suffix for 1.43.6.
	manualRunID := "run-manual-1436"
	manualInput, err := json.Marshal(upgrades.BuildRunInputMap(upgrades.RunInput{
		Repo:        "acme/home-ops",
		Key:         "kubernetes/apps/media/plex/app/helmrelease.yaml:ghcr.io/home-operations/plex-next@1.43.6",
		Kind:        upgrades.UpgradeKindSingle,
		PackageName: "ghcr.io/home-operations/plex-next",
		UpdateType:  upgrades.UpdateTypePatch,
	}))
	if err != nil {
		t.Fatalf("json.Marshal manualInput: %v", err)
	}
	manualRun := &faberv1beta1.AutomationRun{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "faber",
			Name:      "gitops-dependency-upgrader-plex-hitl-1",
			Annotations: map[string]string{
				faberv1beta1.AnnotationRunID: manualRunID,
			},
		},
		Spec: faberv1beta1.AutomationRunSpec{
			AutomationRef: faberv1beta1.LocalObjectRef{Name: "gitops-dependency-upgrader"},
			DedupeKey:     "upgrade/kubernetes/apps/media/plex/app/helmrelease.yaml:ghcr.io/home-operations/plex-next@1.43.6#hitl-demo-1",
			Input:         &apiextensionsv1.JSON{Raw: manualInput},
		},
		Status: faberv1beta1.AutomationRunStatus{
			Phase:         faberv1beta1.RunPhaseWaitingApproval,
			TranscriptRef: manualRunID,
			PR:            &faberv1beta1.PullRequestStatus{Number: 34, State: faberv1beta1.PullRequestStateOpen},
			Approval: &faberv1beta1.ApprovalStatus{
				Required: true,
				State:    faberv1beta1.ApprovalStatePending,
			},
		},
	}
	if err := st.CreateRun(context.Background(), &store.Run{
		ID:         manualRunID,
		Namespace:  "faber",
		Name:       manualRun.Name,
		PolicyName: auto.Name,
		RepoName:   repo.Name,
		DedupeKey:  manualRun.Spec.DedupeKey,
		PRNumber:   34,
		PRState:    string(faberv1beta1.PullRequestStateOpen),
		Phase:      string(faberv1beta1.RunPhaseWaitingApproval),
		StartedAt:  now.Add(-2 * time.Hour),
	}); err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	if err := st.SaveCheckpoint(context.Background(), &store.Checkpoint{
		RunID:           manualRunID,
		PolicyNamespace: "faber",
		PolicyName:      auto.Name,
		RepoName:        repo.Name,
		Decision:        store.ApprovalDecisionPending,
		ExpiresAt:       now.Add(22 * time.Hour),
	}); err != nil {
		t.Fatalf("SaveCheckpoint: %v", err)
	}

	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(repo, pb, auto, manualRun).Build()
	repoFiles := map[string][]byte{
		"kubernetes/apps/media/plex/app/helmrelease.yaml": []byte(`apiVersion: helm.toolkit.fluxcd.io/v2
kind: HelmRelease
metadata:
  name: plex
  namespace: media
spec:
  values:
    controllers:
      plex:
        containers:
          app:
            image:
              repository: ghcr.io/home-operations/plex-next
              tag: 1.43.5
`),
	}

	latestVersion := "1.43.7"
	fc := &supersededUpgradeForge{}
	var logs bytes.Buffer
	poller, err := NewDependencyScanPoller(DependencyScanPollerConfig{
		K8sClient: k8sClient,
		Store:     st,
		Logger:    slog.New(slog.NewTextHandler(&logs, nil)),
		ForgeFactory: func(context.Context, *faberv1beta1.Repository) (forge.Forge, error) {
			return fc, nil
		},
		RepoFileReader: RepoFileTreeReaderFunc(func(_ context.Context, _ *faberv1beta1.Repository, _ string) (map[string][]byte, error) {
			return repoFiles, nil
		}),
		DatasourceResolver: DatasourceResolverFunc(func(_ context.Context, _ string, _ *faberv1beta1.Automation, _ upgrades.Dependency) (DatasourceResolution, error) {
			return DatasourceResolution{Releases: []datasource.Release{{Version: latestVersion, PublishedAt: &oldPub}}}, nil
		}),
		Now: func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewDependencyScanPoller: %v", err)
	}

	capped := pb.Spec.Triggers[0].DependencyScan.DeepCopy()
	one := int32(1)
	capped.MaxConcurrentPRs = &one
	cappedResult, err := poller.ScanOnce(context.Background(), "faber", auto.Name, "scan-1h", capped)
	if err != nil || len(cappedResult.CreatedRuns) != 0 || len(cappedResult.Plan.DeferredByConcurrency) != 1 {
		t.Fatalf("expected capped scan: %+v, %v", cappedResult, err)
	}
	holds := poller.UpgradeConcurrencyHolds("faber")
	if len(holds) != 1 || holds[0].OpenPRs != 1 || holds[0].Cap != 1 || holds[0].Held != 1 {
		t.Fatalf("expected one recorded cap hold, got %+v", holds)
	}
	logged := logs.String()
	if strings.Count(logged, "dependencyScan held upgrades at the open PR cap") != 1 ||
		!strings.Contains(logged, "level=INFO") ||
		!strings.Contains(logged, "automation=gitops-dependency-upgrader open_prs=1 cap=1 held=1") {
		t.Fatalf("expected one structured INFO cap notice, got %s", logged)
	}

	// 1. Same target version already WaitingApproval (even with #hitl-demo-1 suffix) -> skipped.
	latestVersion = "1.43.6"
	res1, err := poller.ScanOnce(context.Background(), "faber", "gitops-dependency-upgrader", "scan-1h", nil)
	if err != nil {
		t.Fatalf("ScanOnce 1: %v", err)
	}
	if len(res1.CreatedRuns) != 0 {
		t.Fatalf("expected 0 created runs when same version is already WaitingApproval, got %v", res1.CreatedRuns)
	}
	if holds := poller.UpgradeConcurrencyHolds("faber"); len(holds) != 0 {
		t.Fatalf("expected uncapped scan to clear the old notice, got %+v", holds)
	}

	// 2. Newer version 1.43.7 arrives -> stale 1.43.6 WaitingApproval run is superseded + 1 new run emitted.
	latestVersion = "1.43.7"
	res2, err := poller.ScanOnce(context.Background(), "faber", "gitops-dependency-upgrader", "scan-1h", nil)
	if err != nil {
		t.Fatalf("ScanOnce 2: %v", err)
	}
	if len(res2.CreatedRuns) != 1 {
		t.Fatalf("expected 1 created run for newer version 1.43.7, got %v", res2.CreatedRuns)
	}

	var updatedManual faberv1beta1.AutomationRun
	if err := k8sClient.Get(context.Background(), client.ObjectKey{Namespace: "faber", Name: manualRun.Name}, &updatedManual); err != nil {
		t.Fatalf("get superseded run: %v", err)
	}
	if updatedManual.Status.Phase != faberv1beta1.RunPhaseCancelled {
		t.Fatalf("expected superseded run phase Cancelled, got %s", updatedManual.Status.Phase)
	}
	if !strings.Contains(updatedManual.Status.Error, "superseded by") {
		t.Fatalf("expected superseded error reason, got %q", updatedManual.Status.Error)
	}
	if updatedManual.Status.PR.State != faberv1beta1.PullRequestStateClosed || fc.number != 34 || !strings.Contains(fc.comment, "superseded by") {
		t.Fatalf("expected close with a supersession comment, got PR=%+v number=%d comment=%q", updatedManual.Status.PR, fc.number, fc.comment)
	}
	stored, err := st.GetRun(context.Background(), manualRunID)
	if err != nil || stored.PRState != string(faberv1beta1.PullRequestStateClosed) {
		t.Fatalf("expected stored PR state closed, got %+v and %v", stored, err)
	}
	cp, err := st.GetCheckpoint(context.Background(), manualRunID)
	if err != nil {
		t.Fatalf("GetCheckpoint: %v", err)
	}
	if cp.Decision != store.ApprovalDecisionExpired {
		t.Fatalf("expected superseded checkpoint decision expired, got %s", cp.Decision)
	}

	// 3. Another scan while the 1.43.7 run is still Pending -> suppressed (no duplicate).
	res3, err := poller.ScanOnce(context.Background(), "faber", "gitops-dependency-upgrader", "scan-1h", nil)
	if err != nil {
		t.Fatalf("ScanOnce 3: %v", err)
	}
	if len(res3.CreatedRuns) != 0 {
		t.Fatalf("expected 0 created runs while 1.43.7 is still Pending, got %v", res3.CreatedRuns)
	}

	// 4. Newer version 1.43.8 arrives while 1.43.7 is Running -> deferred until in-flight run finishes.
	var run1437 faberv1beta1.AutomationRun
	if err := k8sClient.Get(context.Background(), client.ObjectKey{Namespace: "faber", Name: res2.CreatedRuns[0]}, &run1437); err != nil {
		t.Fatalf("get 1.43.7 run: %v", err)
	}
	run1437.Status.Phase = faberv1beta1.RunPhaseRunning
	if err := k8sClient.Update(context.Background(), &run1437); err != nil {
		t.Fatalf("update 1.43.7 run to Running: %v", err)
	}
	latestVersion = "1.43.8"
	res4, err := poller.ScanOnce(context.Background(), "faber", "gitops-dependency-upgrader", "scan-1h", nil)
	if err != nil {
		t.Fatalf("ScanOnce 4: %v", err)
	}
	if len(res4.CreatedRuns) != 0 {
		t.Fatalf("expected 0 created runs while prior version is Running, got %v", res4.CreatedRuns)
	}

	// 5. Same version 1.43.7 Succeeded with an open PR -> skipped.
	run1437.Status.Phase = faberv1beta1.RunPhaseSucceeded
	run1437.Status.PR = &faberv1beta1.PullRequestStatus{Number: 99, State: faberv1beta1.PullRequestStateOpen}
	if err := k8sClient.Update(context.Background(), &run1437); err != nil {
		t.Fatalf("update 1.43.7 run to Succeeded with open PR: %v", err)
	}
	latestVersion = "1.43.7"
	res5, err := poller.ScanOnce(context.Background(), "faber", "gitops-dependency-upgrader", "scan-1h", nil)
	if err != nil {
		t.Fatalf("ScanOnce 5: %v", err)
	}
	if len(res5.CreatedRuns) != 0 {
		t.Fatalf("expected 0 created runs when open PR already exists for 1.43.7, got %v", res5.CreatedRuns)
	}

	run1437.Status.Phase = faberv1beta1.RunPhaseCancelled
	run1437.Status.PR.State = faberv1beta1.PullRequestStateClosed
	if err := k8sClient.Update(context.Background(), &run1437); err != nil {
		t.Fatalf("update 1.43.7 run with closed PR: %v", err)
	}
	now = now.Add(time.Hour)
	replanned, err := poller.ScanOnce(context.Background(), "faber", auto.Name, "scan-1h", nil)
	if err != nil || len(replanned.CreatedRuns) != 1 {
		t.Fatalf("expected the next scan to re-plan the abandoned version: %+v, %v", replanned, err)
	}
}

func TestDependencyScanInitialDelayAndIdempotentSync(t *testing.T) {
	t.Parallel()

	st, err := store.OpenSQLite(context.Background(), store.SQLiteOptions{Path: t.TempDir() + "/cursor.db"})
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	t.Cleanup(func() {
		if closeErr := st.Close(); closeErr != nil {
			t.Errorf("close sqlite store: %v", closeErr)
		}
	})

	now := time.Date(2026, 12, 3, 15, 0, 0, 0, time.UTC)
	p := &DependencyScanPoller{
		cursorStore: st,
		now:         func() time.Time { return now },
		automations: make(map[string]*depScanAutomationState),
	}

	// No persisted cursor -> full interval.
	if got := p.initialScanDelay(context.Background(), "faber", "upgrader", "scan-1h", time.Hour); got != time.Hour {
		t.Fatalf("no cursor delay = %v, want 1h", got)
	}

	// Cursor updated 20m ago -> 40m remaining.
	key := DependencyScanCursorStorageKey("faber", "upgrader", "scan-1h")
	if err := st.UpsertTriggerCursor(context.Background(), store.TriggerCursor{
		Key:       key,
		Cursor:    `{}`,
		UpdatedAt: now.Add(-20 * time.Minute),
	}); err != nil {
		t.Fatalf("UpsertTriggerCursor fresh: %v", err)
	}
	if got := p.initialScanDelay(context.Background(), "faber", "upgrader", "scan-1h", time.Hour); got != 40*time.Minute {
		t.Fatalf("fresh cursor delay = %v, want 40m", got)
	}

	// Cursor updated 90m ago -> overdue (0 delay).
	if err := st.UpsertTriggerCursor(context.Background(), store.TriggerCursor{
		Key:       key,
		Cursor:    `{}`,
		UpdatedAt: now.Add(-90 * time.Minute),
	}); err != nil {
		t.Fatalf("UpsertTriggerCursor overdue: %v", err)
	}
	if got := p.initialScanDelay(context.Background(), "faber", "upgrader", "scan-1h", time.Hour); got != 0 {
		t.Fatalf("overdue cursor delay = %v, want 0", got)
	}

	// replaceAutomationEntries must keep the existing state when entries are unchanged.
	entries := []depScanTriggerEntry{{
		triggerName: "scan-1h",
		spec:        &faberv1beta1.DependencyScanTrigger{Interval: &metav1.Duration{Duration: time.Hour}},
	}}
	p.replaceAutomationEntries("faber", "upgrader", entries)
	firstState := p.automations["faber/upgrader"]
	p.replaceAutomationEntries("faber", "upgrader", []depScanTriggerEntry{{
		triggerName: "scan-1h",
		spec:        &faberv1beta1.DependencyScanTrigger{Interval: &metav1.Duration{Duration: time.Hour}},
	}})
	if p.automations["faber/upgrader"] != firstState {
		t.Fatal("replaceAutomationEntries recreated state even though trigger entries were unchanged")
	}
}

func TestDependencyScanDropsDependenciesOutsidePolicyAllowPaths(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 5, 9, 0, 0, 0, time.UTC)
	oldPub := now.Add(-10 * 24 * time.Hour)

	scheme := newDepScanTestScheme(t)
	st, err := store.OpenSQLite(context.Background(), store.SQLiteOptions{Path: filepath.Join(t.TempDir(), "depscan-scope.db")})
	if err != nil {
		t.Fatalf("store.OpenSQLite: %v", err)
	}
	t.Cleanup(func() {
		if closeErr := st.Close(); closeErr != nil {
			t.Errorf("close sqlite: %v", closeErr)
		}
	})

	repo := &faberv1beta1.Repository{
		ObjectMeta: metav1.ObjectMeta{Namespace: "faber", Name: "home-ops"},
		Spec: faberv1beta1.RepositorySpec{
			URL: "https://github.com/acme/home-ops",
			Forge: faberv1beta1.ForgeConfig{
				Provider:      faberv1beta1.ForgeProviderGitHub,
				Owner:         "acme",
				Repo:          "home-ops",
				DefaultBranch: "main",
			},
			Guardrails: faberv1beta1.RepositoryGuardrails{
				AllowPaths: []string{"kubernetes/apps/**"},
			},
		},
	}
	pb := &faberv1beta1.Playbook{
		ObjectMeta: metav1.ObjectMeta{Namespace: "faber", Name: "gitops-dependency-upgrader"},
		Spec: faberv1beta1.PlaybookSpec{
			Version: "2.2.1",
			Triggers: []faberv1beta1.PlaybookTrigger{
				{
					Name: "scan-1h",
					DependencyScan: &faberv1beta1.DependencyScanTrigger{
						Interval: &metav1.Duration{Duration: time.Hour},
						MinimumReleaseAge: &faberv1beta1.MinimumReleaseAgeConfig{
							Default: &metav1.Duration{Duration: 72 * time.Hour},
						},
					},
				},
			},
			Actions: []faberv1beta1.PlaybookAction{
				{
					Name: "open-pr",
					Kind: faberv1beta1.ActionKindOpenPR,
					BlastRadius: &faberv1beta1.BlastRadius{
						Paths: []string{"kubernetes/apps/**"},
					},
				},
			},
		},
	}
	auto := &faberv1beta1.Automation{
		ObjectMeta: metav1.ObjectMeta{Namespace: "faber", Name: "gitops-dependency-upgrader"},
		Spec: faberv1beta1.AutomationSpec{
			RepositoryRefs: []faberv1beta1.LocalObjectRef{{Name: "home-ops"}},
			PlaybookRef:    &faberv1beta1.LocalObjectRef{Name: "gitops-dependency-upgrader"},
		},
	}

	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(repo, pb, auto).Build()
	repoFiles := map[string][]byte{
		".kritika.yaml": []byte(`# renovate: datasource=docker depName=home-operations/flate
tag: v0.8.0
`),
		".github/workflows/ci.yaml": []byte(`jobs:
  build:
    steps:
      - uses: actions/checkout@v4
`),
		"kubernetes/apps/media/plex/app/helmrelease.yaml": []byte(`apiVersion: helm.toolkit.fluxcd.io/v2
kind: HelmRelease
metadata:
  name: plex
  namespace: media
spec:
  values:
    controllers:
      plex:
        containers:
          app:
            image:
              repository: ghcr.io/home-operations/plex-next
              tag: 1.43.5
`),
	}

	var askedPackages []string
	poller, err := NewDependencyScanPoller(DependencyScanPollerConfig{
		K8sClient: k8sClient,
		Store:     st,
		RepoFileReader: RepoFileTreeReaderFunc(func(_ context.Context, _ *faberv1beta1.Repository, _ string) (map[string][]byte, error) {
			return repoFiles, nil
		}),
		DatasourceResolver: DatasourceResolverFunc(func(_ context.Context, _ string, _ *faberv1beta1.Automation, dep upgrades.Dependency) (DatasourceResolution, error) {
			askedPackages = append(askedPackages, dep.PackageName)
			return DatasourceResolution{Releases: []datasource.Release{{Version: "1.43.6", PublishedAt: &oldPub}}}, nil
		}),
		Now: func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewDependencyScanPoller: %v", err)
	}

	res, err := poller.ScanOnce(context.Background(), "faber", "gitops-dependency-upgrader", "scan-1h", nil)
	if err != nil {
		t.Fatalf("ScanOnce: %v", err)
	}

	if res.OutOfScopeSkipped != 2 {
		t.Fatalf("OutOfScopeSkipped = %d, want 2: %+v", res.OutOfScopeSkipped, res)
	}
	for _, pkg := range askedPackages {
		if pkg == "home-operations/flate" || pkg == "actions/checkout" {
			t.Fatalf("out of scope package %q must not be resolved upstream", pkg)
		}
	}
	if len(res.CreatedRuns) != 1 {
		t.Fatalf("CreatedRuns = %v, want exactly the in scope plex upgrade", res.CreatedRuns)
	}

	obsList, err := st.ListPackageObservations(context.Background(), store.PackageObservationFilter{
		TenantNamespace: "faber",
		Repo:            "acme/home-ops",
	})
	if err != nil {
		t.Fatalf("ListPackageObservations: %v", err)
	}
	if len(obsList) != 1 {
		t.Fatalf("expected only the in scope observation, got %+v", obsList)
	}
	if obsList[0].PackageName != "ghcr.io/home-operations/plex-next" {
		t.Fatalf("unexpected observation package %q", obsList[0].PackageName)
	}
}

func TestDependencyScanSupersedesOlderTargetVersionObservation(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 5, 9, 0, 0, 0, time.UTC)
	maturedPub := now.Add(-96 * time.Hour)
	soakingPub := now.Add(-2 * time.Hour)

	scheme := newDepScanTestScheme(t)
	st, err := store.OpenSQLite(context.Background(), store.SQLiteOptions{Path: filepath.Join(t.TempDir(), "depscan-supersede.db")})
	if err != nil {
		t.Fatalf("store.OpenSQLite: %v", err)
	}
	t.Cleanup(func() {
		if closeErr := st.Close(); closeErr != nil {
			t.Errorf("close sqlite: %v", closeErr)
		}
	})

	repo := &faberv1beta1.Repository{
		ObjectMeta: metav1.ObjectMeta{Namespace: "faber", Name: "home-ops"},
		Spec: faberv1beta1.RepositorySpec{
			URL: "https://github.com/acme/home-ops",
			Forge: faberv1beta1.ForgeConfig{
				Provider:      faberv1beta1.ForgeProviderGitHub,
				Owner:         "acme",
				Repo:          "home-ops",
				DefaultBranch: "main",
			},
		},
	}
	pb := &faberv1beta1.Playbook{
		ObjectMeta: metav1.ObjectMeta{Namespace: "faber", Name: "gitops-dependency-upgrader"},
		Spec: faberv1beta1.PlaybookSpec{
			Version: "2.2.1",
			Triggers: []faberv1beta1.PlaybookTrigger{
				{
					Name: "scan-1h",
					DependencyScan: &faberv1beta1.DependencyScanTrigger{
						Interval: &metav1.Duration{Duration: time.Hour},
						MinimumReleaseAge: &faberv1beta1.MinimumReleaseAgeConfig{
							Default: &metav1.Duration{Duration: 72 * time.Hour},
							Patch:   &metav1.Duration{Duration: 72 * time.Hour},
						},
					},
				},
			},
		},
	}
	auto := &faberv1beta1.Automation{
		ObjectMeta: metav1.ObjectMeta{Namespace: "faber", Name: "gitops-dependency-upgrader"},
		Spec: faberv1beta1.AutomationSpec{
			RepositoryRefs: []faberv1beta1.LocalObjectRef{{Name: "home-ops"}},
			PlaybookRef:    &faberv1beta1.LocalObjectRef{Name: "gitops-dependency-upgrader"},
		},
	}

	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(repo, pb, auto).Build()
	repoFiles := map[string][]byte{
		"kubernetes/apps/media/plex/app/helmrelease.yaml": []byte(`apiVersion: helm.toolkit.fluxcd.io/v2
kind: HelmRelease
metadata:
  name: plex
  namespace: media
spec:
  values:
    controllers:
      plex:
        containers:
          app:
            image:
              repository: ghcr.io/home-operations/plex-next
              tag: 1.43.5
`),
	}

	poller, err := NewDependencyScanPoller(DependencyScanPollerConfig{
		K8sClient: k8sClient,
		Store:     st,
		RepoFileReader: RepoFileTreeReaderFunc(func(_ context.Context, _ *faberv1beta1.Repository, _ string) (map[string][]byte, error) {
			return repoFiles, nil
		}),
		DatasourceResolver: DatasourceResolverFunc(func(_ context.Context, _ string, _ *faberv1beta1.Automation, _ upgrades.Dependency) (DatasourceResolution, error) {
			return DatasourceResolution{Releases: []datasource.Release{
				{Version: "1.43.6", PublishedAt: &maturedPub},
				{Version: "1.43.7", PublishedAt: &soakingPub},
			}}, nil
		}),
		Now: func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewDependencyScanPoller: %v", err)
	}

	res, err := poller.ScanOnce(context.Background(), "faber", "gitops-dependency-upgrader", "scan-1h", nil)
	if err != nil {
		t.Fatalf("ScanOnce: %v", err)
	}
	if len(res.CreatedRuns) != 1 {
		t.Fatalf("CreatedRuns = %v, want the matured fallback upgrade", res.CreatedRuns)
	}

	obsList, err := st.ListPackageObservations(context.Background(), store.PackageObservationFilter{
		TenantNamespace: "faber",
		Repo:            "acme/home-ops",
	})
	if err != nil {
		t.Fatalf("ListPackageObservations: %v", err)
	}
	if len(obsList) != 1 {
		t.Fatalf("expected exactly one observation per package, got %+v", obsList)
	}
	obs := obsList[0]
	if obs.Version != "1.43.7" {
		t.Fatalf("observation version = %q, want the tracked newest target 1.43.7", obs.Version)
	}
	if obs.Metadata == nil {
		t.Fatal("expected observation metadata")
	}
	if obs.Metadata.CurrentVersion != "1.43.5" {
		t.Fatalf("observation currentVersion = %q, want 1.43.5", obs.Metadata.CurrentVersion)
	}
	if obs.Metadata.SoakReadyAt == nil {
		t.Fatal("expected observation to carry a soakReadyAt")
	}
}

func TestDependencyScanExistingOpenPRsDoNotStarveFreshCandidates(t *testing.T) {
	scheme := newDepScanTestScheme(t)
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	oldPub := now.Add(-10 * 24 * time.Hour)

	repo := &faberv1beta1.Repository{
		ObjectMeta: metav1.ObjectMeta{Name: "home-ops", Namespace: "faber"},
		Spec: faberv1beta1.RepositorySpec{
			URL: "https://github.com/acme/home-ops",
			Forge: faberv1beta1.ForgeConfig{
				Provider:      faberv1beta1.ForgeProviderGitHub,
				Owner:         "acme",
				Repo:          "home-ops",
				DefaultBranch: "main",
			},
			Guardrails: faberv1beta1.RepositoryGuardrails{AllowPaths: []string{"kubernetes/apps/**"}},
		},
	}
	maxCap := int32(3)
	pb := &faberv1beta1.Playbook{
		ObjectMeta: metav1.ObjectMeta{Name: "gitops-dependency-upgrader", Namespace: "faber"},
		Spec: faberv1beta1.PlaybookSpec{
			Version:     "2.3.0",
			Description: "test",
			Prompt:      "upgrade",
			Triggers: []faberv1beta1.PlaybookTrigger{{
				Name: "scan-1h",
				DependencyScan: &faberv1beta1.DependencyScanTrigger{
					Interval:         &metav1.Duration{Duration: time.Hour},
					Managers:         []faberv1beta1.DependencyManager{"k8s-image"},
					MaxConcurrentPRs: &maxCap,
				},
			}},
		},
	}
	auto := &faberv1beta1.Automation{
		ObjectMeta: metav1.ObjectMeta{Name: "gitops-dependency-upgrader", Namespace: "faber"},
		Spec: faberv1beta1.AutomationSpec{
			PlaybookRef:    &faberv1beta1.LocalObjectRef{Name: "gitops-dependency-upgrader"},
			RepositoryRefs: []faberv1beta1.LocalObjectRef{{Name: "home-ops"}},
		},
	}
	// alpha already has a WaitingApproval open PR (counts toward openPRs = 1).
	alphaRun := &faberv1beta1.AutomationRun{
		ObjectMeta: metav1.ObjectMeta{Name: "deps-alpha-111111", Namespace: "faber"},
		Spec: faberv1beta1.AutomationRunSpec{
			AutomationRef: faberv1beta1.LocalObjectRef{Name: auto.Name},
			DedupeKey:     "upgrade/kubernetes/apps/alpha/helmrelease.yaml:ghcr.io/acme/alpha@1.0.1",
		},
		Status: faberv1beta1.AutomationRunStatus{
			Phase: faberv1beta1.RunPhaseWaitingApproval,
			PR:    &faberv1beta1.PullRequestStatus{Number: 101, State: faberv1beta1.PullRequestStateOpen},
		},
	}
	// bravo already has a Failed run whose PR is still open (skipped by gate).
	bravoRun := &faberv1beta1.AutomationRun{
		ObjectMeta: metav1.ObjectMeta{Name: "deps-bravo-222222", Namespace: "faber"},
		Spec: faberv1beta1.AutomationRunSpec{
			AutomationRef: faberv1beta1.LocalObjectRef{Name: auto.Name},
			DedupeKey:     "upgrade/kubernetes/apps/bravo/helmrelease.yaml:ghcr.io/acme/bravo@2.0.1",
		},
		Status: faberv1beta1.AutomationRunStatus{
			Phase: faberv1beta1.RunPhaseFailed,
			PR:    &faberv1beta1.PullRequestStatus{Number: 102, State: faberv1beta1.PullRequestStateOpen},
		},
	}

	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(repo, pb, auto, alphaRun, bravoRun).Build()
	st, err := store.OpenSQLite(context.Background(), store.SQLiteOptions{Path: filepath.Join(t.TempDir(), "state.db")})
	if err != nil {
		t.Fatalf("store.OpenSQLite: %v", err)
	}
	t.Cleanup(func() {
		if closeErr := st.Close(); closeErr != nil {
			t.Errorf("close sqlite: %v", closeErr)
		}
	})

	makeHR := func(name, tag string) []byte {
		return []byte("apiVersion: helm.toolkit.fluxcd.io/v2\nkind: HelmRelease\nmetadata:\n  name: " + name + "\n  namespace: default\nspec:\n  values:\n    controllers:\n      app:\n        containers:\n          app:\n            image:\n              repository: ghcr.io/acme/" + name + "\n              tag: " + tag + "\n")
	}
	repoFiles := map[string][]byte{
		"kubernetes/apps/alpha/helmrelease.yaml":   makeHR("alpha", "1.0.0"),
		"kubernetes/apps/bravo/helmrelease.yaml":   makeHR("bravo", "2.0.0"),
		"kubernetes/apps/charlie/helmrelease.yaml": makeHR("charlie", "3.0.0"),
		"kubernetes/apps/delta/helmrelease.yaml":   makeHR("delta", "4.0.0"),
		"kubernetes/apps/echo/helmrelease.yaml":    makeHR("echo", "5.0.0"),
	}
	nextVer := map[string]string{
		"ghcr.io/acme/alpha":   "1.0.1",
		"ghcr.io/acme/bravo":   "2.0.1",
		"ghcr.io/acme/charlie": "3.0.1",
		"ghcr.io/acme/delta":   "4.0.1",
		"ghcr.io/acme/echo":    "5.0.1",
	}

	poller, err := NewDependencyScanPoller(DependencyScanPollerConfig{
		K8sClient: k8sClient,
		Store:     st,
		RepoFileReader: RepoFileTreeReaderFunc(func(_ context.Context, _ *faberv1beta1.Repository, _ string) (map[string][]byte, error) {
			return repoFiles, nil
		}),
		DatasourceResolver: DatasourceResolverFunc(func(_ context.Context, _ string, _ *faberv1beta1.Automation, dep upgrades.Dependency) (DatasourceResolution, error) {
			return DatasourceResolution{Releases: []datasource.Release{{Version: nextVer[dep.PackageName], PublishedAt: &oldPub}}}, nil
		}),
		Now: func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewDependencyScanPoller: %v", err)
	}

	res, err := poller.ScanOnce(context.Background(), "faber", auto.Name, "scan-1h", nil)
	if err != nil {
		t.Fatalf("ScanOnce: %v", err)
	}
	// openPRs = 1 (alpha), cap = 3 -> 2 free slots. alpha and bravo already have open PRs,
	// so charlie and delta must fill the 2 free slots and only echo should be held at the cap.
	if len(res.CreatedRuns) != 2 {
		t.Fatalf("CreatedRuns = %v (len %d), want 2 fresh runs (charlie and delta)", res.CreatedRuns, len(res.CreatedRuns))
	}
	if len(res.Plan.DeferredByConcurrency) != 1 {
		t.Fatalf("DeferredByConcurrency = %+v (len %d), want 1 held upgrade (echo)", res.Plan.DeferredByConcurrency, len(res.Plan.DeferredByConcurrency))
	}
	holds := poller.UpgradeConcurrencyHolds("faber")
	if len(holds) != 1 || holds[0].OpenPRs != 1 || holds[0].Cap != 3 || holds[0].Held != 1 {
		t.Fatalf("UpgradeConcurrencyHolds = %+v, want open_prs=1 cap=3 held=1", holds)
	}
}
