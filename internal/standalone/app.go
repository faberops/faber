package standalone

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/catalog"
	"github.com/faberops/faber/internal/observability"
	gitopscontext "github.com/faberops/faber/internal/operator/context"
	"github.com/faberops/faber/internal/operator/controller"
	"github.com/faberops/faber/internal/operator/forge"
	"github.com/faberops/faber/internal/operator/learning"
	"github.com/faberops/faber/internal/operator/multicluster"
	"github.com/faberops/faber/internal/operator/notify"
	"github.com/faberops/faber/internal/operator/ownership"
	"github.com/faberops/faber/internal/operator/policy"
	"github.com/faberops/faber/internal/operator/trigger"
	"github.com/faberops/faber/internal/store"
	"github.com/faberops/faber/internal/ui"
)

const (
	defaultLearningInterval  = 15 * time.Minute
	defaultRetentionInterval = 24 * time.Hour
)

// AppOptions customizes standalone App construction for production and testing.
type AppOptions struct {
	Version                     string
	Logger                      *slog.Logger
	Now                         func() time.Time
	LoadOptions                 LoadOptions
	Workers                     int
	AllowPrivateToolsForTesting bool
	ApprovalSweepInterval       time.Duration
}

// App is a self-contained standalone Faber runtime backed by an in-memory
// controller-runtime client, SQLite or Postgres store, real Faber reconcilers,
// trigger schedulers, and the full /api/v1 HTTP/SSE API server.
type App struct {
	bundle   *LoadedBundle
	loadOpts LoadOptions
	scheme   *runtime.Scheme
	logger   *slog.Logger
	now      func() time.Time

	store       store.Store
	auditLogger *observability.AuditLogger
	metrics     *observability.Metrics
	client      *DispatchingClient
	dispatcher  *RunDispatcher

	connRec *controller.ConnectorReconciler
	repoRec *controller.RepositoryReconciler
	pbRec   *controller.PlaybookReconciler
	tpRec   *controller.TrustPolicyReconciler
	autoRec *controller.AutomationReconciler
	runRec  *controller.AutomationRunReconciler

	cronSched       *trigger.CronScheduler
	webhookHandler  *trigger.WebhookHandler
	correlator      *trigger.CorrelatedDispatcher
	logQueryMgr     *trigger.LogQueryManager
	metricQueryMgr  *trigger.MetricQueryManager
	httpPollMgr     *trigger.HTTPPollManager
	depScanPoller   *trigger.DependencyScanPoller
	learningSweeper *learning.Sweeper
	approvalSweeper *controller.ApprovalExpirySweeper
	retentionRunner *controller.StoreRetentionRunner

	apiServer     *ui.Server
	webhookServer *ui.WebhookServer

	syncMu    sync.Mutex
	closeOnce sync.Once
}

// NewScheme creates a runtime.Scheme registered with core Kubernetes and Faber v1beta1 types.
func NewScheme() *runtime.Scheme {
	sc := runtime.NewScheme()
	utilruntime.Must(clientgoscheme.AddToScheme(sc))
	utilruntime.Must(faberv1beta1.AddToScheme(sc))
	return sc
}

// NewApp constructs and initializes a standalone Faber App from a validated LoadedBundle.
func NewApp(ctx context.Context, bundle *LoadedBundle, opts AppOptions) (app *App, err error) {
	if bundle == nil {
		return nil, errors.New("standalone: loaded bundle is required")
	}

	logger := opts.Logger
	if logger == nil {
		level, lErr := observability.ParseLogLevel(bundle.Config.Server.LogLevel)
		if lErr != nil {
			return nil, fmt.Errorf("standalone: parse log level: %w", lErr)
		}
		logger = observability.NewLogger(os.Stdout, level)
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	version := strings.TrimSpace(opts.Version)
	if version == "" {
		version = "dev"
	}

	if bundle.Config.Store.Driver == store.DriverSQLite {
		sqlitePath := bundle.Config.Store.SQLitePath
		if sqlitePath != ":memory:" && !strings.HasPrefix(sqlitePath, "file:") {
			if mkErr := os.MkdirAll(filepath.Dir(sqlitePath), 0o750); mkErr != nil {
				return nil, fmt.Errorf("standalone: create sqlite directory for %q: %w", sqlitePath, mkErr)
			}
		}
	}

	st, err := store.Open(ctx, store.Config{
		Driver:      bundle.Config.Store.Driver,
		SQLitePath:  bundle.Config.Store.SQLitePath,
		PostgresDSN: bundle.PostgresDSN,
		Logger:      logger,
	})
	if err != nil {
		return nil, fmt.Errorf("standalone: open %s store: %w", bundle.Config.Store.Driver, err)
	}
	defer func() {
		if err != nil {
			if closeErr := st.Close(); closeErr != nil {
				logger.Warn("close store on init error failed", slog.Any("error", closeErr))
			}
		}
	}()

	auditLogger, err := observability.NewAuditLogger(observability.AuditLoggerConfig{
		Path:   bundle.Config.Server.AuditLog,
		Logger: logger,
	})
	if err != nil {
		return nil, fmt.Errorf("standalone: init audit logger: %w", err)
	}
	defer func() {
		if err != nil {
			if closeErr := auditLogger.Close(); closeErr != nil {
				logger.Warn("close audit logger on init error failed", slog.Any("error", closeErr))
			}
		}
	}()

	metricsReg := prometheus.NewRegistry()
	metrics, err := observability.NewMetricsFor(metricsReg)
	if err != nil {
		return nil, fmt.Errorf("standalone: init metrics: %w", err)
	}

	extK8s, err := buildExternalK8sClients(bundle.KubeconfigPath)
	if err != nil {
		return nil, err
	}

	sc := NewScheme()
	baseClient := fake.NewClientBuilder().
		WithScheme(sc).
		WithStatusSubresource(
			&faberv1beta1.Connector{},
			&faberv1beta1.Repository{},
			&faberv1beta1.Playbook{},
			&faberv1beta1.Automation{},
			&faberv1beta1.AutomationRun{},
			&faberv1beta1.TrustPolicy{},
			&faberv1beta1.TargetCluster{},
		).
		Build()
	dispatchClient := NewDispatchingClient(baseClient, nil)

	celEval, err := trigger.NewCELEvaluator()
	if err != nil {
		return nil, fmt.Errorf("standalone: init cel evaluator: %w", err)
	}
	cronSched, err := trigger.NewCronScheduler(trigger.CronSchedulerConfig{
		K8sClient: dispatchClient,
		Audit:     auditLogger,
		CEL:       celEval,
		Logger:    logger,
		Now:       nowFn,
	})
	if err != nil {
		return nil, fmt.Errorf("standalone: init cron scheduler: %w", err)
	}
	queueGate := trigger.NewPolicyQueueGate(dispatchClient, nil)
	correlator, err := trigger.NewCorrelatedDispatcher(trigger.CorrelatedDispatcherConfig{
		K8sClient: dispatchClient,
		APIReader: dispatchClient,
		QueueGate: queueGate,
		Store:     st,
		Metrics:   metrics,
		Audit:     auditLogger,
		CEL:       celEval,
		Logger:    logger,
	})
	if err != nil {
		return nil, fmt.Errorf("standalone: init incident correlator: %w", err)
	}
	webhookHandler, err := trigger.NewWebhookHandler(trigger.WebhookHandlerConfig{
		K8sClient:  dispatchClient,
		APIReader:  dispatchClient,
		QueueGate:  queueGate,
		Store:      st,
		Metrics:    metrics,
		Audit:      auditLogger,
		CEL:        celEval,
		Correlator: correlator,
		Logger:     logger,
	})
	if err != nil {
		return nil, fmt.Errorf("standalone: init webhook handler: %w", err)
	}
	logQueryMgr, err := trigger.NewLogQueryManager(trigger.LogQueryManagerConfig{
		K8sClient:  dispatchClient,
		APIReader:  dispatchClient,
		QueueGate:  queueGate,
		Store:      st,
		Metrics:    metrics,
		Audit:      auditLogger,
		CEL:        celEval,
		Correlator: correlator,
		Logger:     logger,
	})
	if err != nil {
		return nil, fmt.Errorf("standalone: init log query manager: %w", err)
	}
	metricQueryMgr, err := trigger.NewMetricQueryManager(trigger.MetricQueryManagerConfig{
		K8sClient:  dispatchClient,
		APIReader:  dispatchClient,
		QueueGate:  queueGate,
		Store:      st,
		Metrics:    metrics,
		Audit:      auditLogger,
		CEL:        celEval,
		Correlator: correlator,
		Logger:     logger,
	})
	if err != nil {
		return nil, fmt.Errorf("standalone: init metric query manager: %w", err)
	}
	httpPollMgr, err := trigger.NewHTTPPollManager(trigger.HTTPPollManagerConfig{
		K8sClient:  dispatchClient,
		APIReader:  dispatchClient,
		QueueGate:  queueGate,
		Store:      st,
		Metrics:    metrics,
		Audit:      auditLogger,
		CEL:        celEval,
		Correlator: correlator,
		Logger:     logger,
	})
	if err != nil {
		return nil, fmt.Errorf("standalone: init http poll manager: %w", err)
	}
	depScanPoller, err := trigger.NewDependencyScanPoller(trigger.DependencyScanPollerConfig{
		K8sClient:  dispatchClient,
		APIReader:  dispatchClient,
		QueueGate:  queueGate,
		Store:      st,
		Metrics:    metrics,
		Audit:      auditLogger,
		CEL:        celEval,
		Correlator: correlator,
		Logger:     logger,
	})
	if err != nil {
		return nil, fmt.Errorf("standalone: init dependency scan poller: %w", err)
	}

	defaultAttribution := &forge.Attribution{Enabled: true}
	watchNamespaces := []string{bundle.Config.Namespace}

	learningSvc, err := learning.NewService(learning.ServiceConfig{
		Store:           st,
		K8sReader:       dispatchClient,
		Metrics:         metrics,
		Attribution:     defaultAttribution,
		LearningEnabled: bundle.LearningEnabled,
		Logger:          logger,
	})
	if err != nil {
		return nil, fmt.Errorf("standalone: init learning service: %w", err)
	}
	learningSweeper, err := learning.NewSweeper(learning.SweeperConfig{
		Service:         learningSvc,
		K8sReader:       dispatchClient,
		WatchNamespaces: watchNamespaces,
		Interval:        defaultLearningInterval,
		Enabled:         bundle.LearningEnabled,
		Audit:           auditLogger,
		Logger:          logger,
	})
	if err != nil {
		return nil, fmt.Errorf("standalone: init learning sweeper: %w", err)
	}

	clusterPool, err := multicluster.NewPool(multicluster.PoolConfig{
		Reader: dispatchClient,
		Logger: logger,
	})
	if err != nil {
		return nil, fmt.Errorf("standalone: init cluster pool: %w", err)
	}

	catalogMgr, err := buildCatalogManager(bundle, metrics, nowFn)
	if err != nil {
		return nil, fmt.Errorf("standalone: init catalog manager: %w", err)
	}

	notifierRouter, err := notify.NewRouter(notify.RouterConfig{
		K8sReader: dispatchClient,
		PublicURL: bundle.Config.Server.PublicURL,
		Metrics:   metrics,
		Logger:    logger,
	})
	if err != nil {
		return nil, fmt.Errorf("standalone: init notification router: %w", err)
	}

	ownershipResolver := ownership.NewResolver(ownership.ResolverConfig{
		K8sReader:     dispatchClient,
		DynamicClient: extK8s.DynamicClient,
		Clientset:     extK8s.Clientset,
		Logger:        logger,
	})

	cancelRegistry := controller.NewCancelRegistry()

	prSink := &controller.ForgePRSink{
		K8sReader:   dispatchClient,
		Metrics:     metrics,
		Attribution: defaultAttribution,
	}

	connRec := &controller.ConnectorReconciler{
		Client: dispatchClient,
		Scheme: sc,
		Logger: logger,
		Now:    nowFn,
	}
	repoRec := &controller.RepositoryReconciler{
		Client: dispatchClient,
		Scheme: sc,
		Logger: logger,
		Now:    nowFn,
	}
	pbRec := &controller.PlaybookReconciler{
		Client:     dispatchClient,
		Scheme:     sc,
		RESTMapper: extK8s.RESTMapper,
		CEL:        celEval,
		Logger:     logger,
	}
	tpRec := &controller.TrustPolicyReconciler{
		Client: dispatchClient,
		Scheme: sc,
		Logger: logger,
		Now:    nowFn,
	}
	autoRec := &controller.AutomationReconciler{
		Client:          dispatchClient,
		Scheme:          sc,
		RESTMapper:      extK8s.RESTMapper,
		CEL:             celEval,
		Cron:            cronSched,
		Webhook:         webhookHandler,
		LogQuery:        logQueryMgr,
		MetricQuery:     metricQueryMgr,
		HTTPPoll:        httpPollMgr,
		DependencyScan:  depScanPoller,
		RBACChecker:     controller.NewClientsetRBACChecker(extK8s.Clientset),
		Store:           st,
		WatchNamespaces: watchNamespaces,
		Logger:          logger,
		Now:             nowFn,
	}

	runRec := &controller.AutomationRunReconciler{
		Client:                      dispatchClient,
		APIReader:                   dispatchClient,
		Scheme:                      sc,
		RESTMapper:                  extK8s.RESTMapper,
		DynamicClient:               extK8s.DynamicClient,
		Clientset:                   extK8s.Clientset,
		RESTConfig:                  extK8s.RESTConfig,
		OwnershipResolver:           ownershipResolver,
		ClusterPool:                 clusterPool,
		Store:                       st,
		Metrics:                     metrics,
		Audit:                       auditLogger,
		CEL:                         celEval,
		CancelRegistry:              cancelRegistry,
		WatchNamespaces:             watchNamespaces,
		AllowPrivateToolsForTesting: opts.AllowPrivateToolsForTesting,
		LearningEnabled:             bundle.LearningEnabled,
		MemoryEnabled:               bundle.MemoryEnabled,
		Attribution:                 defaultAttribution,
		DiffEvaluator:               policy.NewEvaluator(metrics),
		Notifier:                    notifierRouter,
		Assembler: &gitopscontext.Assembler{
			K8sReader:       dispatchClient,
			Store:           st,
			LearningEnabled: bundle.LearningEnabled,
			MemoryEnabled:   bundle.MemoryEnabled,
			RulesFetcher:    gitopscontext.NewForgeRulesFetcher(dispatchClient, nil, metrics),
			Logger:          logger,
		},
		RouteExecutor: &controller.RouteExecutor{
			K8sClient: dispatchClient,
			CEL:       celEval,
			Store:     st,
			Metrics:   metrics,
			Audit:     auditLogger,
			Notifier:  controller.NewNotifyAdapter(notifierRouter),
			PRSink:    prSink,
			Logger:    logger,
		},
		Logger: logger,
		Now:    nowFn,
	}

	sweepInterval := opts.ApprovalSweepInterval
	if sweepInterval <= 0 {
		sweepInterval = controller.DefaultApprovalSweepInterval
	}
	approvalSweeper, err := controller.NewApprovalExpirySweeper(controller.ApprovalExpirySweeperConfig{
		Store:      st,
		K8sClient:  dispatchClient,
		Reconciler: runRec,
		Metrics:    metrics,
		Audit:      auditLogger,
		Interval:   sweepInterval,
		Logger:     logger,
		Now:        nowFn,
	})
	if err != nil {
		return nil, fmt.Errorf("standalone: init approval expiry sweeper: %w", err)
	}

	var retentionRunner *controller.StoreRetentionRunner
	if bundle.RetentionDays > 0 {
		retentionRunner, err = controller.NewStoreRetentionRunner(controller.StoreRetentionRunnerConfig{
			Store:         st,
			Metrics:       metrics,
			RetentionDays: bundle.RetentionDays,
			Interval:      defaultRetentionInterval,
			Logger:        logger,
		})
		if err != nil {
			return nil, fmt.Errorf("standalone: init store retention runner: %w", err)
		}
	}

	webhookDedicated := bundle.Config.Server.WebhookAddr != ""
	var adminWebhookHandler http.Handler
	var dedicatedWebhookSrv *ui.WebhookServer
	if webhookDedicated {
		dedicatedWebhookSrv, err = ui.NewWebhookServer(ui.WebhookServerConfig{
			BindAddress:    bundle.Config.Server.WebhookAddr,
			WebhookHandler: webhookHandler,
			Logger:         logger,
		})
		if err != nil {
			return nil, fmt.Errorf("standalone: create dedicated webhook server: %w", err)
		}
	} else {
		adminWebhookHandler = webhookHandler
	}

	apiSrv, err := ui.NewServer(ui.ServerConfig{
		BindAddress: bundle.Config.Server.APIAddr,
		Version:     version,
		PublicURL:   bundle.Config.Server.PublicURL,
		Store:       st,
		K8sReader:   dispatchClient,
		K8sClient:   dispatchClient,
		Canceller:   cancelRegistry,
		CEL:         celEval,
		Metrics:     metrics,
		Audit:       auditLogger,
		Auth: ui.AuthConfig{
			Mode:                     ui.AuthMode(bundle.Config.Server.Auth.Mode),
			OIDCIssuerURL:            bundle.Config.Server.Auth.OIDCIssuerURL,
			OIDCAudience:             bundle.Config.Server.Auth.OIDCAudience,
			OIDCJWKSURL:              bundle.Config.Server.Auth.OIDCJWKSURL,
			OIDCUsernameClaim:        bundle.Config.Server.Auth.OIDCUsernameClaim,
			OIDCAllowedGroups:        bundle.Config.Server.Auth.OIDCAllowedGroups,
			OIDCMutationGroups:       bundle.Config.Server.Auth.OIDCMutationGroups,
			TrustedProxyUserHeader:   bundle.Config.Server.Auth.TrustedProxyUserHeader,
			TrustedProxyGroupsHeader: bundle.Config.Server.Auth.TrustedProxyGroupsHeader,
			Logger:                   logger,
			Now:                      nowFn,
		},
		WatchNamespaces:  watchNamespaces,
		WebhookHandler:   adminWebhookHandler,
		WebhookDedicated: webhookDedicated,
		UIDisabled:       !bundle.UIEnabled,
		UIReadOnly:       bundle.Config.Server.UIReadOnly,
		LearningEnabled:  bundle.LearningEnabled,
		LearningProposer: learningSvc,
		UpgradeTriggerer: depScanPoller,
		MemoryEnabled:    bundle.MemoryEnabled,
		CatalogManager:   catalogMgr,
		CatalogSources:   bundle.Config.Catalog.Sources,
		Now:              nowFn,
		Logger:           logger,
	})
	if err != nil {
		return nil, fmt.Errorf("standalone: create API server: %w", err)
	}

	app = &App{
		bundle:          bundle,
		loadOpts:        opts.LoadOptions,
		scheme:          sc,
		logger:          logger,
		now:             nowFn,
		store:           st,
		auditLogger:     auditLogger,
		metrics:         metrics,
		client:          dispatchClient,
		connRec:         connRec,
		repoRec:         repoRec,
		pbRec:           pbRec,
		tpRec:           tpRec,
		autoRec:         autoRec,
		runRec:          runRec,
		cronSched:       cronSched,
		webhookHandler:  webhookHandler,
		correlator:      correlator,
		logQueryMgr:     logQueryMgr,
		metricQueryMgr:  metricQueryMgr,
		httpPollMgr:     httpPollMgr,
		depScanPoller:   depScanPoller,
		learningSweeper: learningSweeper,
		approvalSweeper: approvalSweeper,
		retentionRunner: retentionRunner,
		apiServer:       apiSrv,
		webhookServer:   dedicatedWebhookSrv,
	}

	app.dispatcher = NewRunDispatcher(runRec, opts.Workers, app.refreshAutomationAfterRun, logger)
	dispatchClient.SetOnRunChange(app.dispatcher.Enqueue)

	if err = app.applyBundle(ctx, bundle, nil); err != nil {
		return nil, fmt.Errorf("standalone: apply initial bundle: %w", err)
	}

	return app, nil
}

// Handler returns the HTTP API handler (suitable for httptest.NewServer in tests).
func (a *App) Handler() http.Handler {
	return a.apiServer.Handler()
}

// WebhookHandler returns the webhook ingest handler (either dedicated or embedded).
func (a *App) WebhookHandler() http.Handler {
	if a.webhookServer != nil {
		return a.webhookServer.Handler()
	}
	return a.webhookHandler
}

// Store returns the underlying persistent store.
func (a *App) Store() store.Store {
	return a.store
}

// Client returns the in-memory dispatching controller-runtime client.
func (a *App) Client() client.Client {
	return a.client
}

// StartBackground runs the AutomationRun dispatcher, cron scheduler, webhook/poll
// trigger managers, and background sweepers without binding TCP sockets.
func (a *App) StartBackground(ctx context.Context) error {
	runnables := a.backgroundRunnables()
	return runAll(ctx, runnables, a.logger)
}

// Start runs all background runnables plus the HTTP API server and optional
// dedicated webhook server until ctx is cancelled.
func (a *App) Start(ctx context.Context) error {
	runnables := a.backgroundRunnables()
	runnables = append(runnables, namedRunnable{name: "api-server", r: a.apiServer})
	if a.webhookServer != nil {
		runnables = append(runnables, namedRunnable{name: "webhook-server", r: a.webhookServer})
	}
	return runAll(ctx, runnables, a.logger)
}

// Close releases store and audit logger resources.
func (a *App) Close() error {
	var closeErr error
	a.closeOnce.Do(func() {
		if a.auditLogger != nil {
			if err := a.auditLogger.Close(); err != nil {
				closeErr = errors.Join(closeErr, err)
			}
		}
		if a.store != nil {
			if err := a.store.Close(); err != nil {
				closeErr = errors.Join(closeErr, err)
			}
		}
	})
	return closeErr
}

// Reload re-reads configPath (and its faber.d includes), validates the new
// configuration, and atomically updates in-memory objects and trigger schedules.
// If loading or validation fails, the existing configuration remains active.
func (a *App) Reload(ctx context.Context, configPath string) error {
	next, err := LoadConfig(configPath, a.loadOpts)
	if err != nil {
		return fmt.Errorf("standalone: reload config: %w", err)
	}
	a.syncMu.Lock()
	prev := a.bundle
	if err := a.applyBundle(ctx, next, prev); err != nil {
		a.syncMu.Unlock()
		return fmt.Errorf("standalone: apply reloaded bundle: %w", err)
	}
	a.bundle = next
	a.syncMu.Unlock()

	a.logger.Info("reloaded standalone configuration",
		slog.String("config", next.ConfigPath),
		slog.Int("connectors", len(next.Connectors)),
		slog.Int("repositories", len(next.Repositories)),
		slog.Int("playbooks", len(next.Playbooks)),
		slog.Int("automations", len(next.Automations)),
	)
	return nil
}

func (a *App) refreshAutomationAfterRun(ctx context.Context, runKey types.NamespacedName) {
	var run faberv1beta1.AutomationRun
	if err := a.client.Get(ctx, runKey, &run); err != nil {
		return
	}
	if strings.TrimSpace(run.Spec.AutomationRef.Name) == "" {
		return
	}
	autoKey := types.NamespacedName{Namespace: run.Namespace, Name: run.Spec.AutomationRef.Name}
	if _, err := a.autoRec.Reconcile(ctx, ctrl.Request{NamespacedName: autoKey}); err != nil {
		a.logger.Debug("refresh automation status after run failed",
			slog.String("automation", autoKey.String()),
			slog.Any("error", err),
		)
	}
}

func (a *App) applyBundle(ctx context.Context, next, prev *LoadedBundle) error {
	if err := syncTypedObjects(ctx, a.client, next.Secrets, prevSecrets(prev)); err != nil {
		return fmt.Errorf("sync secrets: %w", err)
	}
	if err := syncTypedObjects(ctx, a.client, next.ConfigMaps, prevConfigMaps(prev)); err != nil {
		return fmt.Errorf("sync configmaps: %w", err)
	}
	if err := syncTypedObjects(ctx, a.client, next.Connectors, prevConnectors(prev)); err != nil {
		return fmt.Errorf("sync connectors: %w", err)
	}
	if err := syncTypedObjects(ctx, a.client, next.Repositories, prevRepositories(prev)); err != nil {
		return fmt.Errorf("sync repositories: %w", err)
	}
	if err := syncTypedObjects(ctx, a.client, next.Playbooks, prevPlaybooks(prev)); err != nil {
		return fmt.Errorf("sync playbooks: %w", err)
	}
	if err := syncTypedObjects(ctx, a.client, next.TrustPolicies, prevTrustPolicies(prev)); err != nil {
		return fmt.Errorf("sync trust policies: %w", err)
	}
	deletedAutos, err := syncTypedObjectsWithDeleted(ctx, a.client, next.Automations, prevAutomations(prev))
	if err != nil {
		return fmt.Errorf("sync automations: %w", err)
	}

	// Clean up triggers for deleted Automations.
	for _, key := range deletedAutos {
		if _, rErr := a.autoRec.Reconcile(ctx, ctrl.Request{NamespacedName: key}); rErr != nil {
			a.logger.Warn("cleanup deleted automation failed", slog.String("automation", key.String()), slog.Any("error", rErr))
		}
	}

	// Reconcile resources in dependency order so status and triggers are ready immediately.
	for _, c := range next.Connectors {
		if _, err := a.connRec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: c.Namespace, Name: c.Name}}); err != nil {
			return fmt.Errorf("reconcile connector %s/%s: %w", c.Namespace, c.Name, err)
		}
	}
	for _, repo := range next.Repositories {
		if _, err := a.repoRec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: repo.Namespace, Name: repo.Name}}); err != nil {
			return fmt.Errorf("reconcile repository %s/%s: %w", repo.Namespace, repo.Name, err)
		}
	}
	for _, pb := range next.Playbooks {
		if _, err := a.pbRec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: pb.Namespace, Name: pb.Name}}); err != nil {
			return fmt.Errorf("reconcile playbook %s/%s: %w", pb.Namespace, pb.Name, err)
		}
	}
	for _, tp := range next.TrustPolicies {
		if _, err := a.tpRec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: tp.Namespace, Name: tp.Name}}); err != nil {
			return fmt.Errorf("reconcile trustPolicy %s/%s: %w", tp.Namespace, tp.Name, err)
		}
	}
	for _, auto := range next.Automations {
		if _, err := a.autoRec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: auto.Namespace, Name: auto.Name}}); err != nil {
			return fmt.Errorf("reconcile automation %s/%s: %w", auto.Namespace, auto.Name, err)
		}
	}
	return nil
}

func syncTypedObjects[T client.Object](ctx context.Context, cl client.Client, next, prev []T) error {
	_, err := syncTypedObjectsWithDeleted(ctx, cl, next, prev)
	return err
}

func syncTypedObjectsWithDeleted[T client.Object](ctx context.Context, cl client.Client, next, prev []T) ([]types.NamespacedName, error) {
	nextKeys := make(map[types.NamespacedName]struct{}, len(next))
	for _, item := range next {
		cp, ok := item.DeepCopyObject().(client.Object)
		if !ok {
			return nil, fmt.Errorf("unexpected non-client object %T", item)
		}
		key := types.NamespacedName{Namespace: cp.GetNamespace(), Name: cp.GetName()}
		nextKeys[key] = struct{}{}

		existing, ok := item.DeepCopyObject().(client.Object)
		if !ok {
			return nil, fmt.Errorf("unexpected non-client object %T", item)
		}
		if err := cl.Get(ctx, key, existing); err != nil {
			if !apierrors.IsNotFound(err) {
				return nil, err
			}
			if cp.GetGeneration() == 0 {
				cp.SetGeneration(1)
			}
			if err := cl.Create(ctx, cp); err != nil {
				return nil, err
			}
		} else {
			cp.SetResourceVersion(existing.GetResourceVersion())
			cp.SetUID(existing.GetUID())
			cp.SetCreationTimestamp(existing.GetCreationTimestamp())
			cp.SetGeneration(existing.GetGeneration() + 1)
			if err := cl.Update(ctx, cp); err != nil {
				return nil, err
			}
		}
	}

	var deleted []types.NamespacedName
	for _, old := range prev {
		key := types.NamespacedName{Namespace: old.GetNamespace(), Name: old.GetName()}
		if _, stillPresent := nextKeys[key]; stillPresent {
			continue
		}
		cp, ok := old.DeepCopyObject().(client.Object)
		if !ok {
			continue
		}
		if err := cl.Delete(ctx, cp); err != nil && !apierrors.IsNotFound(err) {
			return deleted, err
		}
		deleted = append(deleted, key)
	}
	return deleted, nil
}

func prevSecrets(b *LoadedBundle) []*corev1.Secret {
	if b == nil {
		return nil
	}
	return b.Secrets
}

func prevConfigMaps(b *LoadedBundle) []*corev1.ConfigMap {
	if b == nil {
		return nil
	}
	return b.ConfigMaps
}

func prevConnectors(b *LoadedBundle) []*faberv1beta1.Connector {
	if b == nil {
		return nil
	}
	return b.Connectors
}

func prevRepositories(b *LoadedBundle) []*faberv1beta1.Repository {
	if b == nil {
		return nil
	}
	return b.Repositories
}

func prevPlaybooks(b *LoadedBundle) []*faberv1beta1.Playbook {
	if b == nil {
		return nil
	}
	return b.Playbooks
}

func prevTrustPolicies(b *LoadedBundle) []*faberv1beta1.TrustPolicy {
	if b == nil {
		return nil
	}
	return b.TrustPolicies
}

func prevAutomations(b *LoadedBundle) []*faberv1beta1.Automation {
	if b == nil {
		return nil
	}
	return b.Automations
}

type namedRunnable struct {
	name string
	r    manager.Runnable
}

func (a *App) backgroundRunnables() []namedRunnable {
	out := []namedRunnable{
		{name: "run-dispatcher", r: a.dispatcher},
		{name: "correlator", r: a.correlator},
		{name: "cron-scheduler", r: a.cronSched},
		{name: "log-query-manager", r: a.logQueryMgr},
		{name: "metric-query-manager", r: a.metricQueryMgr},
		{name: "http-poll-manager", r: a.httpPollMgr},
		{name: "dependency-scan-poller", r: a.depScanPoller},
		{name: "learning-sweeper", r: a.learningSweeper},
		{name: "approval-expiry-sweeper", r: a.approvalSweeper},
	}
	if a.retentionRunner != nil {
		out = append(out, namedRunnable{name: "store-retention-runner", r: a.retentionRunner})
	}
	return out
}

func runAll(ctx context.Context, runnables []namedRunnable, logger *slog.Logger) error {
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	errCh := make(chan error, len(runnables))
	var wg sync.WaitGroup
	for _, nr := range runnables {
		wg.Add(1)
		go func(item namedRunnable) {
			defer wg.Done()
			if err := item.r.Start(runCtx); err != nil && !errors.Is(err, context.Canceled) {
				logger.Error("standalone component exited with error",
					slog.String("component", item.name),
					slog.Any("error", err),
				)
				errCh <- fmt.Errorf("%s: %w", item.name, err)
				cancel()
			}
		}(nr)
	}

	wg.Wait()
	close(errCh)

	var firstErr error
	for err := range errCh {
		if firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func buildCatalogManager(bundle *LoadedBundle, metrics *observability.Metrics, nowFn func() time.Time) (*catalog.CatalogManager, error) {
	auth := parseCatalogRegistryAuth(bundle.CatalogToken)
	sources := make([]catalog.SourceConfig, 0, len(bundle.Config.Catalog.Sources))
	for _, rawURL := range bundle.Config.Catalog.Sources {
		if trimmed := strings.TrimSpace(rawURL); trimmed != "" {
			sources = append(sources, catalog.SourceConfig{
				URL:  trimmed,
				Auth: auth,
			})
		}
	}
	return catalog.NewCatalogManager(catalog.ManagerOptions{
		Sources:  sources,
		CacheTTL: bundle.CatalogRefreshInterval,
		OCIOptions: catalog.OCIOptions{
			Auth: auth,
		},
		Metrics: metrics,
		Now:     nowFn,
	})
}

func parseCatalogRegistryAuth(raw string) catalog.RegistryAuth {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return catalog.RegistryAuth{}
	}
	if user, pass, ok := strings.Cut(trimmed, ":"); ok && user != "" && pass != "" && !strings.ContainsAny(user, " \t") {
		return catalog.RegistryAuth{
			Username: user,
			Password: pass,
		}
	}
	return catalog.RegistryAuth{BearerToken: trimmed}
}
