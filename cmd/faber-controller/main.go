// Command faber-controller runs the faber GitOps Kubernetes operator,
// Prometheus metrics endpoint, health probes, webhook server and embedded HTTP/SSE API server.
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/catalog"
	"github.com/faberops/faber/internal/connector/slack"
	"github.com/faberops/faber/internal/engine/runner"
	"github.com/faberops/faber/internal/observability"
	"github.com/faberops/faber/internal/operator/action"
	gitopscontext "github.com/faberops/faber/internal/operator/context"
	"github.com/faberops/faber/internal/operator/controller"
	"github.com/faberops/faber/internal/operator/fleet"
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

var (
	scheme  = runtime.NewScheme()
	version = "dev"
)

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(faberv1beta1.AddToScheme(scheme))
}

const (
	defaultLeaderElectionID       = "faber-controller.faberops.dev"
	defaultCatalogRefreshInterval = 15 * time.Minute
)

type config struct {
	healthProbeAddr                string
	metricsAddr                    string
	apiAddr                        string
	webhookBindAddr                string
	uiEnabled                      bool
	uiReadOnly                     bool
	storeDriver                    string
	storePath                      string
	postgresDSN                    string
	logLevel                       string
	otelEndpoint                   string
	prSyncInterval                 time.Duration
	approvalSweepInterval          time.Duration
	orphanSweepInterval            time.Duration
	verificationInterval           time.Duration
	verificationWindow             time.Duration
	k8sActorImpersonation          bool
	k8sActorImpersonationNamespace bool
	slackSigningSecret             string
	slackBotToken                  string
	slackEmailSubjectMap           string
	slackAllowedEmailDomain        string
	slackAllowEmailSubject         bool
	globalMaxCostUSD24h            float64
	namespaceMaxCostUSD24h         float64
	allowCrossNamespaceRefs        bool
	watchNamespaces                []string
	auditLogPath                   string
	authMode                       ui.AuthMode
	oidcIssuerURL                  string
	oidcAudience                   string
	oidcJWKSURL                    string
	oidcUsernameClaim              string
	oidcAllowedGroups              []string
	oidcMutationGroups             []string
	trustedProxyUserHeader         string
	trustedProxyGroupsHeader       string
	fleetRole                      fleet.Role
	fleetHubURL                    string
	fleetClusterID                 string
	fleetDisplayName               string
	fleetRegion                    string
	fleetSyncInterval              time.Duration
	fleetSpokeToken                string
	fleetSharedTokens              []string
	fleetClusterTokens             map[string]string
	retentionDays                  int
	retentionInterval              time.Duration
	leaderElect                    bool
	leaderElectionID               string
	leaderElectionNamespace        string
	publicURL                      string
	notifyWebhookURL               string
	notifyWebhookSecret            string
	notifyMatrixHomeserver         string
	notifyMatrixRoom               string
	notifyMatrixAccessToken        string
	attribution                    bool
	attributionName                string
	attributionEmail               string
	learningEnabled                bool
	learningInterval               time.Duration
	codeModeEnabled                bool
	memoryEnabled                  bool
	catalogSources                 []string
	catalogRefreshInterval         time.Duration
	catalogToken                   string
}

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintf(os.Stderr, "faber-controller: %v\n", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	cfg, err := parseFlags(args)
	if err != nil {
		return err
	}

	level, err := observability.ParseLogLevel(cfg.logLevel)
	if err != nil {
		return err
	}
	logger := observability.NewLogger(os.Stdout, level)
	slog.SetDefault(logger)
	ctrl.SetLogger(logr.FromSlogHandler(logger.Handler()))

	ctx := ctrl.SetupSignalHandler()

	_, shutdownTracer, err := observability.InitTracer(ctx, observability.TracerConfig{
		ServiceName:    "faber-controller",
		ServiceVersion: version,
		Endpoint:       cfg.otelEndpoint,
	})
	if err != nil {
		return fmt.Errorf("init tracer: %w", err)
	}
	defer func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := shutdownTracer(shutdownCtx); err != nil {
			logger.Error("shutdown tracer failed", slog.Any("error", err))
		}
	}()

	st, err := store.Open(ctx, store.Config{
		Driver:      cfg.storeDriver,
		SQLitePath:  cfg.storePath,
		PostgresDSN: cfg.postgresDSN,
		Logger:      logger,
	})
	if err != nil {
		return fmt.Errorf("open %s store: %w", cfg.storeDriver, err)
	}
	defer func() {
		if err := st.Close(); err != nil {
			logger.Error("close store failed", slog.String("driver", cfg.storeDriver), slog.Any("error", err))
		}
	}()

	metrics, err := observability.NewMetricsFor(ctrlmetrics.Registry)
	if err != nil {
		return fmt.Errorf("register faber metrics: %w", err)
	}

	auditLogger, err := observability.NewAuditLogger(observability.AuditLoggerConfig{
		Path:   cfg.auditLogPath,
		Logger: logger,
	})
	if err != nil {
		return fmt.Errorf("init audit logger: %w", err)
	}
	defer func() {
		if err := auditLogger.Close(); err != nil {
			logger.Error("close audit logger failed", slog.Any("error", err))
		}
	}()

	restCfg, err := ctrl.GetConfig()
	if err != nil {
		return fmt.Errorf("load kubernetes config: %w", err)
	}

	dynClient, err := dynamic.NewForConfig(restCfg)
	if err != nil {
		return fmt.Errorf("create dynamic kubernetes client: %w", err)
	}
	clientset, err := kubernetes.NewForConfig(restCfg)
	if err != nil {
		return fmt.Errorf("create kubernetes clientset: %w", err)
	}

	mgr, err := ctrl.NewManager(restCfg, newManagerOptions(cfg))
	if err != nil {
		return fmt.Errorf("create controller manager: %w", err)
	}

	celEval, err := trigger.NewCELEvaluator()
	if err != nil {
		return fmt.Errorf("init cel evaluator: %w", err)
	}
	cronSched, err := trigger.NewCronScheduler(trigger.CronSchedulerConfig{
		K8sClient: mgr.GetClient(),
		Audit:     auditLogger,
		CEL:       celEval,
		Logger:    logger,
	})
	if err != nil {
		return fmt.Errorf("init cron scheduler: %w", err)
	}
	queueGate := trigger.NewPolicyQueueGate(mgr.GetAPIReader(), nil)
	correlator, err := trigger.NewCorrelatedDispatcher(trigger.CorrelatedDispatcherConfig{
		K8sClient: mgr.GetClient(),
		APIReader: mgr.GetAPIReader(),
		QueueGate: queueGate,
		Store:     st,
		Metrics:   metrics,
		Audit:     auditLogger,
		CEL:       celEval,
		Logger:    logger,
	})
	if err != nil {
		return fmt.Errorf("init incident correlator: %w", err)
	}
	var slackSubjectResolver slack.SubjectResolver
	staticSlackResolver := &slack.StaticSubjectResolver{
		ByEmail:       slack.ParseEmailSubjectMap(cfg.slackEmailSubjectMap),
		AllowedDomain: cfg.slackAllowedEmailDomain,
		AllowEmailSub: cfg.slackAllowEmailSubject,
	}
	if cfg.slackBotToken != "" {
		slackSubjectResolver = &slack.APISubjectResolver{
			BotToken:   cfg.slackBotToken,
			Downstream: staticSlackResolver,
		}
	} else {
		slackSubjectResolver = staticSlackResolver
	}

	slackInteractiveHandler, err := slack.NewInteractiveHandler(slack.InteractiveHandlerConfig{
		K8sClient:       mgr.GetClient(),
		APIReader:       mgr.GetAPIReader(),
		Store:           st,
		Audit:           auditLogger,
		Metrics:         metrics,
		SigningSecret:   []byte(cfg.slackSigningSecret),
		SubjectResolver: slackSubjectResolver,
		WatchNamespaces: cfg.watchNamespaces,
		Logger:          logger,
	})
	if err != nil {
		return fmt.Errorf("init slack interactive approval handler: %w", err)
	}

	webhookHandler, err := trigger.NewWebhookHandler(trigger.WebhookHandlerConfig{
		K8sClient:               mgr.GetClient(),
		APIReader:               mgr.GetAPIReader(),
		QueueGate:               queueGate,
		Store:                   st,
		Metrics:                 metrics,
		Audit:                   auditLogger,
		CEL:                     celEval,
		Correlator:              correlator,
		SlackInteractiveHandler: slackInteractiveHandler,
		Logger:                  logger,
	})
	if err != nil {
		return fmt.Errorf("init webhook handler: %w", err)
	}
	k8sWatchMgr, err := trigger.NewK8sWatchManager(trigger.K8sWatchManagerConfig{
		K8sClient:       mgr.GetClient(),
		APIReader:       mgr.GetAPIReader(),
		QueueGate:       queueGate,
		DynamicClient:   dynClient,
		RESTMapper:      mgr.GetRESTMapper(),
		Store:           st,
		Metrics:         metrics,
		Audit:           auditLogger,
		CEL:             celEval,
		Correlator:      correlator,
		WatchNamespaces: cfg.watchNamespaces,
		Logger:          logger,
	})
	if err != nil {
		return fmt.Errorf("init k8s watch manager: %w", err)
	}
	logQueryMgr, err := trigger.NewLogQueryManager(trigger.LogQueryManagerConfig{
		K8sClient:  mgr.GetClient(),
		APIReader:  mgr.GetAPIReader(),
		QueueGate:  queueGate,
		Store:      st,
		Metrics:    metrics,
		Audit:      auditLogger,
		CEL:        celEval,
		Correlator: correlator,
		Logger:     logger,
	})
	if err != nil {
		return fmt.Errorf("init log query manager: %w", err)
	}
	metricQueryMgr, err := trigger.NewMetricQueryManager(trigger.MetricQueryManagerConfig{
		K8sClient:  mgr.GetClient(),
		APIReader:  mgr.GetAPIReader(),
		QueueGate:  queueGate,
		Store:      st,
		Metrics:    metrics,
		Audit:      auditLogger,
		CEL:        celEval,
		Correlator: correlator,
		Logger:     logger,
	})
	if err != nil {
		return fmt.Errorf("init metric query manager: %w", err)
	}
	httpPollMgr, err := trigger.NewHTTPPollManager(trigger.HTTPPollManagerConfig{
		K8sClient:  mgr.GetClient(),
		APIReader:  mgr.GetAPIReader(),
		QueueGate:  queueGate,
		Store:      st,
		Metrics:    metrics,
		Audit:      auditLogger,
		CEL:        celEval,
		Correlator: correlator,
		Logger:     logger,
	})
	if err != nil {
		return fmt.Errorf("init http poll manager: %w", err)
	}
	depScanPoller, err := trigger.NewDependencyScanPoller(trigger.DependencyScanPollerConfig{
		K8sClient:  mgr.GetClient(),
		APIReader:  mgr.GetAPIReader(),
		QueueGate:  queueGate,
		Store:      st,
		Metrics:    metrics,
		Audit:      auditLogger,
		CEL:        celEval,
		Correlator: correlator,
		Logger:     logger,
	})
	if err != nil {
		return fmt.Errorf("init dependency scan poller: %w", err)
	}

	defaultAttribution := &forge.Attribution{
		Enabled: cfg.attribution,
		Name:    cfg.attributionName,
		Email:   cfg.attributionEmail,
	}

	learningSvc, err := learning.NewService(learning.ServiceConfig{
		Store:           st,
		K8sReader:       mgr.GetClient(),
		Metrics:         metrics,
		Attribution:     defaultAttribution,
		LearningEnabled: cfg.learningEnabled,
		Logger:          logger,
	})
	if err != nil {
		return fmt.Errorf("init active learning service: %w", err)
	}
	learningSweeper, err := learning.NewSweeper(learning.SweeperConfig{
		Service:         learningSvc,
		K8sReader:       mgr.GetClient(),
		WatchNamespaces: cfg.watchNamespaces,
		Interval:        cfg.learningInterval,
		Enabled:         cfg.learningEnabled,
		Audit:           auditLogger,
		Logger:          logger,
	})
	if err != nil {
		return fmt.Errorf("init active learning sweeper: %w", err)
	}

	cancelRegistry := controller.NewCancelRegistry()

	webhookDedicated := cfg.webhookBindAddr != ""
	var adminWebhookHandler http.Handler
	var dedicatedWebhookSrv *ui.WebhookServer
	if webhookDedicated {
		dedicatedWebhookSrv, err = ui.NewWebhookServer(ui.WebhookServerConfig{
			BindAddress:    cfg.webhookBindAddr,
			WebhookHandler: webhookHandler,
			Logger:         logger,
		})
		if err != nil {
			return fmt.Errorf("create dedicated webhook server: %w", err)
		}
	} else {
		adminWebhookHandler = webhookHandler
	}

	var fleetHub *fleet.HubService
	if cfg.fleetRole == fleet.RoleHub {
		fleetHub, err = fleet.NewHubService(fleet.HubConfig{
			Store:         st,
			Tokens:        cfg.fleetSharedTokens,
			ClusterTokens: cfg.fleetClusterTokens,
			Metrics:       metrics,
			Audit:         auditLogger,
			Logger:        logger,
		})
		if err != nil {
			return fmt.Errorf("init fleet hub service: %w", err)
		}
	}

	clusterPool, err := multicluster.NewPool(multicluster.PoolConfig{
		Reader: mgr.GetClient(),
		Logger: logger,
	})
	if err != nil {
		return fmt.Errorf("init multi-cluster client pool: %w", err)
	}

	catalogMgr, err := buildCatalogManager(cfg, metrics)
	if err != nil {
		return fmt.Errorf("init catalog manager: %w", err)
	}
	logger.Info("initialized catalog manager",
		slog.Int("configured_sources", len(cfg.catalogSources)),
		slog.Duration("refresh_interval", cfg.catalogRefreshInterval),
		slog.Bool("registry_token_configured", cfg.catalogToken != ""),
	)

	apiSrv, err := ui.NewServer(ui.ServerConfig{
		BindAddress: cfg.apiAddr,
		Version:     version,
		PublicURL:   cfg.publicURL,
		Store:       st,
		K8sReader:   mgr.GetClient(),
		K8sClient:   mgr.GetClient(),
		Canceller:   cancelRegistry,
		CEL:         celEval,
		Metrics:     metrics,
		Audit:       auditLogger,
		Auth: ui.AuthConfig{
			Mode:                     cfg.authMode,
			OIDCIssuerURL:            cfg.oidcIssuerURL,
			OIDCAudience:             cfg.oidcAudience,
			OIDCJWKSURL:              cfg.oidcJWKSURL,
			OIDCUsernameClaim:        cfg.oidcUsernameClaim,
			OIDCAllowedGroups:        cfg.oidcAllowedGroups,
			OIDCMutationGroups:       cfg.oidcMutationGroups,
			TrustedProxyUserHeader:   cfg.trustedProxyUserHeader,
			TrustedProxyGroupsHeader: cfg.trustedProxyGroupsHeader,
			K8sAuthenticator:         ui.NewClientsetK8sAuthenticator(clientset),
			Logger:                   logger,
		},
		WatchNamespaces:  cfg.watchNamespaces,
		WebhookHandler:   adminWebhookHandler,
		WebhookDedicated: webhookDedicated,
		UIDisabled:       !cfg.uiEnabled,
		UIReadOnly:       cfg.uiReadOnly,
		LearningEnabled:  cfg.learningEnabled,
		LearningProposer: learningSvc,
		UpgradeTriggerer: depScanPoller,
		MemoryEnabled:    cfg.memoryEnabled,
		FleetRole:        cfg.fleetRole,
		FleetHub:         fleetHub,
		CatalogManager:   catalogMgr,
		CatalogSources:   cfg.catalogSources,
		Logger:           logger,
	})
	if err != nil {
		return fmt.Errorf("create API server: %w", err)
	}

	if err := (&controller.TargetClusterReconciler{
		Client:          mgr.GetClient(),
		Scheme:          mgr.GetScheme(),
		Pool:            clusterPool,
		WatchNamespaces: cfg.watchNamespaces,
		Logger:          logger,
	}).SetupWithManager(mgr); err != nil {
		return fmt.Errorf("setup TargetCluster controller: %w", err)
	}

	if err := (&controller.ConnectorReconciler{
		Client: mgr.GetClient(),
		Scheme: mgr.GetScheme(),
		Logger: logger,
	}).SetupWithManager(mgr); err != nil {
		return fmt.Errorf("setup Connector controller: %w", err)
	}

	if err := (&controller.RepositoryReconciler{
		Client:                  mgr.GetClient(),
		Scheme:                  mgr.GetScheme(),
		AllowCrossNamespaceRefs: cfg.allowCrossNamespaceRefs,
		Logger:                  logger,
	}).SetupWithManager(mgr); err != nil {
		return fmt.Errorf("setup Repository controller: %w", err)
	}

	if err := (&controller.PlaybookReconciler{
		Client:     mgr.GetClient(),
		Scheme:     mgr.GetScheme(),
		RESTMapper: mgr.GetRESTMapper(),
		CEL:        celEval,
		Logger:     logger,
	}).SetupWithManager(mgr); err != nil {
		return fmt.Errorf("setup Playbook controller: %w", err)
	}

	if err := (&controller.TrustPolicyReconciler{
		Client: mgr.GetClient(),
		Scheme: mgr.GetScheme(),
		Logger: logger,
	}).SetupWithManager(mgr); err != nil {
		return fmt.Errorf("setup TrustPolicy controller: %w", err)
	}

	prSink := &controller.ForgePRSink{
		K8sReader:   mgr.GetClient(),
		Metrics:     metrics,
		Attribution: defaultAttribution,
	}

	notifierRouter, err := notify.NewRouter(notify.RouterConfig{
		K8sReader: mgr.GetClient(),
		PublicURL: cfg.publicURL,
		Defaults: notify.DefaultSinksConfig{
			WebhookURL:        cfg.notifyWebhookURL,
			WebhookHMACSecret: cfg.notifyWebhookSecret,
			MatrixHomeserver:  cfg.notifyMatrixHomeserver,
			MatrixRoomID:      cfg.notifyMatrixRoom,
			MatrixAccessToken: cfg.notifyMatrixAccessToken,
		},
		Metrics: metrics,
		Logger:  logger,
	})
	if err != nil {
		return fmt.Errorf("init notification router: %w", err)
	}

	ownershipResolver := ownership.NewResolver(ownership.ResolverConfig{
		K8sReader:     mgr.GetClient(),
		DynamicClient: dynClient,
		Clientset:     clientset,
		Logger:        logger,
	})

	reconciler := &controller.AutomationRunReconciler{
		Client:        mgr.GetClient(),
		APIReader:     mgr.GetAPIReader(),
		Scheme:        mgr.GetScheme(),
		RESTMapper:    mgr.GetRESTMapper(),
		DynamicClient: dynClient,
		Clientset:     clientset,
		RESTConfig:    restCfg,
		K8sImpersonation: action.ImpersonationConfig{
			Enabled:          cfg.k8sActorImpersonation,
			IncludeNamespace: cfg.k8sActorImpersonationNamespace,
		},
		OwnershipResolver:       ownershipResolver,
		ClusterPool:             clusterPool,
		Store:                   st,
		Metrics:                 metrics,
		Audit:                   auditLogger,
		CEL:                     celEval,
		CancelRegistry:          cancelRegistry,
		WatchNamespaces:         cfg.watchNamespaces,
		AllowCrossNamespaceRefs: cfg.allowCrossNamespaceRefs,
		CodeMode:                buildCodeModeConfig(cfg.codeModeEnabled),
		LearningEnabled:         cfg.learningEnabled,
		MemoryEnabled:           cfg.memoryEnabled,
		GlobalMaxCostUSD24h:     cfg.globalMaxCostUSD24h,
		NamespaceMaxCostUSD24h:  cfg.namespaceMaxCostUSD24h,
		Attribution:             defaultAttribution,
		DiffEvaluator:           policy.NewEvaluator(metrics),
		Notifier:                notifierRouter,
		Assembler: &gitopscontext.Assembler{
			K8sReader:       mgr.GetClient(),
			Store:           st,
			LearningEnabled: cfg.learningEnabled,
			MemoryEnabled:   cfg.memoryEnabled,
			RulesFetcher:    gitopscontext.NewForgeRulesFetcher(mgr.GetClient(), nil, metrics),
			Logger:          logger,
		},
		RouteExecutor: &controller.RouteExecutor{
			K8sClient: mgr.GetClient(),
			CEL:       celEval,
			Store:     st,
			Metrics:   metrics,
			Audit:     auditLogger,
			Notifier:  controller.NewNotifyAdapter(notifierRouter),
			PRSink:    prSink,
			Logger:    logger,
		},
		Logger: logger,
	}
	if err := reconciler.SetupWithManager(mgr); err != nil {
		return fmt.Errorf("setup AutomationRun controller: %w", err)
	}

	if err := (&controller.AutomationReconciler{
		Client:                  mgr.GetClient(),
		Scheme:                  mgr.GetScheme(),
		RESTMapper:              mgr.GetRESTMapper(),
		CEL:                     celEval,
		Cron:                    cronSched,
		Webhook:                 webhookHandler,
		K8sWatch:                k8sWatchMgr,
		LogQuery:                logQueryMgr,
		MetricQuery:             metricQueryMgr,
		HTTPPoll:                httpPollMgr,
		DependencyScan:          depScanPoller,
		RBACChecker:             controller.NewClientsetRBACChecker(clientset),
		Store:                   st,
		WatchNamespaces:         cfg.watchNamespaces,
		AllowCrossNamespaceRefs: cfg.allowCrossNamespaceRefs,
		SpendCaps:               reconciler,
		Logger:                  logger,
	}).SetupWithManager(mgr); err != nil {
		return fmt.Errorf("setup Automation controller: %w", err)
	}

	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		return fmt.Errorf("add healthz check: %w", err)
	}
	if err := mgr.AddReadyzCheck("readyz", func(req *http.Request) error {
		return st.Ping(req.Context())
	}); err != nil {
		return fmt.Errorf("add readyz check: %w", err)
	}

	if err := mgr.Add(&trigger.WebhookRouteSyncer{
		Cache:           mgr.GetCache(),
		Reader:          mgr.GetClient(),
		Handler:         webhookHandler,
		WatchNamespaces: cfg.watchNamespaces,
		Logger:          logger,
	}); err != nil {
		return fmt.Errorf("register webhook route syncer: %w", err)
	}
	if pending, err := st.ListPendingApprovals(ctx, ""); err == nil {
		counts := make(map[string]float64)
		for _, cp := range pending {
			counts[cp.PolicyName]++
		}
		for pol, count := range counts {
			metrics.SetWaitingApprovals(pol, count)
		}
	} else {
		logger.Warn("seed waiting approvals metric from store failed", slog.Any("error", err))
	}
	if err := mgr.Add(correlator); err != nil {
		return fmt.Errorf("register incident correlator: %w", err)
	}
	if err := mgr.Add(cronSched); err != nil {
		return fmt.Errorf("register cron scheduler: %w", err)
	}
	if err := mgr.Add(k8sWatchMgr); err != nil {
		return fmt.Errorf("register k8s watch manager: %w", err)
	}
	if err := mgr.Add(logQueryMgr); err != nil {
		return fmt.Errorf("register log query manager: %w", err)
	}
	if err := mgr.Add(metricQueryMgr); err != nil {
		return fmt.Errorf("register metric query manager: %w", err)
	}
	if err := mgr.Add(httpPollMgr); err != nil {
		return fmt.Errorf("register http poll manager: %w", err)
	}
	if err := mgr.Add(depScanPoller); err != nil {
		return fmt.Errorf("register dependency scan poller: %w", err)
	}
	if err := mgr.Add(learningSweeper); err != nil {
		return fmt.Errorf("register active learning sweeper: %w", err)
	}
	webhookHandler.SetPRReviewApprovalHandler(reconciler.HandlePRReviewApproval)
	if cfg.prSyncInterval > 0 {
		prFeedbackSyncer, err := forge.NewPRFeedbackSyncer(forge.PRFeedbackSyncerConfig{
			Store:           st,
			K8sClient:       mgr.GetClient(),
			Metrics:         metrics,
			Interval:        cfg.prSyncInterval,
			LearningEnabled: cfg.learningEnabled,
			MemoryEnabled:   cfg.memoryEnabled,
			OnPRRevert:      reconciler.DemoteAutomationTrustOnPRRevert,
			OnPRApproval:    reconciler.HandlePRReviewApproval,
			Logger:          logger,
		})
		if err != nil {
			return fmt.Errorf("init PR feedback syncer: %w", err)
		}
		if err := mgr.Add(prFeedbackSyncer); err != nil {
			return fmt.Errorf("register PR feedback syncer: %w", err)
		}
	}
	if cfg.approvalSweepInterval > 0 {
		approvalSweeper, err := controller.NewApprovalExpirySweeper(controller.ApprovalExpirySweeperConfig{
			Store:      st,
			K8sClient:  mgr.GetClient(),
			Reconciler: reconciler,
			Metrics:    metrics,
			Audit:      auditLogger,
			Interval:   cfg.approvalSweepInterval,
			Logger:     logger,
		})
		if err != nil {
			return fmt.Errorf("init approval expiry sweeper: %w", err)
		}
		if err := mgr.Add(approvalSweeper); err != nil {
			return fmt.Errorf("register approval expiry sweeper: %w", err)
		}
	}
	if cfg.orphanSweepInterval > 0 {
		orphanSweeper, err := controller.NewOrphanRunSweeper(controller.OrphanRunSweeperConfig{
			Store:            st,
			K8sClient:        mgr.GetClient(),
			Reconciler:       reconciler,
			WaitForCacheSync: mgr.GetCache().WaitForCacheSync,
			Interval:         cfg.orphanSweepInterval,
			Logger:           logger,
		})
		if err != nil {
			return fmt.Errorf("init orphan run sweeper: %w", err)
		}
		reconciler.StartupSweepDone = orphanSweeper.StartupDone()
		if err := mgr.Add(orphanSweeper); err != nil {
			return fmt.Errorf("register orphan run sweeper: %w", err)
		}
	}
	if cfg.verificationInterval > 0 {
		postMergeVerifier, err := controller.NewPostMergeVerifier(controller.PostMergeVerifierConfig{
			K8sClient:          mgr.GetClient(),
			APIReader:          mgr.GetAPIReader(),
			Clientset:          clientset,
			DynamicClient:      dynClient,
			RESTMapper:         mgr.GetRESTMapper(),
			Store:              st,
			Notifier:           notifierRouter,
			Attribution:        defaultAttribution,
			WatchNamespaces:    cfg.watchNamespaces,
			Interval:           cfg.verificationInterval,
			VerificationWindow: cfg.verificationWindow,
			MemoryEnabled:      cfg.memoryEnabled,
			Metrics:            metrics,
			Audit:              auditLogger,
			Logger:             logger,
		})
		if err != nil {
			return fmt.Errorf("init post-merge verifier: %w", err)
		}
		if err := mgr.Add(postMergeVerifier); err != nil {
			return fmt.Errorf("register post-merge verifier: %w", err)
		}
	}
	if cfg.retentionDays > 0 && cfg.retentionInterval > 0 {
		retentionRunner, err := controller.NewStoreRetentionRunner(controller.StoreRetentionRunnerConfig{
			Store:         st,
			Metrics:       metrics,
			RetentionDays: cfg.retentionDays,
			Interval:      cfg.retentionInterval,
			Logger:        logger,
		})
		if err != nil {
			return fmt.Errorf("init store retention runner: %w", err)
		}
		if err := mgr.Add(retentionRunner); err != nil {
			return fmt.Errorf("register store retention runner: %w", err)
		}
	}
	if err := mgr.Add(apiSrv); err != nil {
		return fmt.Errorf("register API server: %w", err)
	}
	if dedicatedWebhookSrv != nil {
		if err := mgr.Add(dedicatedWebhookSrv); err != nil {
			return fmt.Errorf("register dedicated webhook server: %w", err)
		}
	}
	if cfg.fleetRole == fleet.RoleSpoke {
		spokeSyncer, err := fleet.NewSpokeSyncer(fleet.SpokeSyncerConfig{
			ClusterID:   cfg.fleetClusterID,
			DisplayName: cfg.fleetDisplayName,
			Region:      cfg.fleetRegion,
			Version:     version,
			HubURL:      cfg.fleetHubURL,
			Token:       cfg.fleetSpokeToken,
			Store:       st,
			Executor:    apiSrv.FleetCommandExecutor(),
			Interval:    cfg.fleetSyncInterval,
			Metrics:     metrics,
			Audit:       auditLogger,
			Logger:      logger,
		})
		if err != nil {
			return fmt.Errorf("init fleet spoke syncer: %w", err)
		}
		if err := mgr.Add(spokeSyncer); err != nil {
			return fmt.Errorf("register fleet spoke syncer: %w", err)
		}
	}

	startAttrs := []any{
		slog.String("version", version),
		slog.String("health_addr", cfg.healthProbeAddr),
		slog.String("metrics_addr", cfg.metricsAddr),
		slog.String("api_addr", cfg.apiAddr),
		slog.String("webhook_addr", cfg.webhookBindAddr),
		slog.Bool("ui_enabled", cfg.uiEnabled),
		slog.Bool("ui_read_only", cfg.uiReadOnly),
		slog.String("store_driver", cfg.storeDriver),
		slog.Bool("leader_elect", cfg.leaderElect),
		slog.String("leader_election_id", cfg.leaderElectionID),
		slog.Duration("pr_sync_interval", cfg.prSyncInterval),
		slog.Float64("global_max_cost_usd_24h", cfg.globalMaxCostUSD24h),
		slog.Float64("namespace_max_cost_usd_24h", cfg.namespaceMaxCostUSD24h),
		slog.Bool("allow_cross_namespace_refs", cfg.allowCrossNamespaceRefs),
		slog.String("auth_mode", string(cfg.authMode)),
		slog.Bool("trusted_proxy_enabled", cfg.trustedProxyUserHeader != ""),
		slog.String("fleet_role", string(cfg.fleetRole)),
		slog.String("audit_log_path", cfg.auditLogPath),
		slog.Int("retention_days", cfg.retentionDays),
		slog.Duration("retention_interval", cfg.retentionInterval),
		slog.String("public_url", cfg.publicURL),
		slog.Bool("notify_webhook_configured", cfg.notifyWebhookURL != ""),
		slog.Bool("notify_matrix_configured", cfg.notifyMatrixHomeserver != ""),
		slog.Bool("attribution_enabled", cfg.attribution),
		slog.Bool("learning_enabled", cfg.learningEnabled),
		slog.Duration("learning_interval", cfg.learningInterval),
		slog.Bool("memory_enabled", cfg.memoryEnabled),
		slog.Duration("catalog_refresh_interval", cfg.catalogRefreshInterval),
		slog.Int("catalog_source_count", len(cfg.catalogSources)),
	}
	if cfg.leaderElectionNamespace != "" {
		startAttrs = append(startAttrs, slog.String("leader_election_namespace", cfg.leaderElectionNamespace))
	}
	if len(cfg.watchNamespaces) > 0 {
		startAttrs = append(startAttrs, slog.Any("watch_namespaces", cfg.watchNamespaces))
	}
	if cfg.storeDriver == store.DriverPostgres {
		startAttrs = append(startAttrs, slog.String("postgres_dsn", store.RedactDSN(cfg.postgresDSN)))
	} else {
		startAttrs = append(startAttrs, slog.String("store_path", cfg.storePath))
	}
	logger.Info("starting faber-controller", startAttrs...)
	if err := mgr.Start(ctx); err != nil {
		return fmt.Errorf("run controller manager: %w", err)
	}
	return nil
}

func parseFlags(args []string) (config, error) {
	var cfg config
	fs := flag.NewFlagSet("faber-controller", flag.ContinueOnError)
	fs.StringVar(&cfg.healthProbeAddr, "health-probe-bind-address", ":8081", "Address for /healthz and /readyz probes.")
	fs.StringVar(&cfg.metricsAddr, "metrics-bind-address", ":9090", "Address for Prometheus /metrics endpoint.")
	fs.StringVar(&cfg.apiAddr, "api-bind-address", ":8080", "Address for HTTP JSON, webhook and SSE API server.")
	fs.StringVar(&cfg.webhookBindAddr, "webhook-bind-address", os.Getenv("FABER_WEBHOOK_BIND_ADDRESS"), "Optional dedicated ingest-only bind address for POST /webhooks/* and GET /healthz (empty keeps /webhooks/* on --api-bind-address).")
	fs.BoolVar(&cfg.uiEnabled, "ui-enabled", envBoolOrDefault("FABER_UI_ENABLED", true), "Serve the embedded web UI SPA on --api-bind-address (env FABER_UI_ENABLED).")
	fs.BoolVar(&cfg.uiReadOnly, "ui-read-only", envBoolOrDefault("FABER_UI_READ_ONLY", false), "Reject mutating HTTP requests originating from the web UI (X-Faber-Origin: ui) with HTTP 403 (env FABER_UI_READ_ONLY).")
	fs.StringVar(&cfg.storeDriver, "store-driver", envOrDefault("FABER_STORE_DRIVER", store.DriverSQLite), "Persistence store driver (sqlite or postgres).")
	fs.StringVar(&cfg.storePath, "store-path", envOrDefault("FABER_STORE_PATH", "faber.db"), "SQLite database path when --store-driver=sqlite.")
	fs.StringVar(&cfg.postgresDSN, "postgres-dsn", os.Getenv("FABER_POSTGRES_DSN"), "PostgreSQL DSN when --store-driver=postgres (defaults to FABER_POSTGRES_DSN).")
	fs.StringVar(&cfg.logLevel, "log-level", envOrDefault("FABER_LOG_LEVEL", "info"), "Log level (debug, info, warn, error).")
	fs.StringVar(&cfg.otelEndpoint, "otel-endpoint", "", "Optional OTLP HTTP endpoint (defaults to OTEL_EXPORTER_OTLP_ENDPOINT).")
	fs.DurationVar(&cfg.prSyncInterval, "pr-sync-interval", forge.DefaultPRSyncInterval, "Interval for syncing open PR/MR states from the configured forge (0 disables syncing).")
	fs.DurationVar(&cfg.approvalSweepInterval, "approval-sweep-interval", controller.DefaultApprovalSweepInterval, "Interval for expiring overdue WaitingApproval checkpoints (0 disables sweeping).")
	fs.DurationVar(&cfg.orphanSweepInterval, "orphan-sweep-interval", controller.DefaultOrphanSweepInterval, "Interval for reconciling orphaned non-terminal store runs (0 disables sweeping).")
	fs.DurationVar(&cfg.verificationInterval, "verification-interval", controller.DefaultVerificationInterval, "Interval for post-merge workload and Hubble flow verification sweeps (0 disables verification).")
	fs.DurationVar(&cfg.verificationWindow, "verification-window", controller.DefaultVerificationWindow, "Observation window before transitioning post-merge verification from Pending to Verified.")
	fs.BoolVar(&cfg.k8sActorImpersonation, "k8s-actor-impersonation", envBoolOrDefault("FABER_K8S_ACTOR_IMPERSONATION", false), "Impersonate faber-actor-<automation> on Kubernetes write actions (env FABER_K8S_ACTOR_IMPERSONATION).")
	fs.BoolVar(&cfg.k8sActorImpersonationNamespace, "k8s-actor-impersonation-namespace", envBoolOrDefault("FABER_K8S_ACTOR_IMPERSONATION_NAMESPACE", false), "Include Automation namespace in impersonated Kubernetes actor username (env FABER_K8S_ACTOR_IMPERSONATION_NAMESPACE).")
	fs.StringVar(&cfg.slackEmailSubjectMap, "slack-email-subject-map", os.Getenv("FABER_SLACK_EMAIL_SUBJECT_MAP"), "Optional comma-separated email=oidcSubject mapping for Slack interactive approvals (env FABER_SLACK_EMAIL_SUBJECT_MAP).")
	fs.StringVar(&cfg.slackAllowedEmailDomain, "slack-allowed-email-domain", os.Getenv("FABER_SLACK_ALLOWED_EMAIL_DOMAIN"), "Optional allowed email domain when mapping Slack user emails directly to OIDC subjects.")
	fs.BoolVar(&cfg.slackAllowEmailSubject, "slack-allow-email-subject", envBoolOrDefault("FABER_SLACK_ALLOW_EMAIL_SUBJECT", false), "Allow verified Slack emails to resolve directly as OIDC subjects when not listed in --slack-email-subject-map.")
	var (
		rawAuthMode           string
		rawOIDCAllowedGroups  string
		rawOIDCMutationGroups string
		rawWatchNamespace     string
		rawFleetRole          string
	)
	fs.Float64Var(&cfg.globalMaxCostUSD24h, "global-max-cost-usd-24h", 0, "Rolling 24h global USD spend ceiling across all policies (0 disables cap).")
	fs.Float64Var(&cfg.namespaceMaxCostUSD24h, "namespace-max-cost-usd-24h", 0, "Rolling 24h per-namespace USD spend ceiling (0 disables cap).")
	fs.BoolVar(&cfg.allowCrossNamespaceRefs, "allow-cross-namespace-refs", false, "Allow Repository validator.sandboxTemplateRef to reference another namespace.")
	fs.StringVar(&rawWatchNamespace, "watch-namespace", os.Getenv("FABER_WATCH_NAMESPACE"), "Optional namespace or comma-separated list of namespaces to watch (empty watches all namespaces).")
	fs.StringVar(&cfg.auditLogPath, "audit-log-path", os.Getenv("FABER_AUDIT_LOG_PATH"), "Immutable JSONL audit log sink: empty for memory ring only, stdout, or file path.")
	fs.StringVar(&rawAuthMode, "auth-mode", envOrDefault("FABER_AUTH_MODE", string(ui.AuthModeNone)), "HTTP API authentication mode (none, oidc, or k8s).")
	fs.StringVar(&cfg.oidcIssuerURL, "oidc-issuer-url", os.Getenv("FABER_OIDC_ISSUER_URL"), "OIDC issuer URL when --auth-mode=oidc.")
	fs.StringVar(&cfg.oidcAudience, "oidc-audience", os.Getenv("FABER_OIDC_AUDIENCE"), "Expected JWT audience (aud) when --auth-mode=oidc.")
	fs.StringVar(&cfg.oidcJWKSURL, "oidc-jwks-url", os.Getenv("FABER_OIDC_JWKS_URL"), "Optional JWKS URL override when --auth-mode=oidc (defaults to OIDC discovery).")
	fs.StringVar(&cfg.oidcUsernameClaim, "oidc-username-claim", envOrDefault("FABER_OIDC_USERNAME_CLAIM", "email"), "JWT claim used for principal subject when --auth-mode=oidc (falls back to sub).")
	fs.StringVar(&rawOIDCAllowedGroups, "oidc-allowed-groups", os.Getenv("FABER_OIDC_ALLOWED_GROUPS"), "Optional comma-separated OIDC groups allowed to access read and API endpoints when --auth-mode=oidc.")
	fs.StringVar(&rawOIDCMutationGroups, "oidc-mutation-groups", os.Getenv("FABER_OIDC_MUTATION_GROUPS"), "Optional comma-separated OIDC groups allowed to invoke mutations (trigger, cancel, approve, reject) when --auth-mode=oidc.")
	fs.StringVar(&cfg.trustedProxyUserHeader, "trusted-proxy-user-header", os.Getenv("FABER_TRUSTED_PROXY_USER_HEADER"), "Optional reverse-proxy header carrying verified username when --auth-mode=none (for example X-Remote-User or X-Auth-Request-Email).")
	fs.StringVar(&cfg.trustedProxyGroupsHeader, "trusted-proxy-groups-header", os.Getenv("FABER_TRUSTED_PROXY_GROUPS_HEADER"), "Optional reverse-proxy header carrying comma-separated verified groups when --trusted-proxy-user-header is set.")
	fs.StringVar(&rawFleetRole, "fleet-role", envOrDefault("FABER_FLEET_ROLE", string(fleet.RoleStandalone)), "Federated fleet topology role (standalone, hub, or spoke).")
	fs.StringVar(&cfg.fleetHubURL, "fleet-hub-url", os.Getenv("FABER_FLEET_HUB_URL"), "Remote Fleet Hub base URL when --fleet-role=spoke.")
	fs.StringVar(&cfg.fleetClusterID, "fleet-cluster-id", os.Getenv("FABER_FLEET_CLUSTER_ID"), "Unique spoke cluster identifier when --fleet-role=spoke.")
	fs.StringVar(&cfg.fleetDisplayName, "fleet-display-name", os.Getenv("FABER_FLEET_DISPLAY_NAME"), "Optional human-friendly display name for this spoke cluster.")
	fs.StringVar(&cfg.fleetRegion, "fleet-region", os.Getenv("FABER_FLEET_REGION"), "Optional region label for this spoke cluster.")
	fs.DurationVar(&cfg.fleetSyncInterval, "fleet-sync-interval", 30*time.Second, "Spoke-to-Hub outbound sync interval when --fleet-role=spoke.")
	fs.IntVar(&cfg.retentionDays, "retention-days", controller.DefaultRetentionDays, "Retention period in days for terminal run data (0 disables pruning).")
	fs.DurationVar(&cfg.retentionInterval, "retention-interval", controller.DefaultRetentionInterval, "Interval for running background store retention pruning and compaction.")
	fs.BoolVar(&cfg.leaderElect, "leader-elect", false, "Enable leader election for controller manager (defaults to false for sqlite, true for postgres).")
	fs.StringVar(&cfg.leaderElectionID, "leader-election-id", defaultLeaderElectionID, "Leader election Lease lock name.")
	fs.StringVar(&cfg.leaderElectionNamespace, "leader-election-namespace", envOrDefault("FABER_LEADER_ELECTION_NAMESPACE", ""), "Optional namespace for the leader election Lease (defaults to pod namespace in-cluster).")
	fs.StringVar(&cfg.publicURL, "public-url", envOrDefault("FABER_PUBLIC_URL", notify.DefaultPublicURL), "External base URL used for run deep links in notifications.")
	fs.StringVar(&cfg.notifyWebhookURL, "notify-webhook-url", os.Getenv("FABER_NOTIFY_WEBHOOK_URL"), "Optional controller-level default JSON webhook URL for approval and circuit-breaker alerts.")
	fs.StringVar(&cfg.notifyMatrixHomeserver, "notify-matrix-homeserver", os.Getenv("FABER_NOTIFY_MATRIX_HOMESERVER"), "Optional controller-level default Matrix homeserver base URL.")
	fs.StringVar(&cfg.notifyMatrixRoom, "notify-matrix-room", os.Getenv("FABER_NOTIFY_MATRIX_ROOM"), "Optional controller-level default Matrix room ID.")
	fs.BoolVar(&cfg.attribution, "attribution", true, "Enable Co-authored-by commit trailers and PR footer attribution by default.")
	fs.StringVar(&cfg.attributionName, "attribution-name", forge.DefaultAttributionName, "Default Co-authored-by author name for automated commits.")
	fs.StringVar(&cfg.attributionEmail, "attribution-email", forge.DefaultAttributionEmail, "Default Co-authored-by email address for automated commits.")
	fs.BoolVar(&cfg.learningEnabled, "learning", envBoolOrDefault("FABER_LEARNING_ENABLED", true), "Enable closed-loop active learning signal capture and rules PR proposals (env FABER_LEARNING_ENABLED).")
	fs.DurationVar(&cfg.learningInterval, "learning-interval", learning.DefaultSweepInterval, "Interval for periodic active learning rules sweeps (0 disables background sweeps).")
	fs.BoolVar(&cfg.codeModeEnabled, "codemode-enabled", envBoolOrDefault("FABER_CODEMODE_ENABLED", true), "Enable embedded Starlark Code Mode (run_script + batch()) for read-only tools (env FABER_CODEMODE_ENABLED).")
	fs.BoolVar(&cfg.memoryEnabled, "memory-enabled", envBoolOrDefault("FABER_MEMORY_ENABLED", false), "Enable slim FTS5/tsvector operational memory with Gold/Silver/Bronze quarantine (env FABER_MEMORY_ENABLED).")
	var catalogSourceFlags stringSliceFlag
	fs.Var(&catalogSourceFlags, "catalog-source", "Repeatable external catalog source URL (oci://..., dir://..., or local directory path).")
	fs.DurationVar(&cfg.catalogRefreshInterval, "catalog-refresh-interval", envDurationOrDefault("FABER_CATALOG_REFRESH_INTERVAL", defaultCatalogRefreshInterval), "Cache TTL / refresh interval for configured catalog sources (env FABER_CATALOG_REFRESH_INTERVAL).")
	cfg.notifyMatrixAccessToken = strings.TrimSpace(os.Getenv("FABER_MATRIX_ACCESS_TOKEN"))
	cfg.notifyWebhookSecret = strings.TrimSpace(os.Getenv("FABER_NOTIFY_WEBHOOK_SECRET"))
	cfg.catalogToken = strings.TrimSpace(os.Getenv("FABER_CATALOG_TOKEN"))
	cfg.slackSigningSecret = strings.TrimSpace(os.Getenv("FABER_SLACK_SIGNING_SECRET"))
	cfg.slackBotToken = strings.TrimSpace(os.Getenv("FABER_SLACK_BOT_TOKEN"))
	if err := fs.Parse(args); err != nil {
		return config{}, err
	}
	cfg.webhookBindAddr = strings.TrimSpace(cfg.webhookBindAddr)
	cfg.attributionName = strings.TrimSpace(cfg.attributionName)
	if cfg.attributionName == "" {
		cfg.attributionName = forge.DefaultAttributionName
	}
	cfg.attributionEmail = strings.TrimSpace(cfg.attributionEmail)
	if cfg.attributionEmail == "" {
		cfg.attributionEmail = forge.DefaultAttributionEmail
	}
	if cfg.globalMaxCostUSD24h < 0 {
		return config{}, fmt.Errorf("--global-max-cost-usd-24h must be non-negative")
	}
	if cfg.namespaceMaxCostUSD24h < 0 {
		return config{}, fmt.Errorf("--namespace-max-cost-usd-24h must be non-negative")
	}
	authMode, err := ui.ParseAuthMode(rawAuthMode)
	if err != nil {
		return config{}, fmt.Errorf("--auth-mode: %w", err)
	}
	cfg.authMode = authMode
	cfg.oidcIssuerURL = strings.TrimSpace(cfg.oidcIssuerURL)
	cfg.oidcAudience = strings.TrimSpace(cfg.oidcAudience)
	cfg.oidcJWKSURL = strings.TrimSpace(cfg.oidcJWKSURL)
	cfg.oidcUsernameClaim = strings.TrimSpace(cfg.oidcUsernameClaim)
	if cfg.oidcUsernameClaim == "" {
		cfg.oidcUsernameClaim = "email"
	}
	cfg.oidcAllowedGroups = splitCSVFlag(rawOIDCAllowedGroups)
	cfg.oidcMutationGroups = splitCSVFlag(rawOIDCMutationGroups)
	cfg.trustedProxyUserHeader = strings.TrimSpace(cfg.trustedProxyUserHeader)
	cfg.trustedProxyGroupsHeader = strings.TrimSpace(cfg.trustedProxyGroupsHeader)
	cfg.watchNamespaces = trigger.NormalizeWatchNamespaces(splitCSVFlag(rawWatchNamespace))
	fleetRole, err := fleet.ParseRole(rawFleetRole)
	if err != nil {
		return config{}, fmt.Errorf("--fleet-role: %w", err)
	}
	cfg.fleetRole = fleetRole
	cfg.fleetHubURL = strings.TrimRight(strings.TrimSpace(cfg.fleetHubURL), "/")
	cfg.fleetClusterID = strings.TrimSpace(cfg.fleetClusterID)
	cfg.fleetDisplayName = strings.TrimSpace(cfg.fleetDisplayName)
	cfg.fleetRegion = strings.TrimSpace(cfg.fleetRegion)
	if cfg.fleetSyncInterval < 0 {
		return config{}, fmt.Errorf("--fleet-sync-interval must be non-negative")
	}
	rawFleetToken := strings.TrimSpace(os.Getenv("FABER_FLEET_TOKEN"))
	switch cfg.fleetRole {
	case fleet.RoleHub:
		shared, perCluster := parseFleetHubTokens(rawFleetToken)
		if len(shared) == 0 && len(perCluster) == 0 {
			return config{}, fmt.Errorf("FABER_FLEET_TOKEN is required when --fleet-role=hub")
		}
		cfg.fleetSharedTokens = shared
		cfg.fleetClusterTokens = perCluster
	case fleet.RoleSpoke:
		if parsed, err := url.Parse(cfg.fleetHubURL); err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
			return config{}, fmt.Errorf("--fleet-hub-url must be a valid http or https URL when --fleet-role=spoke")
		}
		if cfg.fleetClusterID == "" {
			return config{}, fmt.Errorf("--fleet-cluster-id is required when --fleet-role=spoke")
		}
		if rawFleetToken == "" {
			return config{}, fmt.Errorf("FABER_FLEET_TOKEN is required when --fleet-role=spoke")
		}
		if cfg.fleetSyncInterval == 0 {
			cfg.fleetSyncInterval = 30 * time.Second
		}
		cfg.fleetSpokeToken = rawFleetToken
	}
	if cfg.authMode == ui.AuthModeOIDC {
		if parsed, err := url.Parse(cfg.oidcIssuerURL); err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
			return config{}, fmt.Errorf("--oidc-issuer-url must be a valid http or https URL when --auth-mode=oidc")
		}
		if cfg.oidcAudience == "" {
			return config{}, fmt.Errorf("--oidc-audience is required when --auth-mode=oidc")
		}
		if cfg.oidcJWKSURL != "" {
			if parsed, err := url.Parse(cfg.oidcJWKSURL); err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
				return config{}, fmt.Errorf("--oidc-jwks-url must be a valid http or https URL")
			}
		}
	}
	cfg.auditLogPath = strings.TrimSpace(cfg.auditLogPath)
	if cfg.retentionDays < 0 {
		return config{}, fmt.Errorf("--retention-days must be non-negative")
	}
	if cfg.retentionInterval < 0 {
		return config{}, fmt.Errorf("--retention-interval must be non-negative")
	}
	if cfg.learningInterval < 0 {
		return config{}, fmt.Errorf("--learning-interval must be non-negative")
	}
	if cfg.catalogRefreshInterval < 0 {
		return config{}, fmt.Errorf("--catalog-refresh-interval must be non-negative")
	}
	if cfg.catalogRefreshInterval == 0 {
		cfg.catalogRefreshInterval = defaultCatalogRefreshInterval
	}
	if len(catalogSourceFlags) > 0 {
		cfg.catalogSources = append([]string(nil), catalogSourceFlags...)
	} else if envSources := splitCSVFlag(os.Getenv("FABER_CATALOG_SOURCES")); len(envSources) > 0 {
		cfg.catalogSources = envSources
	}
	if _, err := buildCatalogManager(cfg, nil); err != nil {
		return config{}, fmt.Errorf("--catalog-source: %w", err)
	}
	cfg.publicURL = strings.TrimRight(strings.TrimSpace(cfg.publicURL), "/")
	if cfg.publicURL == "" {
		cfg.publicURL = notify.DefaultPublicURL
	}
	if parsed, err := url.Parse(cfg.publicURL); err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return config{}, fmt.Errorf("--public-url must be a valid http or https URL")
	}
	cfg.notifyWebhookURL = strings.TrimSpace(cfg.notifyWebhookURL)
	cfg.notifyMatrixHomeserver = strings.TrimRight(strings.TrimSpace(cfg.notifyMatrixHomeserver), "/")
	cfg.notifyMatrixRoom = strings.TrimSpace(cfg.notifyMatrixRoom)
	matrixFields := 0
	if cfg.notifyMatrixHomeserver != "" {
		matrixFields++
	}
	if cfg.notifyMatrixRoom != "" {
		matrixFields++
	}
	if cfg.notifyMatrixAccessToken != "" {
		matrixFields++
	}
	if matrixFields > 0 && matrixFields < 3 {
		return config{}, fmt.Errorf("default Matrix notifications require --notify-matrix-homeserver, --notify-matrix-room and FABER_MATRIX_ACCESS_TOKEN together")
	}

	cfg.storeDriver = strings.ToLower(strings.TrimSpace(cfg.storeDriver))
	switch cfg.storeDriver {
	case store.DriverSQLite:
	case store.DriverPostgres:
		if strings.TrimSpace(cfg.postgresDSN) == "" {
			return config{}, fmt.Errorf("postgres DSN is required when --store-driver=%s (set --postgres-dsn or FABER_POSTGRES_DSN)", store.DriverPostgres)
		}
	default:
		return config{}, fmt.Errorf("unsupported --store-driver %q (expected %q or %q)", cfg.storeDriver, store.DriverSQLite, store.DriverPostgres)
	}

	leaderElectExplicit := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "leader-elect" {
			leaderElectExplicit = true
		}
	})
	if !leaderElectExplicit && cfg.storeDriver == store.DriverPostgres {
		cfg.leaderElect = true
	}

	return cfg, nil
}

func newManagerOptions(cfg config) ctrl.Options {
	opts := ctrl.Options{
		Scheme:                  scheme,
		HealthProbeBindAddress:  cfg.healthProbeAddr,
		Metrics:                 metricsserver.Options{BindAddress: cfg.metricsAddr},
		LeaderElection:          cfg.leaderElect,
		LeaderElectionID:        cfg.leaderElectionID,
		LeaderElectionNamespace: cfg.leaderElectionNamespace,
		Client: client.Options{
			Cache: &client.CacheOptions{
				// Never start cluster-wide informers for Secrets or ConfigMaps:
				// least-privilege RBAC scopes reads strictly to the faber namespace,
				// so bypass the manager cache and issue direct namespaced GETs.
				DisableFor: []client.Object{
					&corev1.Secret{},
					&corev1.ConfigMap{},
				},
			},
		},
	}
	if len(cfg.watchNamespaces) > 0 {
		nsMap := make(map[string]cache.Config, len(cfg.watchNamespaces))
		for _, ns := range cfg.watchNamespaces {
			nsMap[ns] = cache.Config{}
		}
		opts.Cache = cache.Options{
			DefaultNamespaces: nsMap,
		}
	}
	return opts
}

func envOrDefault(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func buildCodeModeConfig(enabled bool) *runner.CodeModeConfig {
	cfg := runner.DefaultCodeModeConfig()
	cfg.Enabled = enabled
	return &cfg
}

func envBoolOrDefault(key string, fallback bool) bool {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback
	}
	parsed, err := strconv.ParseBool(raw)
	if err != nil {
		return fallback
	}
	return parsed
}

func envDurationOrDefault(key string, fallback time.Duration) time.Duration {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback
	}
	parsed, err := time.ParseDuration(raw)
	if err != nil {
		return fallback
	}
	return parsed
}

type stringSliceFlag []string

func (s *stringSliceFlag) String() string {
	return strings.Join(*s, ",")
}

func (s *stringSliceFlag) Set(value string) error {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return fmt.Errorf("value must not be empty")
	}
	*s = append(*s, trimmed)
	return nil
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

func buildCatalogManager(cfg config, metrics *observability.Metrics) (*catalog.CatalogManager, error) {
	auth := parseCatalogRegistryAuth(cfg.catalogToken)
	sources := make([]catalog.SourceConfig, 0, len(cfg.catalogSources))
	for _, rawURL := range cfg.catalogSources {
		sources = append(sources, catalog.SourceConfig{
			URL:  rawURL,
			Auth: auth,
		})
	}
	return catalog.NewCatalogManager(catalog.ManagerOptions{
		Sources:  sources,
		CacheTTL: cfg.catalogRefreshInterval,
		OCIOptions: catalog.OCIOptions{
			Auth: auth,
		},
		Metrics: metrics,
	})
}

func splitCSVFlag(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	var out []string
	for _, part := range strings.Split(raw, ",") {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func parseFleetHubTokens(raw string) ([]string, map[string]string) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	var shared []string
	var perCluster map[string]string
	entries := strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == '\n' || r == '\r'
	})
	for _, entry := range entries {
		trimmed := strings.TrimSpace(entry)
		if trimmed == "" {
			continue
		}
		if cid, tok, ok := strings.Cut(trimmed, "="); ok {
			cid = strings.TrimSpace(cid)
			tok = strings.TrimSpace(tok)
			if cid != "" && tok != "" {
				if perCluster == nil {
					perCluster = make(map[string]string)
				}
				perCluster[cid] = tok
			}
			continue
		}
		shared = append(shared, trimmed)
	}
	return shared, perCluster
}
