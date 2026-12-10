package main

import (
	"context"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/catalog"
	"github.com/faberops/faber/internal/observability"
	"github.com/faberops/faber/internal/operator/controller"
	"github.com/faberops/faber/internal/operator/forge"
	"github.com/faberops/faber/internal/operator/learning"
	"github.com/faberops/faber/internal/operator/trigger"
	"github.com/faberops/faber/internal/store"
	"github.com/faberops/faber/internal/ui"
)

func TestParseFlagsDefaults(t *testing.T) {
	t.Setenv("FABER_CATALOG_SOURCES", "")
	t.Setenv("FABER_CATALOG_REFRESH_INTERVAL", "")
	t.Setenv("FABER_CATALOG_TOKEN", "")
	t.Setenv("FABER_STORE_DRIVER", "")
	t.Setenv("FABER_POSTGRES_DSN", "")
	t.Setenv("FABER_LEADER_ELECTION_NAMESPACE", "")
	t.Setenv("FABER_PUBLIC_URL", "")
	t.Setenv("FABER_NOTIFY_WEBHOOK_URL", "")
	t.Setenv("FABER_NOTIFY_WEBHOOK_SECRET", "")
	t.Setenv("FABER_NOTIFY_MATRIX_HOMESERVER", "")
	t.Setenv("FABER_NOTIFY_MATRIX_ROOM", "")
	t.Setenv("FABER_MATRIX_ACCESS_TOKEN", "")
	t.Setenv("FABER_AUTH_MODE", "")
	t.Setenv("FABER_OIDC_ISSUER_URL", "")
	t.Setenv("FABER_OIDC_AUDIENCE", "")
	t.Setenv("FABER_OIDC_JWKS_URL", "")
	t.Setenv("FABER_OIDC_USERNAME_CLAIM", "")
	t.Setenv("FABER_AUDIT_LOG_PATH", "")
	t.Setenv("FABER_WATCH_NAMESPACE", "")

	cfg, err := parseFlags(nil)
	if err != nil {
		t.Fatalf("parseFlags(nil) failed: %v", err)
	}
	if cfg.healthProbeAddr != ":8081" {
		t.Errorf("healthProbeAddr = %q, want :8081", cfg.healthProbeAddr)
	}
	if cfg.metricsAddr != ":9090" {
		t.Errorf("metricsAddr = %q, want :9090", cfg.metricsAddr)
	}
	if cfg.apiAddr != ":8080" {
		t.Errorf("apiAddr = %q, want :8080", cfg.apiAddr)
	}
	if cfg.storeDriver != store.DriverSQLite {
		t.Errorf("storeDriver = %q, want %q", cfg.storeDriver, store.DriverSQLite)
	}
	if cfg.leaderElect {
		t.Errorf("leaderElect = true for sqlite default, want false")
	}
	if cfg.leaderElectionID != "faber-controller.faberops.dev" {
		t.Errorf("leaderElectionID = %q, want faber-controller.faberops.dev", cfg.leaderElectionID)
	}
	if cfg.leaderElectionNamespace != "" {
		t.Errorf("leaderElectionNamespace = %q, want empty", cfg.leaderElectionNamespace)
	}
	if cfg.prSyncInterval != 10*time.Minute {
		t.Errorf("prSyncInterval = %v, want 10m", cfg.prSyncInterval)
	}
	if cfg.globalMaxCostUSD24h != 0 {
		t.Errorf("globalMaxCostUSD24h = %v, want 0", cfg.globalMaxCostUSD24h)
	}
	if cfg.namespaceMaxCostUSD24h != 0 {
		t.Errorf("namespaceMaxCostUSD24h = %v, want 0", cfg.namespaceMaxCostUSD24h)
	}
	if cfg.allowCrossNamespaceRefs {
		t.Errorf("allowCrossNamespaceRefs = true, want false")
	}
	if cfg.authMode != ui.AuthModeNone {
		t.Errorf("authMode = %q, want none", cfg.authMode)
	}
	if cfg.oidcUsernameClaim != "email" {
		t.Errorf("oidcUsernameClaim = %q, want email", cfg.oidcUsernameClaim)
	}
	if cfg.auditLogPath != "" {
		t.Errorf("auditLogPath = %q, want empty", cfg.auditLogPath)
	}
	if cfg.retentionDays != 90 {
		t.Errorf("retentionDays = %d, want 90", cfg.retentionDays)
	}
	if cfg.retentionInterval != 6*time.Hour {
		t.Errorf("retentionInterval = %v, want 6h", cfg.retentionInterval)
	}
	if cfg.publicURL != "https://faber.example.com" {
		t.Errorf("publicURL = %q, want https://faber.example.com", cfg.publicURL)
	}
	if !cfg.attribution {
		t.Errorf("attribution = false, want true")
	}
	if cfg.attributionName != forge.DefaultAttributionName {
		t.Errorf("attributionName = %q, want %q", cfg.attributionName, forge.DefaultAttributionName)
	}
	if cfg.attributionEmail != forge.DefaultAttributionEmail {
		t.Errorf("attributionEmail = %q, want %q", cfg.attributionEmail, forge.DefaultAttributionEmail)
	}

	disabledAttrCfg, err := parseFlags([]string{
		"--attribution=false",
		"--attribution-name=Acme Bot",
		"--attribution-email=bot@acme.example",
	})
	if err != nil {
		t.Fatalf("parseFlags(attribution) failed: %v", err)
	}
	if disabledAttrCfg.attribution {
		t.Errorf("attribution = true, want false")
	}
	if disabledAttrCfg.attributionName != "Acme Bot" {
		t.Errorf("attributionName = %q, want Acme Bot", disabledAttrCfg.attributionName)
	}
	if disabledAttrCfg.attributionEmail != "bot@acme.example" {
		t.Errorf("attributionEmail = %q, want bot@acme.example", disabledAttrCfg.attributionEmail)
	}

	disabledCfg, err := parseFlags([]string{
		"--pr-sync-interval=0",
		"--global-max-cost-usd-24h=2.5",
		"--retention-days=0",
		"--retention-interval=12h",
	})
	if err != nil {
		t.Fatalf("parseFlags(custom safety/retention) failed: %v", err)
	}
	if disabledCfg.prSyncInterval != 0 {
		t.Errorf("disabled prSyncInterval = %v, want 0", disabledCfg.prSyncInterval)
	}
	if disabledCfg.globalMaxCostUSD24h != 2.5 {
		t.Errorf("globalMaxCostUSD24h = %v, want 2.5", disabledCfg.globalMaxCostUSD24h)
	}
	if disabledCfg.retentionDays != 0 {
		t.Errorf("retentionDays = %d, want 0", disabledCfg.retentionDays)
	}
	if disabledCfg.retentionInterval != 12*time.Hour {
		t.Errorf("retentionInterval = %v, want 12h", disabledCfg.retentionInterval)
	}

	if _, err := parseFlags([]string{"--global-max-cost-usd-24h=-1"}); err == nil {
		t.Errorf("expected error for negative --global-max-cost-usd-24h")
	}
	if _, err := parseFlags([]string{"--namespace-max-cost-usd-24h=-0.5"}); err == nil {
		t.Errorf("expected error for negative --namespace-max-cost-usd-24h")
	}
	if _, err := parseFlags([]string{"--auth-mode=basic"}); err == nil {
		t.Errorf("expected error for invalid --auth-mode")
	}
	if _, err := parseFlags([]string{"--auth-mode=oidc"}); err == nil {
		t.Errorf("expected error for --auth-mode=oidc without issuer and audience")
	}
	if _, err := parseFlags([]string{"--auth-mode=oidc", "--oidc-issuer-url=https://idp.example.com"}); err == nil {
		t.Errorf("expected error for --auth-mode=oidc without audience")
	}
	oidcCfg, err := parseFlags([]string{
		"--auth-mode=oidc",
		"--oidc-issuer-url=https://idp.example.com",
		"--oidc-audience=faber",
		"--oidc-jwks-url=https://idp.example.com/jwks",
		"--oidc-username-claim=preferred_username",
		"--allow-cross-namespace-refs=true",
		"--namespace-max-cost-usd-24h=1.25",
		"--audit-log-path=/var/log/faber/audit.jsonl",
	})
	if err != nil {
		t.Fatalf("parseFlags(oidc/stage9a) failed: %v", err)
	}
	if oidcCfg.authMode != ui.AuthModeOIDC || oidcCfg.oidcAudience != "faber" || oidcCfg.oidcUsernameClaim != "preferred_username" ||
		!oidcCfg.allowCrossNamespaceRefs || oidcCfg.namespaceMaxCostUSD24h != 1.25 || oidcCfg.auditLogPath != "/var/log/faber/audit.jsonl" {
		t.Errorf("unexpected stage9a parsed config: %+v", oidcCfg)
	}
	k8sAuthCfg, err := parseFlags([]string{"--auth-mode=k8s", "--audit-log-path=stdout"})
	if err != nil {
		t.Fatalf("parseFlags(k8s auth) failed: %v", err)
	}
	if k8sAuthCfg.authMode != ui.AuthModeK8s || k8sAuthCfg.auditLogPath != "stdout" {
		t.Errorf("unexpected k8s auth config: %+v", k8sAuthCfg)
	}
	if _, err := parseFlags([]string{"--retention-days=-5"}); err == nil {
		t.Errorf("expected error for negative --retention-days")
	}
	if _, err := parseFlags([]string{"--retention-interval=-1h"}); err == nil {
		t.Errorf("expected error for negative --retention-interval")
	}
	if _, err := parseFlags([]string{"--public-url=ftp://bad"}); err == nil {
		t.Errorf("expected error for invalid --public-url scheme")
	}
	if _, err := parseFlags([]string{"--notify-matrix-homeserver=https://matrix.example.com"}); err == nil {
		t.Errorf("expected error for incomplete matrix notification config")
	}

	t.Setenv("FABER_MATRIX_ACCESS_TOKEN", "syt_test_token")
	notifyCfg, err := parseFlags([]string{
		"--public-url=https://faber.example.com/",
		"--notify-webhook-url=https://hooks.example.com/faber",
		"--notify-matrix-homeserver=https://matrix.example.com/",
		"--notify-matrix-room=!ops:example.com",
	})
	if err != nil {
		t.Fatalf("parseFlags(notifications) failed: %v", err)
	}
	if notifyCfg.publicURL != "https://faber.example.com" {
		t.Errorf("trimmed publicURL = %q, want https://faber.example.com", notifyCfg.publicURL)
	}
	if notifyCfg.notifyWebhookURL != "https://hooks.example.com/faber" {
		t.Errorf("notifyWebhookURL = %q", notifyCfg.notifyWebhookURL)
	}
	if notifyCfg.notifyMatrixHomeserver != "https://matrix.example.com" || notifyCfg.notifyMatrixRoom != "!ops:example.com" || notifyCfg.notifyMatrixAccessToken != "syt_test_token" {
		t.Errorf("unexpected matrix notification config: hs=%q room=%q hasToken=%v",
			notifyCfg.notifyMatrixHomeserver, notifyCfg.notifyMatrixRoom, notifyCfg.notifyMatrixAccessToken != "")
	}
}

func TestParseFlagsPostgresAndLeaderElection(t *testing.T) {
	t.Setenv("FABER_POSTGRES_DSN", "postgres://faber:secret@db:5432/faber")

	// Postgres defaults leader-elect to true when not explicitly overridden.
	pgCfg, err := parseFlags([]string{
		"--store-driver=postgres",
		"--leader-election-namespace=faber",
	})
	if err != nil {
		t.Fatalf("parseFlags(postgres) failed: %v", err)
	}
	if pgCfg.storeDriver != store.DriverPostgres {
		t.Errorf("storeDriver = %q, want postgres", pgCfg.storeDriver)
	}
	if pgCfg.postgresDSN != "postgres://faber:secret@db:5432/faber" {
		t.Errorf("postgresDSN did not fall back to FABER_POSTGRES_DSN")
	}
	if !pgCfg.leaderElect {
		t.Errorf("leaderElect = false for postgres default, want true")
	}
	if pgCfg.leaderElectionNamespace != "faber" {
		t.Errorf("leaderElectionNamespace = %q, want faber", pgCfg.leaderElectionNamespace)
	}

	opts := newManagerOptions(pgCfg)
	if !opts.LeaderElection || opts.LeaderElectionID != "faber-controller.faberops.dev" || opts.LeaderElectionNamespace != "faber" {
		t.Fatalf("unexpected manager leader election options: enabled=%v id=%q ns=%q",
			opts.LeaderElection, opts.LeaderElectionID, opts.LeaderElectionNamespace)
	}

	// Explicit --leader-elect=false overrides postgres default.
	pgNoLE, err := parseFlags([]string{
		"--store-driver=postgres",
		"--leader-elect=false",
	})
	if err != nil {
		t.Fatalf("parseFlags(postgres --leader-elect=false) failed: %v", err)
	}
	if pgNoLE.leaderElect {
		t.Errorf("explicit --leader-elect=false was not respected")
	}

	// Explicit --leader-elect=true works on sqlite.
	sqliteLE, err := parseFlags([]string{"--leader-elect=true"})
	if err != nil {
		t.Fatalf("parseFlags(sqlite --leader-elect=true) failed: %v", err)
	}
	if !sqliteLE.leaderElect {
		t.Errorf("explicit --leader-elect=true was not respected")
	}

	// Missing DSN on postgres fails.
	t.Setenv("FABER_POSTGRES_DSN", "")
	if _, err := parseFlags([]string{"--store-driver=postgres"}); err == nil {
		t.Fatalf("expected error when --store-driver=postgres without DSN")
	}

	// Unsupported driver fails.
	if _, err := parseFlags([]string{"--store-driver=cockroach"}); err == nil {
		t.Fatalf("expected error for unsupported store driver")
	}
}

func TestLeaderElectionRunnablePlacement(t *testing.T) {
	// UI/API/SSE server MUST run on all replicas (NeedLeaderElection() == false).
	var apiRunnable manager.LeaderElectionRunnable = (*ui.Server)(nil)
	if apiRunnable.NeedLeaderElection() {
		t.Fatalf("ui.Server.NeedLeaderElection() = true, want false")
	}

	// Leader-only background runnables MUST require leader election.
	leaderOnly := []struct {
		name string
		r    any
	}{
		{name: "CronScheduler", r: (*trigger.CronScheduler)(nil)},
		{name: "K8sWatchManager", r: (*trigger.K8sWatchManager)(nil)},
		{name: "PRFeedbackSyncer", r: (*forge.PRFeedbackSyncer)(nil)},
		{name: "ApprovalExpirySweeper", r: (*controller.ApprovalExpirySweeper)(nil)},
		{name: "StoreRetentionRunner", r: (*controller.StoreRetentionRunner)(nil)},
	}
	for _, tc := range leaderOnly {
		if ler, ok := tc.r.(manager.LeaderElectionRunnable); ok && !ler.NeedLeaderElection() {
			t.Errorf("%s reports NeedLeaderElection() == false, want leader-only", tc.name)
		}
	}
}

func TestSchemeRegistersFaberCRDs(t *testing.T) {
	for _, kind := range []string{"Connector", "Repository", "Playbook", "Automation", "AutomationRun", "TrustPolicy", "TargetCluster"} {
		gvk := faberv1beta1.GroupVersion.WithKind(kind)
		if !scheme.Recognizes(gvk) {
			t.Errorf("controller scheme missing %s", gvk)
		}
	}
}

func TestManagerOptionsDisablesSecretAndConfigMapCache(t *testing.T) {
	cfg, err := parseFlags(nil)
	if err != nil {
		t.Fatalf("parseFlags: %v", err)
	}
	opts := newManagerOptions(cfg)
	if opts.Client.Cache == nil {
		t.Fatal("expected Client.Cache options to be configured")
	}
	var hasSecret, hasConfigMap bool
	for _, obj := range opts.Client.Cache.DisableFor {
		switch obj.(type) {
		case *corev1.Secret:
			hasSecret = true
		case *corev1.ConfigMap:
			hasConfigMap = true
		}
	}
	if !hasSecret || !hasConfigMap {
		t.Fatalf("DisableFor missing required uncached types: secret=%v configMap=%v", hasSecret, hasConfigMap)
	}
}

func TestParseWatchNamespaceAndManagerCacheOptions(t *testing.T) {
	t.Setenv("FABER_WATCH_NAMESPACE", "")

	// Default empty leaves Cache.DefaultNamespaces empty (cluster-wide).
	defaultCfg, err := parseFlags(nil)
	if err != nil {
		t.Fatalf("parseFlags(nil): %v", err)
	}
	if len(defaultCfg.watchNamespaces) != 0 {
		t.Fatalf("default watchNamespaces = %v, want empty", defaultCfg.watchNamespaces)
	}
	defaultOpts := newManagerOptions(defaultCfg)
	if len(defaultOpts.Cache.DefaultNamespaces) != 0 {
		t.Fatalf("default Cache.DefaultNamespaces = %v, want empty", defaultOpts.Cache.DefaultNamespaces)
	}

	// Single namespace.
	singleCfg, err := parseFlags([]string{"--watch-namespace=team-a"})
	if err != nil {
		t.Fatalf("parseFlags(single): %v", err)
	}
	if len(singleCfg.watchNamespaces) != 1 || singleCfg.watchNamespaces[0] != "team-a" {
		t.Fatalf("single watchNamespaces = %v, want [team-a]", singleCfg.watchNamespaces)
	}

	// Comma-separated list trims whitespace, drops empties, and deduplicates preserving order.
	multiCfg, err := parseFlags([]string{"--watch-namespace", " team-a , , team-b, team-a , team-c "})
	if err != nil {
		t.Fatalf("parseFlags(multi): %v", err)
	}
	want := []string{"team-a", "team-b", "team-c"}
	if len(multiCfg.watchNamespaces) != len(want) {
		t.Fatalf("multi watchNamespaces = %v, want %v", multiCfg.watchNamespaces, want)
	}
	for i := range want {
		if multiCfg.watchNamespaces[i] != want[i] {
			t.Fatalf("multi watchNamespaces[%d] = %q, want %q", i, multiCfg.watchNamespaces[i], want[i])
		}
	}

	multiOpts := newManagerOptions(multiCfg)
	if len(multiOpts.Cache.DefaultNamespaces) != len(want) {
		t.Fatalf("Cache.DefaultNamespaces len = %d, want %d (%+v)", len(multiOpts.Cache.DefaultNamespaces), len(want), multiOpts.Cache.DefaultNamespaces)
	}
	for _, ns := range want {
		if _, ok := multiOpts.Cache.DefaultNamespaces[ns]; !ok {
			t.Fatalf("Cache.DefaultNamespaces missing %q: %+v", ns, multiOpts.Cache.DefaultNamespaces)
		}
	}

	// Whitespace/commas only behaves as cluster-wide.
	emptyCSVCfg, err := parseFlags([]string{"--watch-namespace= , , "})
	if err != nil {
		t.Fatalf("parseFlags(empty CSV): %v", err)
	}
	if len(emptyCSVCfg.watchNamespaces) != 0 {
		t.Fatalf("empty CSV watchNamespaces = %v, want empty", emptyCSVCfg.watchNamespaces)
	}

	// Environment variable fallback works when flag is omitted.
	t.Setenv("FABER_WATCH_NAMESPACE", "ns-one, ns-two")
	envCfg, err := parseFlags(nil)
	if err != nil {
		t.Fatalf("parseFlags(env): %v", err)
	}
	if len(envCfg.watchNamespaces) != 2 || envCfg.watchNamespaces[0] != "ns-one" || envCfg.watchNamespaces[1] != "ns-two" {
		t.Fatalf("env watchNamespaces = %v, want [ns-one ns-two]", envCfg.watchNamespaces)
	}
}

func TestParseFlagsUIAndWebhookToggles(t *testing.T) {
	t.Setenv("FABER_UI_ENABLED", "")
	t.Setenv("FABER_UI_READ_ONLY", "")
	t.Setenv("FABER_WEBHOOK_BIND_ADDRESS", "")

	// Defaults: uiEnabled=true, uiReadOnly=false, webhookBindAddr="".
	defCfg, err := parseFlags(nil)
	if err != nil {
		t.Fatalf("parseFlags(default): %v", err)
	}
	if !defCfg.uiEnabled || defCfg.uiReadOnly || defCfg.webhookBindAddr != "" {
		t.Fatalf("unexpected defaults: uiEnabled=%v uiReadOnly=%v webhookBindAddr=%q", defCfg.uiEnabled, defCfg.uiReadOnly, defCfg.webhookBindAddr)
	}

	// Explicit flags override defaults.
	flagCfg, err := parseFlags([]string{
		"--ui-enabled=false",
		"--ui-read-only=true",
		"--webhook-bind-address=:8082",
	})
	if err != nil {
		t.Fatalf("parseFlags(flags): %v", err)
	}
	if flagCfg.uiEnabled || !flagCfg.uiReadOnly || flagCfg.webhookBindAddr != ":8082" {
		t.Fatalf("unexpected flag values: uiEnabled=%v uiReadOnly=%v webhookBindAddr=%q", flagCfg.uiEnabled, flagCfg.uiReadOnly, flagCfg.webhookBindAddr)
	}

	// Env fallbacks apply when flags are omitted.
	t.Setenv("FABER_UI_ENABLED", "false")
	t.Setenv("FABER_UI_READ_ONLY", "true")
	t.Setenv("FABER_WEBHOOK_BIND_ADDRESS", " :8083 ")
	envCfg, err := parseFlags(nil)
	if err != nil {
		t.Fatalf("parseFlags(env): %v", err)
	}
	if envCfg.uiEnabled || !envCfg.uiReadOnly || envCfg.webhookBindAddr != ":8083" {
		t.Fatalf("unexpected env values: uiEnabled=%v uiReadOnly=%v webhookBindAddr=%q", envCfg.uiEnabled, envCfg.uiReadOnly, envCfg.webhookBindAddr)
	}
}

func TestParseFlagsLearningToggles(t *testing.T) {
	t.Setenv("FABER_LEARNING_ENABLED", "")

	defCfg, err := parseFlags(nil)
	if err != nil {
		t.Fatalf("parseFlags(default): %v", err)
	}
	if !defCfg.learningEnabled {
		t.Fatal("expected learningEnabled default true")
	}
	if defCfg.learningInterval != learning.DefaultSweepInterval {
		t.Fatalf("learningInterval = %s, want %s", defCfg.learningInterval, learning.DefaultSweepInterval)
	}

	flagCfg, err := parseFlags([]string{"--learning=false", "--learning-interval=30m"})
	if err != nil {
		t.Fatalf("parseFlags(flags): %v", err)
	}
	if flagCfg.learningEnabled || flagCfg.learningInterval != 30*time.Minute {
		t.Fatalf("unexpected learning flags: enabled=%v interval=%s", flagCfg.learningEnabled, flagCfg.learningInterval)
	}

	t.Setenv("FABER_LEARNING_ENABLED", "false")
	envCfg, err := parseFlags(nil)
	if err != nil {
		t.Fatalf("parseFlags(env): %v", err)
	}
	if envCfg.learningEnabled {
		t.Fatal("expected FABER_LEARNING_ENABLED=false to disable learning")
	}

	if _, err := parseFlags([]string{"--learning-interval=-5m"}); err == nil {
		t.Fatal("expected negative --learning-interval to fail")
	}
}

func TestParseFlagsTrustedProxyAndFleet(t *testing.T) {
	t.Setenv("FABER_TRUSTED_PROXY_USER_HEADER", "")
	t.Setenv("FABER_TRUSTED_PROXY_GROUPS_HEADER", "")
	t.Setenv("FABER_FLEET_ROLE", "")
	t.Setenv("FABER_FLEET_HUB_URL", "")
	t.Setenv("FABER_FLEET_CLUSTER_ID", "")
	t.Setenv("FABER_FLEET_DISPLAY_NAME", "")
	t.Setenv("FABER_FLEET_REGION", "")
	t.Setenv("FABER_FLEET_TOKEN", "")

	// Default standalone role requires no fleet token.
	defCfg, err := parseFlags(nil)
	if err != nil {
		t.Fatalf("parseFlags(default): %v", err)
	}
	if defCfg.fleetRole != "standalone" || defCfg.trustedProxyUserHeader != "" {
		t.Fatalf("unexpected defaults: role=%q tpUser=%q", defCfg.fleetRole, defCfg.trustedProxyUserHeader)
	}

	// Trusted proxy headers parse cleanly.
	tpCfg, err := parseFlags([]string{
		"--trusted-proxy-user-header=X-Auth-Request-Email",
		"--trusted-proxy-groups-header=X-Auth-Request-Groups",
	})
	if err != nil {
		t.Fatalf("parseFlags(trusted-proxy): %v", err)
	}
	if tpCfg.trustedProxyUserHeader != "X-Auth-Request-Email" || tpCfg.trustedProxyGroupsHeader != "X-Auth-Request-Groups" {
		t.Fatalf("unexpected trusted proxy config: %+v", tpCfg)
	}

	// Unknown fleet role fails fast.
	if _, err := parseFlags([]string{"--fleet-role=invalid"}); err == nil {
		t.Fatal("expected invalid --fleet-role to fail")
	}

	// Hub role without FABER_FLEET_TOKEN fails fast.
	if _, err := parseFlags([]string{"--fleet-role=hub"}); err == nil {
		t.Fatal("expected hub role without FABER_FLEET_TOKEN to fail")
	}

	// Hub role parses both shared and clusterId=token entries.
	t.Setenv("FABER_FLEET_TOKEN", "shared-tok-1, eu-prod=tok-eu, us-prod=tok-us")
	hubCfg, err := parseFlags([]string{"--fleet-role=hub"})
	if err != nil {
		t.Fatalf("parseFlags(hub): %v", err)
	}
	if len(hubCfg.fleetSharedTokens) != 1 || hubCfg.fleetSharedTokens[0] != "shared-tok-1" {
		t.Fatalf("unexpected shared tokens: %+v", hubCfg.fleetSharedTokens)
	}
	if hubCfg.fleetClusterTokens["eu-prod"] != "tok-eu" || hubCfg.fleetClusterTokens["us-prod"] != "tok-us" {
		t.Fatalf("unexpected per-cluster tokens: %+v", hubCfg.fleetClusterTokens)
	}

	// Spoke role validates hub URL, cluster ID, and token.
	t.Setenv("FABER_FLEET_TOKEN", "")
	if _, err := parseFlags([]string{"--fleet-role=spoke", "--fleet-hub-url=https://hub.example.com", "--fleet-cluster-id=eu-prod"}); err == nil {
		t.Fatal("expected spoke without token to fail")
	}
	t.Setenv("FABER_FLEET_TOKEN", "spoke-bearer-token")
	if _, err := parseFlags([]string{"--fleet-role=spoke", "--fleet-cluster-id=eu-prod"}); err == nil {
		t.Fatal("expected spoke without hub URL to fail")
	}
	if _, err := parseFlags([]string{"--fleet-role=spoke", "--fleet-hub-url=https://hub.example.com"}); err == nil {
		t.Fatal("expected spoke without cluster ID to fail")
	}
	spokeCfg, err := parseFlags([]string{
		"--fleet-role=spoke",
		"--fleet-hub-url=https://hub.example.com/",
		"--fleet-cluster-id=eu-prod",
		"--fleet-display-name=EU Production",
		"--fleet-region=eu-central-1",
		"--fleet-sync-interval=45s",
	})
	if err != nil {
		t.Fatalf("parseFlags(spoke): %v", err)
	}
	if spokeCfg.fleetHubURL != "https://hub.example.com" || spokeCfg.fleetClusterID != "eu-prod" ||
		spokeCfg.fleetDisplayName != "EU Production" || spokeCfg.fleetRegion != "eu-central-1" ||
		spokeCfg.fleetSyncInterval != 45*time.Second || spokeCfg.fleetSpokeToken != "spoke-bearer-token" {
		t.Fatalf("unexpected spoke config: %+v", spokeCfg)
	}
}

func TestParseFlagsCatalogSourcesAndManager(t *testing.T) {
	t.Setenv("FABER_CATALOG_SOURCES", "")
	t.Setenv("FABER_CATALOG_REFRESH_INTERVAL", "")
	t.Setenv("FABER_CATALOG_TOKEN", "")

	// Default configuration uses 15m refresh and zero external sources.
	defCfg, err := parseFlags(nil)
	if err != nil {
		t.Fatalf("parseFlags(default): %v", err)
	}
	if defCfg.catalogRefreshInterval != 15*time.Minute {
		t.Fatalf("default catalogRefreshInterval = %s, want 15m", defCfg.catalogRefreshInterval)
	}
	if len(defCfg.catalogSources) != 0 {
		t.Fatalf("expected 0 default catalog sources, got %v", defCfg.catalogSources)
	}
	if defCfg.catalogToken != "" {
		t.Fatalf("expected empty default catalogToken, got %q", defCfg.catalogToken)
	}

	// Invalid catalog source schemes fail fast.
	for _, bad := range []string{
		"http://insecure.example.com/catalog",
		"https://not-oci.example.com/catalog",
		"ftp://files.example.com/catalog",
		"oci://invalid-no-repo",
		"dir://",
	} {
		if _, err := parseFlags([]string{"--catalog-source=" + bad}); err == nil {
			t.Fatalf("expected invalid --catalog-source=%q to fail fast", bad)
		}
	}

	// Negative refresh interval fails fast.
	if _, err := parseFlags([]string{"--catalog-refresh-interval=-1m"}); err == nil {
		t.Fatal("expected negative --catalog-refresh-interval to fail fast")
	}

	// Repeatable --catalog-source flags + custom refresh interval + FABER_CATALOG_TOKEN.
	localDir := t.TempDir()
	if err := catalog.InitCatalogRepo(localDir, "acme-test"); err != nil {
		t.Fatalf("InitCatalogRepo: %v", err)
	}
	t.Setenv("FABER_CATALOG_TOKEN", "catalog-secret-token")
	cfg, err := parseFlags([]string{
		"--catalog-source=oci://ghcr.io/faberops/catalog:v1.7.0",
		"--catalog-source=dir://" + localDir,
		"--catalog-refresh-interval=5m",
	})
	if err != nil {
		t.Fatalf("parseFlags(catalog): %v", err)
	}
	if len(cfg.catalogSources) != 2 {
		t.Fatalf("expected 2 catalog sources, got %v", cfg.catalogSources)
	}
	if cfg.catalogSources[0] != "oci://ghcr.io/faberops/catalog:v1.7.0" || cfg.catalogSources[1] != "dir://"+localDir {
		t.Fatalf("unexpected catalog sources: %v", cfg.catalogSources)
	}
	if cfg.catalogRefreshInterval != 5*time.Minute {
		t.Fatalf("catalogRefreshInterval = %s, want 5m", cfg.catalogRefreshInterval)
	}
	if cfg.catalogToken != "catalog-secret-token" {
		t.Fatalf("catalogToken = %q, want catalog-secret-token", cfg.catalogToken)
	}

	// Verify registry auth helper supports both Bearer tokens and user:password pairs.
	if got := parseCatalogRegistryAuth("bearer-tok-123"); got.BearerToken != "bearer-tok-123" || got.Username != "" {
		t.Fatalf("unexpected bearer auth: %+v", got)
	}
	if got := parseCatalogRegistryAuth("ci-bot:ghp_secret"); got.Username != "ci-bot" || got.Password != "ghp_secret" || got.BearerToken != "" {
		t.Fatalf("unexpected basic auth: %+v", got)
	}

	// Verify buildCatalogManager loads embedded + local directory source with metrics.
	localCfg, err := parseFlags([]string{"--catalog-source=dir://" + localDir, "--catalog-refresh-interval=10m"})
	if err != nil {
		t.Fatalf("parseFlags(local dir): %v", err)
	}
	mgr, err := buildCatalogManager(localCfg, observability.NewMetrics())
	if err != nil {
		t.Fatalf("buildCatalogManager: %v", err)
	}
	entries, err := mgr.List(context.Background())
	if err != nil {
		t.Fatalf("mgr.List: %v", err)
	}
	foundSample := false
	foundEmbedded := false
	for _, e := range entries {
		if e.ID == "playbooks/sample-health-watch" {
			foundSample = true
		}
		if e.Source == catalog.EmbeddedSourceName {
			foundEmbedded = true
		}
	}
	if !foundSample || !foundEmbedded {
		t.Fatalf("expected both embedded and local catalog packs, foundEmbedded=%v foundSample=%v count=%d", foundEmbedded, foundSample, len(entries))
	}
	sources := mgr.Sources()
	if len(sources) != 2 || !strings.HasPrefix(sources[1].URL, "dir://") {
		t.Fatalf("unexpected catalog sources status: %+v", sources)
	}
}

func TestParseFlagsMemoryEnabled(t *testing.T) {
	t.Setenv("FABER_MEMORY_ENABLED", "")

	defCfg, err := parseFlags(nil)
	if err != nil {
		t.Fatalf("parseFlags(default): %v", err)
	}
	if !defCfg.memoryEnabled {
		t.Fatal("expected --memory-enabled default to be true")
	}

	offCfg, err := parseFlags([]string{"--memory-enabled=false"})
	if err != nil {
		t.Fatalf("parseFlags(--memory-enabled=false): %v", err)
	}
	if offCfg.memoryEnabled {
		t.Fatal("expected --memory-enabled=false to disable operational memory")
	}
}
