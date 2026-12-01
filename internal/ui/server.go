// Package ui serves the faber HTTP JSON API, live SSE event stream and
// embedded web interface.
package ui

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	faberv1alpha1 "github.com/faberops/faber/api/v1alpha1"
	"github.com/faberops/faber/internal/catalog"
	"github.com/faberops/faber/internal/observability"
	"github.com/faberops/faber/internal/operator/fleet"
	"github.com/faberops/faber/internal/operator/learning"
	"github.com/faberops/faber/internal/operator/presets"
	"github.com/faberops/faber/internal/operator/trigger"
	"github.com/faberops/faber/internal/store"
)

const sseKeepaliveInterval = 15 * time.Second

// RunCanceller cancels an active remediation run by its store run ID.
type RunCanceller interface {
	Cancel(runID string) bool
}

// LearningProposer distills unconsumed active learning signals into a repository
// rules pull request. *learning.Service implements this interface.
type LearningProposer interface {
	Enabled() bool
	ProposeForRepository(ctx context.Context, req learning.ProposeRequest) (*learning.ProposeResult, error)
}

// LearningResponse is returned by GET /api/v1/learning.
type LearningResponse struct {
	Enabled   bool                     `json:"enabled"`
	Signals   []store.LearningSignal   `json:"signals"`
	Proposals []store.LearningProposal `json:"proposals"`
}

// LearningProposeRequest is the JSON payload accepted by POST /api/v1/learning/propose.
type LearningProposeRequest struct {
	Namespace string `json:"namespace,omitempty"`
	Repo      string `json:"repo"`
	Force     bool   `json:"force,omitempty"`
}

// ServerConfig configures the faber HTTP API, webhook and embedded GUI server.
type ServerConfig struct {
	BindAddress      string
	Version          string
	PublicURL        string
	Store            store.Store
	K8sReader        client.Reader
	K8sClient        client.Client
	Canceller        RunCanceller
	CEL              *trigger.CELEvaluator
	Metrics          *observability.Metrics
	Audit            *observability.AuditLogger
	Auth             AuthConfig
	WatchNamespaces  []string
	WebhookHandler   http.Handler
	WebhookDedicated bool
	UIDisabled       bool
	UIReadOnly       bool
	LearningEnabled  bool
	LearningProposer LearningProposer
	FleetRole        fleet.Role
	FleetHub         *fleet.HubService
	CatalogManager   *catalog.CatalogManager
	CatalogSources   []string
	WebFS            fs.FS
	Now              func() time.Time
	Logger           *slog.Logger
}

// EffectiveNotificationView is the safe, read-only API representation of a
// resolved outbound notification target with secret references redacted and
// no secret values exposed.
type EffectiveNotificationView struct {
	Name         string                               `json:"name"`
	Type         faberv1alpha1.NotificationTargetType `json:"type"`
	URL          string                               `json:"url,omitempty"`
	RoomID       string                               `json:"roomId,omitempty"`
	AuthMode     faberv1alpha1.WebhookAuthMode        `json:"authMode,omitempty"`
	HasSecretRef bool                                 `json:"hasSecretRef,omitempty"`
	Events       []faberv1alpha1.NotificationEvent    `json:"events,omitempty"`
}

// PolicyView is the read-only API representation of a MaintenancePolicy CR.
type PolicyView struct {
	Name                   string                                `json:"name"`
	Namespace              string                                `json:"namespace"`
	CreationTimestamp      metav1.Time                           `json:"creationTimestamp"`
	EffectiveModel         *faberv1alpha1.ResolvedModel          `json:"effectiveModel,omitempty"`
	EffectiveLimits        *faberv1alpha1.RunLimits              `json:"effectiveLimits,omitempty"`
	EffectiveTools         *faberv1alpha1.ResolvedTools          `json:"effectiveTools,omitempty"`
	EffectiveRoutes        []faberv1alpha1.RouteRule             `json:"effectiveRoutes,omitempty"`
	EffectiveTriggers      []faberv1alpha1.TriggerSpec           `json:"effectiveTriggers,omitempty"`
	EffectiveNotifications []EffectiveNotificationView           `json:"effectiveNotifications,omitempty"`
	Spec                   faberv1alpha1.MaintenancePolicySpec   `json:"spec"`
	Status                 faberv1alpha1.MaintenancePolicyStatus `json:"status"`
}

// ModelProfileView is the read-only API representation of a ModelProfile CR.
type ModelProfileView struct {
	Name              string                           `json:"name"`
	Namespace         string                           `json:"namespace"`
	Default           bool                             `json:"default"`
	CreationTimestamp metav1.Time                      `json:"creationTimestamp"`
	Spec              faberv1alpha1.ModelProfileSpec   `json:"spec"`
	Status            faberv1alpha1.ModelProfileStatus `json:"status"`
}

// ToolProfileView is the read-only API representation of a ToolProfile CR.
type ToolProfileView struct {
	Name              string                          `json:"name"`
	Namespace         string                          `json:"namespace"`
	Default           bool                            `json:"default"`
	CreationTimestamp metav1.Time                     `json:"creationTimestamp"`
	Spec              faberv1alpha1.ToolProfileSpec   `json:"spec"`
	Status            faberv1alpha1.ToolProfileStatus `json:"status"`
}

// NotificationProfileView is the read-only API representation of a NotificationProfile CR.
type NotificationProfileView struct {
	Name              string                                  `json:"name"`
	Namespace         string                                  `json:"namespace"`
	Default           bool                                    `json:"default"`
	CreationTimestamp metav1.Time                             `json:"creationTimestamp"`
	Spec              faberv1alpha1.NotificationProfileSpec   `json:"spec"`
	Status            faberv1alpha1.NotificationProfileStatus `json:"status"`
}

// PolicyTemplateView is the read-only API representation of a PolicyTemplate CR.
type PolicyTemplateView struct {
	Name              string                             `json:"name"`
	Namespace         string                             `json:"namespace"`
	CreationTimestamp metav1.Time                        `json:"creationTimestamp"`
	Spec              faberv1alpha1.PolicyTemplateSpec   `json:"spec"`
	Status            faberv1alpha1.PolicyTemplateStatus `json:"status"`
}

// ActionProfileView is the read-only API representation of an ActionProfile CR.
type ActionProfileView struct {
	Name              string                            `json:"name"`
	Namespace         string                            `json:"namespace"`
	Default           bool                              `json:"default"`
	TrustMode         faberv1alpha1.TrustMode           `json:"trustMode"`
	TrustStreak       int32                             `json:"trustStreak"`
	DemotedAt         *metav1.Time                      `json:"demotedAt,omitempty"`
	Ready             bool                              `json:"ready"`
	CreationTimestamp metav1.Time                       `json:"creationTimestamp"`
	Spec              faberv1alpha1.ActionProfileSpec   `json:"spec"`
	Status            faberv1alpha1.ActionProfileStatus `json:"status"`
}

// SystemPauseRequest is the JSON payload accepted by POST /api/v1/system/pause.
type SystemPauseRequest struct {
	Paused bool   `json:"paused"`
	Reason string `json:"reason,omitempty"`
}

// RepositoryView is the read-only API representation of a GitOpsRepository CR.
type RepositoryView struct {
	Name               string                               `json:"name"`
	Namespace          string                               `json:"namespace"`
	CreationTimestamp  metav1.Time                          `json:"creationTimestamp"`
	EffectiveDenyPaths []string                             `json:"effectiveDenyPaths"`
	Forge              faberv1alpha1.ResolvedForge          `json:"forge"`
	Spec               faberv1alpha1.GitOpsRepositorySpec   `json:"spec"`
	Status             faberv1alpha1.GitOpsRepositoryStatus `json:"status"`
}

// Server serves /api/v1/* REST and SSE endpoints, optional /webhooks/* trigger
// endpoints, the embedded web SPA and implements controller-runtime's
// manager.Runnable interface.
type Server struct {
	bindAddress       string
	version           string
	publicURL         string
	store             store.Store
	k8sReader         client.Reader
	k8sClient         client.Client
	canceller         RunCanceller
	cel               *trigger.CELEvaluator
	metrics           *observability.Metrics
	audit             *observability.AuditLogger
	auth              *authController
	authorizer        *Authorizer
	fleetRole         fleet.Role
	fleetHub          *fleet.HubService
	catalogManager    *catalog.CatalogManager
	catalogSources    []string
	watchNamespaces   []string
	watchNamespaceSet map[string]struct{}
	webhookHandler    http.Handler
	webhookDedicated  bool
	uiDisabled        bool
	uiReadOnly        bool
	learningEnabled   bool
	learningProposer  LearningProposer
	webFS             fs.FS
	now               func() time.Time
	logger            *slog.Logger
	mux               *http.ServeMux
	handler           http.Handler
}

// NewServer creates a new HTTP API and embedded GUI server backed by Store.
func NewServer(cfg ServerConfig) (*Server, error) {
	if cfg.Store == nil {
		return nil, errors.New("ui: store is required")
	}
	addr := cfg.BindAddress
	if addr == "" {
		addr = ":8080"
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	webFS := cfg.WebFS
	if !cfg.UIDisabled && webFS == nil {
		var err error
		webFS, err = defaultWebFS()
		if err != nil {
			return nil, fmt.Errorf("ui: load embedded web assets: %w", err)
		}
	}
	reader := cfg.K8sReader
	if reader == nil && cfg.K8sClient != nil {
		reader = cfg.K8sClient
	}
	celEval := cfg.CEL
	if celEval == nil {
		var err error
		celEval, err = trigger.NewCELEvaluator()
		if err != nil {
			return nil, fmt.Errorf("ui: init cel evaluator: %w", err)
		}
	}

	authCfg := cfg.Auth
	if authCfg.Logger == nil {
		authCfg.Logger = logger
	}
	if authCfg.Now == nil && cfg.Now != nil {
		authCfg.Now = cfg.Now
	}
	authCtrl, err := newAuthController(authCfg)
	if err != nil {
		return nil, err
	}

	watched := trigger.NormalizeWatchNamespaces(cfg.WatchNamespaces)
	var watchedSet map[string]struct{}
	if len(watched) > 0 {
		watchedSet = make(map[string]struct{}, len(watched))
		for _, ns := range watched {
			watchedSet[ns] = struct{}{}
		}
	}

	learningEnabled := cfg.LearningEnabled || (cfg.LearningProposer != nil && cfg.LearningProposer.Enabled())
	fleetRole := cfg.FleetRole
	if fleetRole == "" {
		fleetRole = fleet.RoleStandalone
	}

	catalogMgr := cfg.CatalogManager
	if catalogMgr == nil {
		var err error
		catalogMgr, err = catalog.NewCatalogManager(catalog.ManagerOptions{
			Metrics: cfg.Metrics,
			Now:     nowFn,
		})
		if err != nil {
			return nil, fmt.Errorf("ui: init default catalog manager: %w", err)
		}
	}
	catalogSources := normalizeCatalogSourceURLs(cfg.CatalogSources, catalogMgr)

	s := &Server{
		bindAddress:       addr,
		version:           cfg.Version,
		publicURL:         strings.TrimRight(strings.TrimSpace(cfg.PublicURL), "/"),
		store:             cfg.Store,
		k8sReader:         reader,
		k8sClient:         cfg.K8sClient,
		canceller:         cfg.Canceller,
		cel:               celEval,
		metrics:           cfg.Metrics,
		audit:             cfg.Audit,
		auth:              authCtrl,
		authorizer:        NewAuthorizer(reader, cfg.Metrics, cfg.Audit, logger),
		fleetRole:         fleetRole,
		fleetHub:          cfg.FleetHub,
		catalogManager:    catalogMgr,
		catalogSources:    catalogSources,
		watchNamespaces:   watched,
		watchNamespaceSet: watchedSet,
		webhookHandler:    cfg.WebhookHandler,
		webhookDedicated:  cfg.WebhookDedicated,
		uiDisabled:        cfg.UIDisabled,
		uiReadOnly:        cfg.UIReadOnly,
		learningEnabled:   learningEnabled,
		learningProposer:  cfg.LearningProposer,
		webFS:             webFS,
		now:               nowFn,
		logger:            logger,
		mux:               http.NewServeMux(),
	}
	s.registerRoutes()
	s.handler = s.uiReadOnlyMiddleware(s.auth.middleware(s.mux))
	return s, nil
}

func (s *Server) uiReadOnlyMiddleware(next http.Handler) http.Handler {
	if !s.uiReadOnly {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isMutatingHTTPMethod(r.Method) && !isPureReadOnlyPostEndpoint(r) && strings.EqualFold(strings.TrimSpace(r.Header.Get(HeaderFaberOrigin)), string(faberv1alpha1.TriggerOriginUI)) {
			s.writeJSON(w, http.StatusForbidden, map[string]string{
				"error": "UI is running in read-only mode, use faberctl or CRDs for mutations",
			})
			return
		}
		next.ServeHTTP(w, r)
	})
}

var _ manager.LeaderElectionRunnable = (*Server)(nil)

// NeedLeaderElection returns false so the HTTP API, embedded web GUI, webhooks
// and live SSE endpoints continue serving on every replica when leader election
// is enabled for HA deployments.
func (s *Server) NeedLeaderElection() bool {
	return false
}

// Handler returns the HTTP handler for testing or embedding.
func (s *Server) Handler() http.Handler {
	return s.handler
}

// Start runs the HTTP server until ctx is cancelled, then performs a graceful shutdown.
func (s *Server) Start(ctx context.Context) error {
	srv := &http.Server{
		Addr:              s.bindAddress,
		Handler:           s.handler,
		ReadHeaderTimeout: 10 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		s.logger.Info("starting HTTP API and GUI server", slog.String("addr", s.bindAddress))
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
			return
		}
		errCh <- nil
	}()

	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			return fmt.Errorf("ui: shutdown http server: %w", err)
		}
		return <-errCh
	}
}

func (s *Server) registerRoutes() {
	s.mux.HandleFunc("GET /api/v1/health", s.handleHealth)
	s.mux.HandleFunc("GET /api/v1/whoami", s.handleWhoAmI)
	s.mux.HandleFunc("GET /api/v1/audit", s.handleAudit)
	s.mux.HandleFunc("GET /api/v1/overview", s.handleOverview)
	s.mux.HandleFunc("GET /api/v1/runs", s.handleListRuns)
	s.mux.HandleFunc("GET /api/v1/runs/{id}", s.handleGetRun)
	s.mux.HandleFunc("POST /api/v1/runs/{id}/cancel", s.handleCancelRun)
	s.mux.HandleFunc("POST /api/v1/runs/{id}/approve", s.handleApproveRun)
	s.mux.HandleFunc("POST /api/v1/runs/{id}/reject", s.handleRejectRun)
	s.mux.HandleFunc("GET /api/v1/artifacts/{id}", s.handleGetArtifact)
	s.mux.HandleFunc("GET /api/v1/policies", s.handleListPolicies)
	s.mux.HandleFunc("GET /api/v1/presets", s.handleListPresets)
	s.mux.HandleFunc("GET /api/v1/catalog", s.handleListCatalog)
	s.mux.HandleFunc("GET /api/v1/catalog/{category}/{name}", s.handleGetCatalogPack)
	s.mux.HandleFunc("POST /api/v1/catalog/render", s.handleRenderCatalogPack)
	s.mux.HandleFunc("POST /api/v1/policies/{name}/runs", s.handleTriggerPolicyRun)
	s.mux.HandleFunc("POST /api/v1/policies/{namespace}/{name}/run", s.handleTriggerPolicyRun)
	s.mux.HandleFunc("GET /api/v1/clusters", s.handleListClusters)
	s.mux.HandleFunc("POST /api/v1/fleet/ingest", s.handleFleetIngest)
	s.mux.HandleFunc("POST /api/v1/fleet/commands/{id}/ack", s.handleFleetCommandAck)
	s.mux.HandleFunc("GET /api/v1/fleet/clusters", s.handleFleetListClusters)
	s.mux.HandleFunc("GET /api/v1/fleet/runs", s.handleFleetListRuns)
	s.mux.HandleFunc("POST /api/v1/fleet/clusters/{clusterId}/runs/{runId}/approve", s.handleFleetApproveRun)
	s.mux.HandleFunc("POST /api/v1/fleet/clusters/{clusterId}/runs/{runId}/reject", s.handleFleetRejectRun)
	s.mux.HandleFunc("GET /api/v1/repositories", s.handleListRepositories)
	s.mux.HandleFunc("GET /api/v1/modelprofiles", s.handleListModelProfiles)
	s.mux.HandleFunc("GET /api/v1/toolprofiles", s.handleListToolProfiles)
	s.mux.HandleFunc("GET /api/v1/notificationprofiles", s.handleListNotificationProfiles)
	s.mux.HandleFunc("GET /api/v1/actionprofiles", s.handleListActionProfiles)
	s.mux.HandleFunc("GET /api/v1/policytemplates", s.handleListPolicyTemplates)
	s.mux.HandleFunc("GET /api/v1/scorecard", s.handleScorecard)
	s.mux.HandleFunc("GET /api/v1/learning", s.handleGetLearning)
	s.mux.HandleFunc("POST /api/v1/learning/propose", s.handleProposeLearning)
	s.mux.HandleFunc("GET /api/v1/system/pause", s.handleGetSystemPause)
	s.mux.HandleFunc("POST /api/v1/system/pause", s.handleSetSystemPause)
	s.mux.HandleFunc("GET /api/v1/events", s.handleEventsSSE)
	s.mux.HandleFunc("/api/", s.handleAPINotFound)

	s.mux.HandleFunc("POST /v1/invoke/{policy}", s.handleInvokePolicy)
	s.mux.HandleFunc("/v1/", s.handleAPINotFound)

	s.mux.HandleFunc("GET /openapi.json", s.handleOpenAPI)

	s.mux.HandleFunc("POST /mcp", s.handleMCP)
	s.mux.HandleFunc("/mcp", s.handleMCPMethodNotAllowed)

	if !s.webhookDedicated && s.webhookHandler != nil {
		s.mux.Handle("/webhooks/", s.webhookHandler)
	} else {
		s.mux.HandleFunc("/webhooks/", s.handleAPINotFound)
	}

	if !s.uiDisabled && s.webFS != nil {
		s.mux.Handle("/", newSPAHandler(s.webFS))
	} else {
		s.mux.HandleFunc("/", s.handleAPINotFound)
	}
}

func (s *Server) handleAPINotFound(w http.ResponseWriter, _ *http.Request) {
	s.writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	if err := s.store.Ping(r.Context()); err != nil {
		s.writeJSON(w, http.StatusServiceUnavailable, map[string]any{
			"status":  "degraded",
			"error":   err.Error(),
			"version": s.version,
		})
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]any{
		"status":  "ok",
		"version": s.version,
	})
}

func (s *Server) watchNamespacesCopy() []string {
	if len(s.watchNamespaces) == 0 {
		return []string{}
	}
	out := make([]string, len(s.watchNamespaces))
	copy(out, s.watchNamespaces)
	return out
}

func (s *Server) catalogSourcesCopy() []string {
	if len(s.catalogSources) == 0 {
		return []string{}
	}
	out := make([]string, len(s.catalogSources))
	copy(out, s.catalogSources)
	return out
}

func normalizeCatalogSourceURLs(configured []string, mgr *catalog.CatalogManager) []string {
	var out []string
	for _, raw := range configured {
		if trimmed := strings.TrimSpace(raw); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	if len(out) > 0 || mgr == nil {
		return out
	}
	for _, src := range mgr.Sources() {
		if src.Kind != catalog.SourceKindEmbedded && strings.TrimSpace(src.URL) != "" {
			out = append(out, src.URL)
		}
	}
	return out
}

func (s *Server) isWatchedNamespace(ns string) bool {
	if len(s.watchNamespaces) == 0 {
		return true
	}
	_, ok := s.watchNamespaceSet[ns]
	return ok
}

// authorizeAndResolveListNamespaces checks read authorization for a list endpoint
// and returns the concrete namespaces to query. When watchNamespaces is empty
// (cluster-wide), returns []string{requestedNS} (where "" means cluster-wide).
// When watchNamespaces is configured, it never returns "" so callers never issue
// cluster-scoped List calls or cluster-scoped k8s SubjectAccessReviews.
func (s *Server) authorizeAndResolveListNamespaces(ctx context.Context, resource, requestedNS string) ([]string, int, string) {
	if len(s.watchNamespaces) == 0 {
		if code, msg := s.auth.authorizeRead(ctx, "list", resource, requestedNS, ""); code != 0 {
			return nil, code, msg
		}
		return []string{requestedNS}, 0, ""
	}
	if requestedNS != "" {
		if code, msg := s.auth.authorizeRead(ctx, "list", resource, requestedNS, ""); code != 0 {
			return nil, code, msg
		}
		if !s.isWatchedNamespace(requestedNS) {
			return nil, 0, ""
		}
		return []string{requestedNS}, 0, ""
	}
	if s.auth == nil || s.auth.mode != AuthModeK8s {
		if code, msg := s.auth.authorizeRead(ctx, "list", resource, "", ""); code != 0 {
			return nil, code, msg
		}
		return s.watchNamespaces, 0, ""
	}
	allowed := make([]string, 0, len(s.watchNamespaces))
	lastCode := http.StatusForbidden
	lastMsg := "forbidden"
	for _, ns := range s.watchNamespaces {
		code, msg := s.auth.authorizeRead(ctx, "list", resource, ns, "")
		if code == 0 {
			allowed = append(allowed, ns)
		} else {
			lastCode = code
			lastMsg = msg
		}
	}
	if len(allowed) == 0 {
		return nil, lastCode, lastMsg
	}
	return allowed, 0, ""
}

func listOptionsForNamespace(ns string) []client.ListOption {
	if ns == "" {
		return nil
	}
	return []client.ListOption{client.InNamespace(ns)}
}

func (s *Server) handleWhoAmI(w http.ResponseWriter, r *http.Request) {
	mode := AuthModeNone
	trustedProxy := false
	if s.auth != nil {
		mode = s.auth.mode
		trustedProxy = s.auth.hasTrustedProxy()
	}
	watchNS := s.watchNamespacesCopy()
	catalogSources := s.catalogSourcesCopy()
	fleetRole := string(s.fleetRole)
	if fleetRole == "" {
		fleetRole = string(fleet.RoleStandalone)
	}
	if mode == AuthModeNone && !trustedProxy {
		s.writeJSON(w, http.StatusOK, WhoAmIResponse{
			AuthMode:         AuthModeNone,
			Authenticated:    false,
			TrustedProxy:     false,
			FleetRole:        fleetRole,
			WatchNamespaces:  watchNS,
			CatalogSources:   catalogSources,
			UIEnabled:        !s.uiDisabled,
			UIReadOnly:       s.uiReadOnly,
			WebhookDedicated: s.webhookDedicated,
			LearningEnabled:  s.learningEnabled,
		})
		return
	}
	principal, ok := PrincipalFromContext(r.Context())
	if !ok || principal.Subject == "" {
		s.writeJSON(w, http.StatusOK, WhoAmIResponse{
			AuthMode:         mode,
			Authenticated:    false,
			TrustedProxy:     trustedProxy,
			FleetRole:        fleetRole,
			WatchNamespaces:  watchNS,
			CatalogSources:   catalogSources,
			UIEnabled:        !s.uiDisabled,
			UIReadOnly:       s.uiReadOnly,
			WebhookDedicated: s.webhookDedicated,
			LearningEnabled:  s.learningEnabled,
		})
		return
	}
	s.writeJSON(w, http.StatusOK, WhoAmIResponse{
		AuthMode:         principal.AuthMode,
		Authenticated:    true,
		TrustedProxy:     trustedProxy,
		FleetRole:        fleetRole,
		Subject:          principal.Subject,
		Groups:           principal.Groups,
		WatchNamespaces:  watchNS,
		CatalogSources:   catalogSources,
		UIEnabled:        !s.uiDisabled,
		UIReadOnly:       s.uiReadOnly,
		WebhookDedicated: s.webhookDedicated,
		LearningEnabled:  s.learningEnabled,
	})
}

func (s *Server) handleAudit(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	ns := strings.TrimSpace(q.Get("namespace"))
	if code, msg := s.auth.authorizeRead(r.Context(), "list", "remediationruns", ns, ""); code != 0 {
		s.writeJSON(w, code, map[string]string{"error": msg})
		return
	}
	query := observability.AuditQuery{
		Policy:    strings.TrimSpace(q.Get("policy")),
		Namespace: ns,
		EventType: strings.TrimSpace(q.Get("eventType")),
	}
	if rawSince := strings.TrimSpace(q.Get("since")); rawSince != "" {
		since, err := parseSinceParam(rawSince, s.now().UTC())
		if err != nil {
			s.writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid since query parameter"})
			return
		}
		query.Since = since
	}
	if rawLimit := strings.TrimSpace(q.Get("limit")); rawLimit != "" {
		limit, err := strconv.Atoi(rawLimit)
		if err != nil || limit < 1 || limit > 5000 {
			s.writeJSON(w, http.StatusBadRequest, map[string]string{"error": "limit must be between 1 and 5000"})
			return
		}
		query.Limit = limit
	}
	format := strings.ToLower(strings.TrimSpace(q.Get("format")))
	if format != "" && format != "json" && format != "jsonl" {
		s.writeJSON(w, http.StatusBadRequest, map[string]string{"error": "format must be json or jsonl"})
		return
	}

	events, err := s.audit.Query(query)
	if err != nil {
		s.logger.Error("query audit log failed", slog.Any("error", err))
		s.writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to query audit log"})
		return
	}
	if events == nil {
		events = []observability.AuditEvent{}
	}

	wantJSONL := format == "jsonl" || strings.Contains(strings.ToLower(r.Header.Get("Accept")), "application/x-ndjson")
	if wantJSONL {
		w.Header().Set("Content-Type", "application/x-ndjson")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.WriteHeader(http.StatusOK)
		enc := json.NewEncoder(w)
		for i := range events {
			if err := enc.Encode(events[i]); err != nil {
				s.logger.Warn("encode audit jsonl line failed", slog.Any("error", err))
				return
			}
		}
		return
	}

	s.writeJSON(w, http.StatusOK, map[string]any{
		"items": events,
		"count": len(events),
	})
}

func (s *Server) handleOverview(w http.ResponseWriter, r *http.Request) {
	targetNS, code, msg := s.authorizeAndResolveListNamespaces(r.Context(), "remediationruns", "")
	if code != 0 {
		s.writeJSON(w, code, map[string]string{"error": msg})
		return
	}
	stats, err := s.store.GetOverviewStats(r.Context(), s.now().UTC())
	if err != nil {
		s.logger.Error("compute overview stats failed", slog.Any("error", err))
		s.writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to compute overview"})
		return
	}

	s.mergeMetricDenials(stats)
	s.mergeConfiguredPolicies(r.Context(), stats, targetNS)

	s.writeJSON(w, http.StatusOK, stats)
}

func (s *Server) mergeMetricDenials(stats *store.OverviewStats) {
	if s.metrics == nil || s.metrics.PolicyDenialsTotal == nil || stats == nil {
		return
	}
	ch := make(chan prometheus.Metric, 64)
	go func() {
		s.metrics.PolicyDenialsTotal.Collect(ch)
		close(ch)
	}()

	byReason := map[string]int{}
	byPolicy := map[string]int{}
	for m := range ch {
		var pb dto.Metric
		if err := m.Write(&pb); err != nil {
			continue
		}
		if pb.Counter == nil {
			continue
		}
		val := int(pb.Counter.GetValue())
		if val <= 0 {
			continue
		}
		var policyName, reason string
		for _, lp := range pb.Label {
			switch lp.GetName() {
			case "policy":
				policyName = lp.GetValue()
			case "reason":
				reason = lp.GetValue()
			}
		}
		if reason == "" {
			reason = "unknown"
		}
		byReason[reason] += val
		if policyName != "" {
			byPolicy[policyName] += val
		}
	}

	if len(byReason) == 0 {
		return
	}
	if stats.PolicyDenials == nil {
		stats.PolicyDenials = map[string]int{}
	}
	for reason, count := range byReason {
		if count > stats.PolicyDenials[reason] {
			stats.PolicyDenials[reason] = count
		}
	}
	total := 0
	for _, count := range stats.PolicyDenials {
		total += count
	}
	stats.PolicyDenialsTotal = total

	policyIndex := make(map[string]int, len(stats.Policies))
	for i := range stats.Policies {
		policyIndex[stats.Policies[i].PolicyName] = i
	}
	for policyName, count := range byPolicy {
		if idx, ok := policyIndex[policyName]; ok {
			if count > stats.Policies[idx].PolicyDenials {
				stats.Policies[idx].PolicyDenials = count
			}
		} else {
			stats.Policies = append(stats.Policies, store.PolicySummary{
				PolicyName:    policyName,
				PolicyDenials: count,
			})
		}
	}
	sort.Slice(stats.Policies, func(i, j int) bool {
		return stats.Policies[i].PolicyName < stats.Policies[j].PolicyName
	})
}

func (s *Server) mergeConfiguredPolicies(ctx context.Context, stats *store.OverviewStats, targetNamespaces []string) {
	if s.k8sReader == nil || stats == nil {
		return
	}
	var items []faberv1alpha1.MaintenancePolicy
	for _, ns := range targetNamespaces {
		var list faberv1alpha1.MaintenancePolicyList
		if err := s.k8sReader.List(ctx, &list, listOptionsForNamespace(ns)...); err != nil {
			s.logger.Warn("list MaintenancePolicies for overview failed", slog.String("namespace", ns), slog.Any("error", err))
			return
		}
		items = append(items, list.Items...)
	}
	configuredTrue := true
	configuredFalse := false
	known := make(map[string]int, len(stats.Policies))
	for i := range stats.Policies {
		stats.Policies[i].Configured = &configuredFalse
		known[stats.Policies[i].PolicyName] = i
	}
	for i := range items {
		item := &items[i]
		if idx, ok := known[item.Name]; ok {
			stats.Policies[idx].Configured = &configuredTrue
			stats.Policies[idx].Suspended = item.Spec.Suspended
			if stats.Policies[idx].RepoName == "" {
				stats.Policies[idx].RepoName = item.Spec.RepositoryRef.Name
			}
			continue
		}
		stats.Policies = append(stats.Policies, store.PolicySummary{
			PolicyName: item.Name,
			RepoName:   item.Spec.RepositoryRef.Name,
			Configured: &configuredTrue,
			Suspended:  item.Spec.Suspended,
		})
	}
	sort.Slice(stats.Policies, func(i, j int) bool {
		return stats.Policies[i].PolicyName < stats.Policies[j].PolicyName
	})
}

func (s *Server) handleListRuns(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	ns := strings.TrimSpace(q.Get("namespace"))
	targetNS, code, msg := s.authorizeAndResolveListNamespaces(r.Context(), "remediationruns", ns)
	if code != 0 {
		s.writeJSON(w, code, map[string]string{"error": msg})
		return
	}
	filter := store.RunFilter{
		PolicyName: q.Get("policy"),
		Phase:      q.Get("phase"),
		DedupeKey:  q.Get("dedupeKey"),
		PRState:    q.Get("prState"),
	}
	if len(s.watchNamespaces) > 0 {
		if len(targetNS) == 0 {
			s.writeJSON(w, http.StatusOK, map[string]any{
				"items": []store.Run{},
				"count": 0,
			})
			return
		}
		filter.Namespaces = targetNS
	} else if ns != "" {
		filter.Namespaces = []string{ns}
	}
	if rawTier := q.Get("tier"); rawTier != "" {
		tier, err := strconv.Atoi(rawTier)
		if err != nil {
			s.writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid tier query parameter"})
			return
		}
		filter.Tier = &tier
	}
	if rawSince := q.Get("since"); rawSince != "" {
		since, err := parseSinceParam(rawSince, s.now().UTC())
		if err != nil {
			s.writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid since query parameter"})
			return
		}
		filter.Since = &since
	}
	if rawLimit := q.Get("limit"); rawLimit != "" {
		limit, err := strconv.Atoi(rawLimit)
		if err != nil || limit < 1 || limit > 500 {
			s.writeJSON(w, http.StatusBadRequest, map[string]string{"error": "limit must be between 1 and 500"})
			return
		}
		filter.Limit = limit
	}
	if rawOffset := q.Get("offset"); rawOffset != "" {
		offset, err := strconv.Atoi(rawOffset)
		if err != nil || offset < 0 {
			s.writeJSON(w, http.StatusBadRequest, map[string]string{"error": "offset must be non-negative"})
			return
		}
		filter.Offset = offset
	}

	runs, err := s.store.ListRuns(r.Context(), filter)
	if err != nil {
		s.logger.Error("list runs failed", slog.Any("error", err))
		s.writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to list runs"})
		return
	}
	if runs == nil {
		runs = []store.Run{}
	}
	s.writeJSON(w, http.StatusOK, map[string]any{
		"items": runs,
		"count": len(runs),
	})
}

func (s *Server) handleGetRun(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	run, err := s.store.GetRun(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		if code, msg := s.auth.authorizeRead(r.Context(), "get", "remediationruns", "", ""); code != 0 {
			s.writeJSON(w, code, map[string]string{"error": msg})
			return
		}
		s.writeJSON(w, http.StatusNotFound, map[string]string{"error": "run not found"})
		return
	}
	if err != nil {
		s.logger.Error("get run failed", slog.String("run_id", id), slog.Any("error", err))
		s.writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to fetch run"})
		return
	}
	if code, msg := s.auth.authorizeRead(r.Context(), "get", "remediationruns", run.Namespace, run.Name); code != 0 {
		s.writeJSON(w, code, map[string]string{"error": msg})
		return
	}
	steps, err := s.store.ListSteps(r.Context(), id)
	if err != nil {
		s.logger.Error("list steps failed", slog.String("run_id", id), slog.Any("error", err))
		s.writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to fetch steps"})
		return
	}
	if steps == nil {
		steps = []store.RunStep{}
	}
	artifacts, err := s.store.ListArtifacts(r.Context(), id)
	if err != nil {
		s.logger.Error("list artifacts failed", slog.String("run_id", id), slog.Any("error", err))
		s.writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to fetch artifacts"})
		return
	}
	if artifacts == nil {
		artifacts = []store.ArtifactMeta{}
	}
	payload := map[string]any{
		"run":       run,
		"steps":     steps,
		"artifacts": artifacts,
	}
	if cp, cpErr := s.store.GetCheckpoint(r.Context(), id); cpErr == nil {
		payload["approval"] = buildRunApprovalView(cp)
	} else if !errors.Is(cpErr, store.ErrNotFound) {
		s.logger.Warn("load approval checkpoint for run detail failed", slog.String("run_id", id), slog.Any("error", cpErr))
	}
	s.writeJSON(w, http.StatusOK, payload)
}

func (s *Server) handleGetArtifact(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		s.writeJSON(w, http.StatusBadRequest, map[string]string{"error": "artifact id is required"})
		return
	}
	art, err := s.store.GetArtifact(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		if code, msg := s.auth.authorizeRead(r.Context(), "get", "remediationruns", "", ""); code != 0 {
			s.writeJSON(w, code, map[string]string{"error": msg})
			return
		}
		s.writeJSON(w, http.StatusNotFound, map[string]string{"error": "artifact not found"})
		return
	}
	if err != nil {
		s.logger.Error("get artifact failed", slog.String("artifact_id", id), slog.Any("error", err))
		s.writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to fetch artifact"})
		return
	}
	var artNS, artRunName string
	if art.RunID != "" {
		if artRun, runErr := s.store.GetRun(r.Context(), art.RunID); runErr == nil && artRun != nil {
			artNS = artRun.Namespace
			artRunName = artRun.Name
		}
	}
	if code, msg := s.auth.authorizeRead(r.Context(), "get", "remediationruns", artNS, artRunName); code != 0 {
		s.writeJSON(w, code, map[string]string{"error": msg})
		return
	}

	contentType := sanitizeArtifactContentType(art.ContentType)
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; sandbox")
	w.Header().Set("Cache-Control", "private, max-age=300")
	w.Header().Set("X-Faber-Artifact-Id", art.ID)
	w.Header().Set("X-Faber-Artifact-Kind", string(art.Kind))
	w.Header().Set("X-Faber-Run-Id", art.RunID)
	w.Header().Set("Content-Length", strconv.Itoa(len(art.Body)))
	if r.URL.Query().Get("download") == "1" {
		ext := artifactFileExtension(art.Kind, contentType)
		safeID := strings.Map(func(c rune) rune {
			if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_' {
				return c
			}
			return '_'
		}, art.ID)
		w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s%s"`, safeID, ext))
	}
	w.WriteHeader(http.StatusOK)
	// #nosec G705 -- response enforces nosniff, sandbox CSP and disallows active HTML/SVG MIME types
	if _, err := w.Write(art.Body); err != nil {
		s.logger.Warn("write artifact body failed", slog.String("artifact_id", id), slog.Any("error", err))
	}
}

func sanitizeArtifactContentType(raw string) string {
	ct := strings.TrimSpace(raw)
	if ct == "" {
		return "application/octet-stream"
	}
	lower := strings.ToLower(ct)
	if strings.Contains(lower, "html") || strings.Contains(lower, "svg") || strings.Contains(lower, "javascript") {
		return "text/plain; charset=utf-8"
	}
	return ct
}

func (s *Server) handleListPolicies(w http.ResponseWriter, r *http.Request) {
	ns := strings.TrimSpace(r.URL.Query().Get("namespace"))
	targetNS, code, msg := s.authorizeAndResolveListNamespaces(r.Context(), "maintenancepolicies", ns)
	if code != 0 {
		s.writeJSON(w, code, map[string]string{"error": msg})
		return
	}
	if s.k8sReader == nil {
		s.writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "kubernetes reader is not configured"})
		return
	}

	var policyItems []faberv1alpha1.MaintenancePolicy
	reposByKey := make(map[string]*faberv1alpha1.GitOpsRepository)
	modelProfilesByKey := make(map[string]*faberv1alpha1.ModelProfile)
	defaultModelByNS := make(map[string]*faberv1alpha1.ModelProfile)
	defaultModelCountByNS := make(map[string]int)
	toolProfilesByKey := make(map[string]*faberv1alpha1.ToolProfile)
	defaultToolByNS := make(map[string]*faberv1alpha1.ToolProfile)
	defaultToolCountByNS := make(map[string]int)
	notificationProfilesByKey := make(map[string]*faberv1alpha1.NotificationProfile)
	defaultNotifByNS := make(map[string]*faberv1alpha1.NotificationProfile)
	defaultNotifCountByNS := make(map[string]int)
	policyTemplatesByKey := make(map[string]*faberv1alpha1.PolicyTemplate)

	for _, queryNS := range targetNS {
		opts := listOptionsForNamespace(queryNS)
		var list faberv1alpha1.MaintenancePolicyList
		if err := s.k8sReader.List(r.Context(), &list, opts...); err != nil {
			s.logger.Error("list MaintenancePolicies failed", slog.String("namespace", queryNS), slog.Any("error", err))
			s.writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to list policies"})
			return
		}
		policyItems = append(policyItems, list.Items...)

		// Best-effort index of repositories and profiles to enrich policies with resolved values.
		var repoList faberv1alpha1.GitOpsRepositoryList
		if err := s.k8sReader.List(r.Context(), &repoList, opts...); err == nil {
			for i := range repoList.Items {
				repo := repoList.Items[i].DeepCopy()
				reposByKey[repo.Namespace+"/"+repo.Name] = repo
			}
		}
		var mpList faberv1alpha1.ModelProfileList
		if err := s.k8sReader.List(r.Context(), &mpList, opts...); err == nil {
			for i := range mpList.Items {
				mp := mpList.Items[i].DeepCopy()
				modelProfilesByKey[mp.Namespace+"/"+mp.Name] = mp
				if mp.Spec.Default {
					defaultModelCountByNS[mp.Namespace]++
					defaultModelByNS[mp.Namespace] = mp
				}
			}
		}
		var tpList faberv1alpha1.ToolProfileList
		if err := s.k8sReader.List(r.Context(), &tpList, opts...); err == nil {
			for i := range tpList.Items {
				tp := tpList.Items[i].DeepCopy()
				toolProfilesByKey[tp.Namespace+"/"+tp.Name] = tp
				if tp.Spec.Default {
					defaultToolCountByNS[tp.Namespace]++
					defaultToolByNS[tp.Namespace] = tp
				}
			}
		}
		var npList faberv1alpha1.NotificationProfileList
		if err := s.k8sReader.List(r.Context(), &npList, opts...); err == nil {
			for i := range npList.Items {
				np := npList.Items[i].DeepCopy()
				notificationProfilesByKey[np.Namespace+"/"+np.Name] = np
				if np.Spec.Default {
					defaultNotifCountByNS[np.Namespace]++
					defaultNotifByNS[np.Namespace] = np
				}
			}
		}
		var tmplList faberv1alpha1.PolicyTemplateList
		if err := s.k8sReader.List(r.Context(), &tmplList, opts...); err == nil {
			for i := range tmplList.Items {
				tmpl := tmplList.Items[i].DeepCopy()
				policyTemplatesByKey[tmpl.Namespace+"/"+tmpl.Name] = tmpl
			}
		}
	}

	items := make([]PolicyView, 0, len(policyItems))
	for i := range policyItems {
		p := policyItems[i]
		var (
			expanded     *faberv1alpha1.MaintenancePolicy
			expandedTmpl *faberv1alpha1.PolicyTemplate
			expErr       error
		)
		if p.Spec.TemplateRef != nil && strings.TrimSpace(p.Spec.TemplateRef.Name) != "" {
			if rawTmpl, ok := policyTemplatesByKey[p.Namespace+"/"+strings.TrimSpace(p.Spec.TemplateRef.Name)]; ok {
				if et, err := presets.ExpandTemplate(rawTmpl); err == nil {
					expandedTmpl = et
					expanded, expErr = presets.ExpandPolicyWithTemplate(&p, expandedTmpl)
				}
			}
		} else {
			expanded, expErr = presets.ExpandPolicy(&p)
		}
		if expErr != nil || expanded == nil {
			expanded = &p
		}
		view := PolicyView{
			Name:              p.Name,
			Namespace:         p.Namespace,
			CreationTimestamp: p.CreationTimestamp,
			Spec:              p.Spec,
			Status:            p.Status,
		}
		var repo *faberv1alpha1.GitOpsRepository
		if repoName := strings.TrimSpace(expanded.Spec.RepositoryRef.Name); repoName != "" {
			repo = reposByKey[p.Namespace+"/"+repoName]
		}
		var mp *faberv1alpha1.ModelProfile
		modelAmbiguous := false
		if mpName := faberv1alpha1.EffectiveModelProfileName(repo, expanded); mpName != "" {
			mp = modelProfilesByKey[p.Namespace+"/"+mpName]
		} else if expanded.Spec.Model.EndpointRef == nil {
			switch defaultModelCountByNS[p.Namespace] {
			case 1:
				mp = defaultModelByNS[p.Namespace]
			case 0:
			default:
				modelAmbiguous = true
			}
		}
		if !modelAmbiguous {
			if resolvedModel, err := faberv1alpha1.ResolveModel(expanded, mp); err == nil {
				view.EffectiveModel = &resolvedModel
			}
		}
		resolvedLimits := faberv1alpha1.ResolveLimits(expanded, mp)
		view.EffectiveLimits = &resolvedLimits

		tpNames := faberv1alpha1.EffectiveToolProfileNames(repo, expanded)
		tps := make([]*faberv1alpha1.ToolProfile, 0, len(tpNames))
		allTPFound := true
		if len(tpNames) > 0 {
			for _, tpName := range tpNames {
				tp, ok := toolProfilesByKey[p.Namespace+"/"+tpName]
				if !ok {
					allTPFound = false
					break
				}
				tps = append(tps, tp)
			}
		} else {
			switch defaultToolCountByNS[p.Namespace] {
			case 1:
				tps = append(tps, defaultToolByNS[p.Namespace])
			case 0:
			default:
				allTPFound = false
			}
		}
		if allTPFound {
			if resolvedTools, err := faberv1alpha1.ResolveTools(tps, expanded.Spec.Tools); err == nil {
				view.EffectiveTools = &resolvedTools
			}
		}
		_, effectiveRoutes := faberv1alpha1.ResolveEffectiveOutputSchemaAndRoutes(expanded)
		view.EffectiveRoutes = effectiveRoutes
		if len(expanded.Spec.Triggers) > 0 {
			view.EffectiveTriggers = append([]faberv1alpha1.TriggerSpec(nil), expanded.Spec.Triggers...)
		}

		var defaultNP *faberv1alpha1.NotificationProfile
		defaultNPAmbiguous := false
		switch defaultNotifCountByNS[p.Namespace] {
		case 1:
			defaultNP = defaultNotifByNS[p.Namespace]
		case 0:
		default:
			defaultNPAmbiguous = true
		}
		if effNotifs := resolveEffectiveNotificationViews(p.Namespace, repo, expandedTmpl, &p, notificationProfilesByKey, defaultNP, defaultNPAmbiguous); len(effNotifs) > 0 {
			view.EffectiveNotifications = effNotifs
		}

		items = append(items, view)
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].Namespace != items[j].Namespace {
			return items[i].Namespace < items[j].Namespace
		}
		return items[i].Name < items[j].Name
	})

	s.writeJSON(w, http.StatusOK, map[string]any{
		"items": items,
		"count": len(items),
	})
}

func (s *Server) handleListPresets(w http.ResponseWriter, r *http.Request) {
	ns := strings.TrimSpace(r.URL.Query().Get("namespace"))
	if _, code, msg := s.authorizeAndResolveListNamespaces(r.Context(), "maintenancepolicies", ns); code != 0 {
		s.writeJSON(w, code, map[string]string{"error": msg})
		return
	}
	repo := strings.TrimSpace(r.URL.Query().Get("repo"))
	items := presets.Catalog(ns, repo)
	s.writeJSON(w, http.StatusOK, map[string]any{
		"items": items,
		"count": len(items),
	})
}

func (s *Server) handleListModelProfiles(w http.ResponseWriter, r *http.Request) {
	ns := strings.TrimSpace(r.URL.Query().Get("namespace"))
	targetNS, code, msg := s.authorizeAndResolveListNamespaces(r.Context(), "modelprofiles", ns)
	if code != 0 {
		s.writeJSON(w, code, map[string]string{"error": msg})
		return
	}
	if s.k8sReader == nil {
		s.writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "kubernetes reader is not configured"})
		return
	}

	items := make([]ModelProfileView, 0)
	for _, queryNS := range targetNS {
		var list faberv1alpha1.ModelProfileList
		if err := s.k8sReader.List(r.Context(), &list, listOptionsForNamespace(queryNS)...); err != nil {
			s.logger.Error("list ModelProfiles failed", slog.String("namespace", queryNS), slog.Any("error", err))
			s.writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to list model profiles"})
			return
		}
		for i := range list.Items {
			mp := list.Items[i]
			items = append(items, ModelProfileView{
				Name:              mp.Name,
				Namespace:         mp.Namespace,
				Default:           mp.Spec.Default,
				CreationTimestamp: mp.CreationTimestamp,
				Spec:              mp.Spec,
				Status:            mp.Status,
			})
		}
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].Namespace != items[j].Namespace {
			return items[i].Namespace < items[j].Namespace
		}
		return items[i].Name < items[j].Name
	})

	s.writeJSON(w, http.StatusOK, map[string]any{
		"items": items,
		"count": len(items),
	})
}

func (s *Server) handleListToolProfiles(w http.ResponseWriter, r *http.Request) {
	ns := strings.TrimSpace(r.URL.Query().Get("namespace"))
	targetNS, code, msg := s.authorizeAndResolveListNamespaces(r.Context(), "toolprofiles", ns)
	if code != 0 {
		s.writeJSON(w, code, map[string]string{"error": msg})
		return
	}
	if s.k8sReader == nil {
		s.writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "kubernetes reader is not configured"})
		return
	}

	items := make([]ToolProfileView, 0)
	for _, queryNS := range targetNS {
		var list faberv1alpha1.ToolProfileList
		if err := s.k8sReader.List(r.Context(), &list, listOptionsForNamespace(queryNS)...); err != nil {
			s.logger.Error("list ToolProfiles failed", slog.String("namespace", queryNS), slog.Any("error", err))
			s.writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to list tool profiles"})
			return
		}
		for i := range list.Items {
			tp := list.Items[i]
			items = append(items, ToolProfileView{
				Name:              tp.Name,
				Namespace:         tp.Namespace,
				Default:           tp.Spec.Default,
				CreationTimestamp: tp.CreationTimestamp,
				Spec:              tp.Spec,
				Status:            tp.Status,
			})
		}
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].Namespace != items[j].Namespace {
			return items[i].Namespace < items[j].Namespace
		}
		return items[i].Name < items[j].Name
	})

	s.writeJSON(w, http.StatusOK, map[string]any{
		"items": items,
		"count": len(items),
	})
}

func (s *Server) handleListNotificationProfiles(w http.ResponseWriter, r *http.Request) {
	ns := strings.TrimSpace(r.URL.Query().Get("namespace"))
	targetNS, code, msg := s.authorizeAndResolveListNamespaces(r.Context(), "notificationprofiles", ns)
	if code != 0 {
		s.writeJSON(w, code, map[string]string{"error": msg})
		return
	}
	if s.k8sReader == nil {
		s.writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "kubernetes reader is not configured"})
		return
	}

	items := make([]NotificationProfileView, 0)
	for _, queryNS := range targetNS {
		var list faberv1alpha1.NotificationProfileList
		if err := s.k8sReader.List(r.Context(), &list, listOptionsForNamespace(queryNS)...); err != nil {
			s.logger.Error("list NotificationProfiles failed", slog.String("namespace", queryNS), slog.Any("error", err))
			s.writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to list notification profiles"})
			return
		}
		for i := range list.Items {
			np := list.Items[i]
			items = append(items, NotificationProfileView{
				Name:              np.Name,
				Namespace:         np.Namespace,
				Default:           np.Spec.Default,
				CreationTimestamp: np.CreationTimestamp,
				Spec:              np.Spec,
				Status:            np.Status,
			})
		}
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].Namespace != items[j].Namespace {
			return items[i].Namespace < items[j].Namespace
		}
		return items[i].Name < items[j].Name
	})

	s.writeJSON(w, http.StatusOK, map[string]any{
		"items": items,
		"count": len(items),
	})
}

func (s *Server) handleListPolicyTemplates(w http.ResponseWriter, r *http.Request) {
	ns := strings.TrimSpace(r.URL.Query().Get("namespace"))
	targetNS, code, msg := s.authorizeAndResolveListNamespaces(r.Context(), "policytemplates", ns)
	if code != 0 {
		s.writeJSON(w, code, map[string]string{"error": msg})
		return
	}
	if s.k8sReader == nil {
		s.writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "kubernetes reader is not configured"})
		return
	}

	items := make([]PolicyTemplateView, 0)
	for _, queryNS := range targetNS {
		var list faberv1alpha1.PolicyTemplateList
		if err := s.k8sReader.List(r.Context(), &list, listOptionsForNamespace(queryNS)...); err != nil {
			s.logger.Error("list PolicyTemplates failed", slog.String("namespace", queryNS), slog.Any("error", err))
			s.writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to list policy templates"})
			return
		}
		for i := range list.Items {
			tmpl := list.Items[i]
			items = append(items, PolicyTemplateView{
				Name:              tmpl.Name,
				Namespace:         tmpl.Namespace,
				CreationTimestamp: tmpl.CreationTimestamp,
				Spec:              tmpl.Spec,
				Status:            tmpl.Status,
			})
		}
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].Namespace != items[j].Namespace {
			return items[i].Namespace < items[j].Namespace
		}
		return items[i].Name < items[j].Name
	})

	s.writeJSON(w, http.StatusOK, map[string]any{
		"items": items,
		"count": len(items),
	})
}

func resolveEffectiveNotificationViews(
	namespace string,
	repo *faberv1alpha1.GitOpsRepository,
	expandedTmpl *faberv1alpha1.PolicyTemplate,
	rawPolicy *faberv1alpha1.MaintenancePolicy,
	profilesByKey map[string]*faberv1alpha1.NotificationProfile,
	defaultNP *faberv1alpha1.NotificationProfile,
	defaultNPAmbiguous bool,
) []EffectiveNotificationView {
	lookup := func(refs []faberv1alpha1.LocalObjectRef) ([]*faberv1alpha1.NotificationProfile, bool) {
		if len(refs) == 0 {
			return nil, true
		}
		out := make([]*faberv1alpha1.NotificationProfile, 0, len(refs))
		for _, ref := range refs {
			name := strings.TrimSpace(ref.Name)
			if name == "" {
				continue
			}
			np, ok := profilesByKey[namespace+"/"+name]
			if !ok {
				return nil, false
			}
			out = append(out, np)
		}
		return out, true
	}

	var repoProfiles []*faberv1alpha1.NotificationProfile
	if repo != nil {
		var ok bool
		repoProfiles, ok = lookup(repo.Spec.DefaultNotificationProfileRefs)
		if !ok {
			return nil
		}
	}
	var (
		tmplProfiles []*faberv1alpha1.NotificationProfile
		tmplInline   []faberv1alpha1.NotificationTarget
	)
	if expandedTmpl != nil {
		var ok bool
		tmplProfiles, ok = lookup(expandedTmpl.Spec.NotificationProfileRefs)
		if !ok {
			return nil
		}
		tmplInline = expandedTmpl.Spec.Notifications
	}
	policyProfiles, ok := lookup(rawPolicy.Spec.NotificationProfileRefs)
	if !ok {
		return nil
	}

	hasExplicit := len(repoProfiles) > 0 ||
		len(tmplProfiles) > 0 ||
		len(tmplInline) > 0 ||
		len(policyProfiles) > 0 ||
		len(rawPolicy.Spec.Notifications) > 0
	if !hasExplicit {
		if defaultNPAmbiguous {
			return nil
		}
		if defaultNP != nil {
			repoProfiles = []*faberv1alpha1.NotificationProfile{defaultNP}
		}
	}

	resolved, err := faberv1alpha1.ResolveNotifications(
		repoProfiles,
		tmplProfiles,
		tmplInline,
		policyProfiles,
		rawPolicy.Spec.Notifications,
	)
	if err != nil || len(resolved.Targets) == 0 {
		return nil
	}

	views := make([]EffectiveNotificationView, 0, len(resolved.Targets))
	for _, target := range resolved.Targets {
		views = append(views, EffectiveNotificationView{
			Name:         target.Name,
			Type:         target.Type,
			URL:          sanitizeNotificationURL(target.Type, target.URL),
			RoomID:       target.RoomID,
			AuthMode:     target.AuthMode,
			HasSecretRef: target.SecretRef != nil,
			Events:       append([]faberv1alpha1.NotificationEvent(nil), target.Events...),
		})
	}
	return views
}

func sanitizeNotificationURL(targetType faberv1alpha1.NotificationTargetType, raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	parsed, err := url.Parse(trimmed)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return "[REDACTED]"
	}
	parsed.User = nil
	parsed.RawQuery = ""
	parsed.Fragment = ""
	switch targetType {
	case faberv1alpha1.NotificationTargetSlack,
		faberv1alpha1.NotificationTargetDiscord,
		faberv1alpha1.NotificationTargetApprise:
		if parsed.Path != "" && parsed.Path != "/" {
			return parsed.Scheme + "://" + parsed.Host + "/[REDACTED]"
		}
	}
	return parsed.String()
}

func (s *Server) handleListRepositories(w http.ResponseWriter, r *http.Request) {
	ns := strings.TrimSpace(r.URL.Query().Get("namespace"))
	targetNS, code, msg := s.authorizeAndResolveListNamespaces(r.Context(), "gitopsrepositories", ns)
	if code != 0 {
		s.writeJSON(w, code, map[string]string{"error": msg})
		return
	}
	if s.k8sReader == nil {
		s.writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "kubernetes reader is not configured"})
		return
	}

	items := make([]RepositoryView, 0)
	for _, queryNS := range targetNS {
		var list faberv1alpha1.GitOpsRepositoryList
		if err := s.k8sReader.List(r.Context(), &list, listOptionsForNamespace(queryNS)...); err != nil {
			s.logger.Error("list GitOpsRepositories failed", slog.String("namespace", queryNS), slog.Any("error", err))
			s.writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to list repositories"})
			return
		}
		for i := range list.Items {
			repo := list.Items[i]
			items = append(items, RepositoryView{
				Name:               repo.Name,
				Namespace:          repo.Namespace,
				CreationTimestamp:  repo.CreationTimestamp,
				EffectiveDenyPaths: repo.Spec.Guardrails.EffectiveDenyPaths(),
				Forge:              repo.Spec.EffectiveForge(),
				Spec:               repo.Spec,
				Status:             repo.Status,
			})
		}
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].Namespace != items[j].Namespace {
			return items[i].Namespace < items[j].Namespace
		}
		return items[i].Name < items[j].Name
	})

	s.writeJSON(w, http.StatusOK, map[string]any{
		"items": items,
		"count": len(items),
	})
}

func (s *Server) handleEventsSSE(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	evNS := strings.TrimSpace(q.Get("namespace"))
	if runID := strings.TrimSpace(q.Get("runId")); runID != "" && evNS == "" {
		if run, runErr := s.store.GetRun(r.Context(), runID); runErr == nil && run != nil {
			evNS = run.Namespace
		}
	}
	if code, msg := s.auth.authorizeRead(r.Context(), "list", "remediationruns", evNS, ""); code != 0 {
		s.writeJSON(w, code, map[string]string{"error": msg})
		return
	}

	flusher, ok := w.(http.Flusher)
	if !ok {
		s.writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "streaming unsupported"})
		return
	}

	filter := store.EventFilter{
		RunID:      q.Get("runId"),
		PolicyName: q.Get("policy"),
	}

	rawAfterID := q.Get("afterId")
	if rawAfterID == "" {
		rawAfterID = r.Header.Get("Last-Event-ID")
	}
	if rawAfterID != "" {
		afterID, err := strconv.ParseInt(rawAfterID, 10, 64)
		if err != nil || afterID < 0 {
			s.writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid afterId"})
			return
		}
		filter.AfterID = afterID
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)

	// Subscribe before replaying persisted events so nothing published between
	// replay and live delivery is missed.
	liveCh, unsub := s.store.Subscribe(r.Context(), filter)
	defer unsub()

	var lastSentID int64
	if filter.AfterID > 0 {
		replayed, err := s.store.ListEvents(r.Context(), filter)
		if err != nil {
			s.logger.Error("replay sse events failed", slog.Any("error", err))
			return
		}
		for _, ev := range replayed {
			if err := writeSSEEvent(w, ev); err != nil {
				return
			}
			lastSentID = ev.ID
		}
	}
	flusher.Flush()

	keepalive := time.NewTicker(sseKeepaliveInterval)
	defer keepalive.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-keepalive.C:
			if _, err := fmt.Fprint(w, ": keepalive\n\n"); err != nil {
				return
			}
			flusher.Flush()
		case ev, open := <-liveCh:
			if !open {
				return
			}
			if ev.ID <= lastSentID {
				continue
			}
			if err := writeSSEEvent(w, ev); err != nil {
				return
			}
			lastSentID = ev.ID
			flusher.Flush()
		}
	}
}

func parseSinceParam(raw string, now time.Time) (time.Time, error) {
	raw = strings.TrimSpace(raw)
	if t, err := time.Parse(time.RFC3339, raw); err == nil {
		return t.UTC(), nil
	}
	if strings.HasSuffix(raw, "d") {
		days, err := strconv.Atoi(strings.TrimSuffix(raw, "d"))
		if err != nil || days <= 0 {
			return time.Time{}, errors.New("invalid day window")
		}
		return now.Add(-time.Duration(days) * 24 * time.Hour), nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 {
		return time.Time{}, errors.New("invalid duration window")
	}
	return now.Add(-d), nil
}

func artifactFileExtension(kind store.ArtifactKind, contentType string) string {
	switch kind {
	case store.ArtifactKindGitDiff:
		return ".diff"
	case store.ArtifactKindValidationLog, store.ArtifactKindToolStdout:
		return ".log"
	case store.ArtifactKindPromptSnapshot:
		return ".json"
	default:
		if strings.Contains(contentType, "json") {
			return ".json"
		}
		if strings.Contains(contentType, "text/") {
			return ".txt"
		}
		return ".bin"
	}
}

func writeSSEEvent(w http.ResponseWriter, ev store.RunEvent) error {
	payload, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(w, "id: %d\nevent: %s\ndata: %s\n\n", ev.ID, ev.Type, payload)
	return err
}

func (s *Server) handleListActionProfiles(w http.ResponseWriter, r *http.Request) {
	ns := strings.TrimSpace(r.URL.Query().Get("namespace"))
	targetNS, code, msg := s.authorizeAndResolveListNamespaces(r.Context(), "actionprofiles", ns)
	if code != 0 {
		s.writeJSON(w, code, map[string]string{"error": msg})
		return
	}
	if s.k8sReader == nil {
		s.writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "kubernetes reader is not configured"})
		return
	}

	items := make([]ActionProfileView, 0)
	for _, queryNS := range targetNS {
		var list faberv1alpha1.ActionProfileList
		if err := s.k8sReader.List(r.Context(), &list, listOptionsForNamespace(queryNS)...); err != nil {
			s.logger.Error("list ActionProfiles failed", slog.String("namespace", queryNS), slog.Any("error", err))
			s.writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to list action profiles"})
			return
		}
		for i := range list.Items {
			ap := list.Items[i]
			trustMode := ap.Spec.TrustMode
			if trustMode == "" {
				trustMode = faberv1alpha1.TrustModeHITL
			}
			items = append(items, ActionProfileView{
				Name:              ap.Name,
				Namespace:         ap.Namespace,
				Default:           ap.Spec.Default,
				TrustMode:         trustMode,
				TrustStreak:       ap.Status.TrustStreak,
				DemotedAt:         ap.Status.DemotedAt,
				Ready:             ap.Status.Ready,
				CreationTimestamp: ap.CreationTimestamp,
				Spec:              ap.Spec,
				Status:            ap.Status,
			})
		}
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].Namespace != items[j].Namespace {
			return items[i].Namespace < items[j].Namespace
		}
		return items[i].Name < items[j].Name
	})

	s.writeJSON(w, http.StatusOK, map[string]any{
		"items": items,
		"count": len(items),
	})
}

func (s *Server) handleScorecard(w http.ResponseWriter, r *http.Request) {
	ns := strings.TrimSpace(r.URL.Query().Get("namespace"))
	targetNS, code, msg := s.authorizeAndResolveListNamespaces(r.Context(), "remediationruns", ns)
	if code != 0 {
		s.writeJSON(w, code, map[string]string{"error": msg})
		return
	}

	days := 7
	if rawDays := strings.TrimSpace(r.URL.Query().Get("days")); rawDays != "" {
		parsed, err := strconv.Atoi(rawDays)
		if err != nil || parsed < 1 || parsed > 365 {
			s.writeJSON(w, http.StatusBadRequest, map[string]string{"error": "days must be an integer between 1 and 365"})
			return
		}
		days = parsed
	}

	since := s.now().UTC().Add(-time.Duration(days) * 24 * time.Hour)
	var filterNS []string
	if len(s.watchNamespaces) > 0 || ns != "" {
		for _, n := range targetNS {
			if n != "" {
				filterNS = append(filterNS, n)
			}
		}
		if len(filterNS) == 0 && (len(s.watchNamespaces) > 0 || ns != "") {
			s.writeJSON(w, http.StatusOK, store.ShadowScorecard{
				WindowDays: days,
				ByPolicy:   []store.PolicyShadowSummary{},
			})
			return
		}
	}

	card, err := s.store.GetShadowScorecard(r.Context(), since, filterNS)
	if err != nil {
		s.logger.Error("get shadow scorecard failed", slog.Any("error", err))
		s.writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to load shadow scorecard"})
		return
	}
	card.WindowDays = days
	s.writeJSON(w, http.StatusOK, card)
}

func (s *Server) handleGetLearning(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	ns := strings.TrimSpace(q.Get("namespace"))
	repo := strings.TrimSpace(q.Get("repo"))

	targetNS, code, msg := s.authorizeAndResolveListNamespaces(r.Context(), "gitopsrepositories", ns)
	if code != 0 {
		s.writeJSON(w, code, map[string]string{"error": msg})
		return
	}

	unconsumed := false
	if rawUnconsumed := strings.TrimSpace(q.Get("unconsumed")); rawUnconsumed != "" {
		parsed, err := strconv.ParseBool(rawUnconsumed)
		if err != nil {
			s.writeJSON(w, http.StatusBadRequest, map[string]string{"error": "unconsumed must be a boolean"})
			return
		}
		unconsumed = parsed
	}

	limit := 100
	if rawLimit := strings.TrimSpace(q.Get("limit")); rawLimit != "" {
		parsed, err := strconv.Atoi(rawLimit)
		if err != nil || parsed < 1 || parsed > 500 {
			s.writeJSON(w, http.StatusBadRequest, map[string]string{"error": "limit must be an integer between 1 and 500"})
			return
		}
		limit = parsed
	}

	allowedNS := make(map[string]struct{}, len(targetNS))
	restrictNS := len(s.watchNamespaces) > 0 || ns != ""
	for _, n := range targetNS {
		if n != "" {
			allowedNS[n] = struct{}{}
		}
	}
	if restrictNS && len(allowedNS) == 0 {
		s.writeJSON(w, http.StatusOK, LearningResponse{
			Enabled:   s.learningEnabled,
			Signals:   []store.LearningSignal{},
			Proposals: []store.LearningProposal{},
		})
		return
	}

	queryNS := ns
	if queryNS == "" && len(allowedNS) == 1 {
		for only := range allowedNS {
			queryNS = only
		}
	}

	signals, err := s.store.ListLearningSignals(r.Context(), store.LearningSignalFilter{
		RepoNamespace:  queryNS,
		RepoName:       repo,
		UnconsumedOnly: unconsumed,
		Limit:          limit,
	})
	if err != nil {
		s.logger.Error("list learning signals failed", slog.Any("error", err))
		s.writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to list learning signals"})
		return
	}
	proposals, err := s.store.ListLearningProposals(r.Context(), store.LearningProposalFilter{
		RepoNamespace: queryNS,
		RepoName:      repo,
		Limit:         limit,
	})
	if err != nil {
		s.logger.Error("list learning proposals failed", slog.Any("error", err))
		s.writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to list learning proposals"})
		return
	}

	filteredSignals := make([]store.LearningSignal, 0, len(signals))
	for _, sig := range signals {
		if restrictNS {
			if _, ok := allowedNS[sig.RepoNamespace]; !ok {
				continue
			}
		}
		filteredSignals = append(filteredSignals, sig)
	}
	filteredProposals := make([]store.LearningProposal, 0, len(proposals))
	for _, prop := range proposals {
		if restrictNS {
			if _, ok := allowedNS[prop.RepoNamespace]; !ok {
				continue
			}
		}
		filteredProposals = append(filteredProposals, prop)
	}

	s.writeJSON(w, http.StatusOK, LearningResponse{
		Enabled:   s.learningEnabled,
		Signals:   filteredSignals,
		Proposals: filteredProposals,
	})
}

func (s *Server) handleProposeLearning(w http.ResponseWriter, r *http.Request) {
	var req LearningProposeRequest
	if err := decodeOptionalJSONBody(r.Body, &req); err != nil {
		s.writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	repoName := strings.TrimSpace(req.Repo)
	if repoName == "" {
		s.writeJSON(w, http.StatusBadRequest, map[string]string{"error": "repo is required"})
		return
	}

	ns, err := s.resolveLearningRepoNamespace(r.Context(), strings.TrimSpace(req.Namespace), repoName)
	if err != nil {
		if errors.Is(err, learning.ErrRepositoryNotFound) {
			s.writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
			return
		}
		s.writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}

	if code, msg := s.auth.authorizeMutation(r.Context(), "create", ns, ""); code != 0 {
		s.writeJSON(w, code, map[string]string{"error": msg})
		return
	}
	if len(s.watchNamespaces) > 0 && !s.isWatchedNamespace(ns) {
		s.writeJSON(w, http.StatusForbidden, map[string]string{"error": fmt.Sprintf("namespace %q is not watched by this controller", ns)})
		return
	}

	if !s.learningEnabled {
		s.writeJSON(w, http.StatusOK, map[string]string{
			"status": "noop",
			"reason": "active learning is disabled",
		})
		return
	}
	if s.learningProposer == nil {
		s.writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "learning proposer is not configured"})
		return
	}

	res, err := s.learningProposer.ProposeForRepository(r.Context(), learning.ProposeRequest{
		RepoNamespace: ns,
		RepoName:      repoName,
		Force:         req.Force,
	})
	if err != nil {
		if errors.Is(err, learning.ErrRepositoryNotFound) {
			s.writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
			return
		}
		s.logger.Error("propose learning rules failed",
			slog.String("namespace", ns),
			slog.String("repo", repoName),
			slog.Any("error", err),
		)
		s.writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to propose learning rules"})
		return
	}

	if res == nil || res.Status == "noop" || res.Proposal == nil {
		reason := "no eligible learning signals"
		if res != nil && strings.TrimSpace(res.Reason) != "" {
			reason = res.Reason
		}
		s.writeJSON(w, http.StatusOK, map[string]string{
			"status": "noop",
			"reason": reason,
		})
		return
	}

	origin := parseRequestOrigin(r)
	actor := s.resolveRequestActor(r.Context())
	s.audit.Record(observability.AuditEvent{
		EventType: observability.AuditEventLearningProposed,
		Namespace: res.Proposal.RepoNamespace,
		Actor:     actor,
		Outcome:   res.Proposal.Status,
		PRURL:     res.Proposal.PRURL,
		Details: map[string]any{
			"repository":  res.Proposal.RepoName,
			"proposalId":  res.Proposal.ID,
			"rulesFile":   res.Proposal.RulesFile,
			"prNumber":    res.Proposal.PRNumber,
			"signalCount": len(res.Proposal.SignalIDs),
			"force":       req.Force,
			"origin":      string(origin),
		},
	})
	s.writeJSON(w, http.StatusCreated, res.Proposal)
}

func (s *Server) resolveLearningRepoNamespace(ctx context.Context, requestedNS, repoName string) (string, error) {
	if requestedNS != "" {
		return requestedNS, nil
	}
	if s.k8sReader != nil {
		var matches []string
		if len(s.watchNamespaces) > 0 {
			for _, ns := range s.watchNamespaces {
				var repo faberv1alpha1.GitOpsRepository
				if err := s.k8sReader.Get(ctx, client.ObjectKey{Namespace: ns, Name: repoName}, &repo); err == nil {
					matches = append(matches, ns)
				}
			}
		} else {
			var list faberv1alpha1.GitOpsRepositoryList
			if err := s.k8sReader.List(ctx, &list); err == nil {
				for i := range list.Items {
					if list.Items[i].Name == repoName {
						matches = append(matches, list.Items[i].Namespace)
					}
				}
			}
		}
		if len(matches) == 1 {
			return matches[0], nil
		}
		if len(matches) > 1 {
			sort.Strings(matches)
			return "", fmt.Errorf("repository %q exists in multiple namespaces (%s); specify namespace", repoName, strings.Join(matches, ", "))
		}
	}
	if len(s.watchNamespaces) == 1 {
		return s.watchNamespaces[0], nil
	}
	return "default", nil
}

func (s *Server) handleGetSystemPause(w http.ResponseWriter, r *http.Request) {
	if _, code, msg := s.authorizeAndResolveListNamespaces(r.Context(), "maintenancepolicies", ""); code != 0 {
		s.writeJSON(w, code, map[string]string{"error": msg})
		return
	}
	state, err := s.store.GetSystemPauseState(r.Context())
	if err != nil {
		s.logger.Error("get system pause state failed", slog.Any("error", err))
		s.writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to read system pause state"})
		return
	}
	s.writeJSON(w, http.StatusOK, state)
}

func (s *Server) handleSetSystemPause(w http.ResponseWriter, r *http.Request) {
	targetNS := ""
	if len(s.watchNamespaces) > 0 {
		targetNS = s.watchNamespaces[0]
	}
	if code, msg := s.auth.authorizeMutation(r.Context(), "update", targetNS, ""); code != 0 {
		s.writeJSON(w, code, map[string]string{"error": msg})
		return
	}

	var req SystemPauseRequest
	if err := decodeOptionalJSONBody(r.Body, &req); err != nil {
		s.writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}

	origin := parseRequestOrigin(r)
	actor := s.resolveRequestActor(r.Context())
	now := s.now().UTC()
	state := store.SystemPauseState{
		Paused:    req.Paused,
		Reason:    strings.TrimSpace(req.Reason),
		Actor:     actor,
		UpdatedAt: now,
	}
	if err := s.store.SetSystemPauseState(r.Context(), state); err != nil {
		s.logger.Error("set system pause state failed", slog.Any("error", err))
		s.writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to persist system pause state"})
		return
	}

	eventType := observability.AuditEventSystemResumed
	outcome := "resumed"
	if state.Paused {
		eventType = observability.AuditEventSystemPaused
		outcome = "paused"
	}
	s.audit.Record(observability.AuditEvent{
		EventType: eventType,
		Actor:     actor,
		Outcome:   outcome,
		Reason:    state.Reason,
		Details: map[string]any{
			"paused": state.Paused,
			"origin": string(origin),
		},
	})

	s.writeJSON(w, http.StatusOK, state)
}

func (s *Server) resolveRequestActor(ctx context.Context) string {
	if s.auth != nil && s.auth.enforcesVerifiedIdentity() {
		if principal, ok := PrincipalFromContext(ctx); ok && strings.TrimSpace(principal.Subject) != "" {
			return strings.TrimSpace(principal.Subject)
		}
	}
	return "operator"
}

func (s *Server) setSystemPauseInternal(ctx context.Context, paused bool, reason, actor string, origin faberv1alpha1.TriggerOrigin) (store.SystemPauseState, error) {
	now := s.now().UTC()
	if strings.TrimSpace(actor) == "" {
		actor = "operator"
	}
	state := store.SystemPauseState{
		Paused:    paused,
		Reason:    strings.TrimSpace(reason),
		Actor:     strings.TrimSpace(actor),
		UpdatedAt: now,
	}
	if err := s.store.SetSystemPauseState(ctx, state); err != nil {
		return store.SystemPauseState{}, err
	}
	eventType := observability.AuditEventSystemResumed
	outcome := "resumed"
	if state.Paused {
		eventType = observability.AuditEventSystemPaused
		outcome = "paused"
	}
	s.audit.Record(observability.AuditEvent{
		EventType: eventType,
		Actor:     state.Actor,
		Outcome:   outcome,
		Reason:    state.Reason,
		Details: map[string]any{
			"paused": state.Paused,
			"origin": string(origin),
		},
	})
	return state, nil
}

func (s *Server) writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(payload); err != nil {
		s.logger.Warn("encode json response failed", slog.Any("error", err))
	}
}
