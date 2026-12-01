// Package ui serves the faber HTTP JSON API, live SSE event stream, MCP and
// webhook endpoints. The Proba web console ships separately from ui/ and talks
// to this API through its own reverse proxy.
package ui

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/catalog"
	"github.com/faberops/faber/internal/observability"
	"github.com/faberops/faber/internal/operator/fleet"
	"github.com/faberops/faber/internal/operator/learning"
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

// ServerConfig configures the faber HTTP API and webhook server.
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
	MemoryEnabled    bool
	FleetRole        fleet.Role
	FleetHub         *fleet.HubService
	CatalogManager   *catalog.CatalogManager
	CatalogSources   []string
	Now              func() time.Time
	Logger           *slog.Logger
}

// EffectiveNotificationView is the safe, read-only API representation of a
// resolved outbound notification Connector with secret values never exposed.
type EffectiveNotificationView struct {
	Name         string                     `json:"name"`
	Type         faberv1beta1.ConnectorType `json:"type"`
	URL          string                     `json:"url,omitempty"`
	RoomID       string                     `json:"roomId,omitempty"`
	HasSecretRef bool                       `json:"hasSecretRef,omitempty"`
}

// PolicyView is the read-only API representation of an Automation CR.
type PolicyView struct {
	Name                   string                         `json:"name"`
	Namespace              string                         `json:"namespace"`
	CreationTimestamp      metav1.Time                    `json:"creationTimestamp"`
	EffectiveModel         string                         `json:"effectiveModel,omitempty"`
	EffectiveLimits        *faberv1beta1.RunLimits        `json:"effectiveLimits,omitempty"`
	EffectiveRoutes        []faberv1beta1.PlaybookRoute   `json:"effectiveRoutes,omitempty"`
	EffectiveTriggers      []faberv1beta1.PlaybookTrigger `json:"effectiveTriggers,omitempty"`
	EffectiveNotifications []EffectiveNotificationView    `json:"effectiveNotifications,omitempty"`
	Spec                   faberv1beta1.AutomationSpec    `json:"spec"`
	Status                 faberv1beta1.AutomationStatus  `json:"status"`
}

// ConnectorView is the read-only API representation of a Connector CR.
type ConnectorView struct {
	Name              string                       `json:"name"`
	Namespace         string                       `json:"namespace"`
	Type              faberv1beta1.ConnectorType   `json:"type"`
	Default           bool                         `json:"default"`
	Ready             bool                         `json:"ready"`
	CreationTimestamp metav1.Time                  `json:"creationTimestamp"`
	Spec              faberv1beta1.ConnectorSpec   `json:"spec"`
	Status            faberv1beta1.ConnectorStatus `json:"status"`
}

// PlaybookView is the read-only API representation of a Playbook CR.
type PlaybookView struct {
	Name              string                      `json:"name"`
	Namespace         string                      `json:"namespace"`
	CreationTimestamp metav1.Time                 `json:"creationTimestamp"`
	Spec              faberv1beta1.PlaybookSpec   `json:"spec"`
	Status            faberv1beta1.PlaybookStatus `json:"status"`
}

// TrustPolicyView is the read-only API representation of a TrustPolicy CR.
type TrustPolicyView struct {
	Name              string                         `json:"name"`
	Namespace         string                         `json:"namespace"`
	CreationTimestamp metav1.Time                    `json:"creationTimestamp"`
	Spec              faberv1beta1.TrustPolicySpec   `json:"spec"`
	Status            faberv1beta1.TrustPolicyStatus `json:"status"`
}

// StarterPresetView is the read-only API representation of an embedded catalog starter recipe.
type StarterPresetView struct {
	Name           string             `json:"name"`
	Title          string             `json:"title"`
	Description    string             `json:"description"`
	Tier           catalog.Tier       `json:"tier"`
	DefaultTrust   string             `json:"defaultTrust"`
	RBACRules      []catalog.RBACRule `json:"rbacRules,omitempty"`
	HelmRBACValues string             `json:"helmRbacValues,omitempty"`
	SampleYAML     string             `json:"sampleYaml"`
}

// SystemPauseRequest is the JSON payload accepted by POST /api/v1/system/pause.
type SystemPauseRequest struct {
	Paused bool   `json:"paused"`
	Reason string `json:"reason,omitempty"`
}

// RepositoryView is the read-only API representation of a Repository CR.
type RepositoryView struct {
	Name               string                        `json:"name"`
	Namespace          string                        `json:"namespace"`
	CreationTimestamp  metav1.Time                   `json:"creationTimestamp"`
	EffectiveDenyPaths []string                      `json:"effectiveDenyPaths"`
	Forge              faberv1beta1.ResolvedForge    `json:"forge"`
	Spec               faberv1beta1.RepositorySpec   `json:"spec"`
	Status             faberv1beta1.RepositoryStatus `json:"status"`
}

// Server serves /api/v1/* REST and SSE endpoints, optional /webhooks/* trigger
// endpoints and implements controller-runtime's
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
	memoryEnabled     bool
	now               func() time.Time
	logger            *slog.Logger
	mux               *http.ServeMux
	handler           http.Handler
}

// NewServer creates a new HTTP API server backed by Store.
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
		memoryEnabled:     cfg.MemoryEnabled,
		now:               nowFn,
		logger:            logger,
		mux:               http.NewServeMux(),
	}
	s.registerRoutes()
	s.handler = s.uiOriginMiddleware(s.auth.middleware(s.mux))
	return s, nil
}

// uiOriginMiddleware enforces the console switches for requests that carry
// X-Faber-Origin: ui, which the Proba console sends on every API call.
// --ui-enabled=false refuses all Proba traffic so the API serves only
// faberctl, CRDs and direct API clients. --ui-read-only refuses Proba
// mutations while keeping reads available.
func (s *Server) uiOriginMiddleware(next http.Handler) http.Handler {
	if !s.uiDisabled && !s.uiReadOnly {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fromUI := strings.EqualFold(strings.TrimSpace(r.Header.Get(HeaderFaberOrigin)), string(faberv1beta1.TriggerOriginUI))
		if fromUI && s.uiDisabled {
			s.writeJSON(w, http.StatusForbidden, map[string]string{
				"error": "Proba console access is disabled on this controller (--ui-enabled=false), use faberctl or CRDs",
			})
			return
		}
		if fromUI && s.uiReadOnly && isMutatingHTTPMethod(r.Method) && !isPureReadOnlyPostEndpoint(r) {
			s.writeJSON(w, http.StatusForbidden, map[string]string{
				"error": "UI is running in read-only mode, use faberctl or CRDs for mutations",
			})
			return
		}
		next.ServeHTTP(w, r)
	})
}

var _ manager.LeaderElectionRunnable = (*Server)(nil)

// NeedLeaderElection returns false so the HTTP API, webhooks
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
		s.logger.Info("starting HTTP API server", slog.String("addr", s.bindAddress))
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
	s.mux.HandleFunc("GET /api/v1/automations", s.handleListPolicies)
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
	s.mux.HandleFunc("GET /api/v1/connectors", s.handleListConnectors)
	s.mux.HandleFunc("GET /api/v1/playbooks", s.handleListPlaybooks)
	s.mux.HandleFunc("GET /api/v1/trustpolicies", s.handleListTrustPolicies)
	s.mux.HandleFunc("GET /api/v1/scorecard", s.handleScorecard)
	s.mux.HandleFunc("GET /api/v1/learning", s.handleGetLearning)
	s.mux.HandleFunc("POST /api/v1/learning/propose", s.handleProposeLearning)
	s.mux.HandleFunc("GET /api/v1/memory", s.handleListMemory)
	s.mux.HandleFunc("POST /api/v1/memory/{id}/promote", s.handlePromoteMemory)
	s.mux.HandleFunc("DELETE /api/v1/memory/{id}", s.handleDeleteMemory)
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

	// The Proba console is served by its own image, so every other path is a JSON 404.
	s.mux.HandleFunc("/", s.handleAPINotFound)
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
	if code, msg := s.auth.authorizeRead(r.Context(), "list", "automationruns", ns, ""); code != 0 {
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
	targetNS, code, msg := s.authorizeAndResolveListNamespaces(r.Context(), "automationruns", "")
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
	var items []faberv1beta1.Automation
	for _, ns := range targetNamespaces {
		var list faberv1beta1.AutomationList
		if err := s.k8sReader.List(ctx, &list, listOptionsForNamespace(ns)...); err != nil {
			s.logger.Warn("list Automations for overview failed", slog.String("namespace", ns), slog.Any("error", err))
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
		repoName := primaryAutomationRepoName(item)
		if idx, ok := known[item.Name]; ok {
			stats.Policies[idx].Configured = &configuredTrue
			stats.Policies[idx].Suspended = item.Spec.Suspended
			if stats.Policies[idx].RepoName == "" {
				stats.Policies[idx].RepoName = repoName
			}
			continue
		}
		stats.Policies = append(stats.Policies, store.PolicySummary{
			PolicyName: item.Name,
			RepoName:   repoName,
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
	targetNS, code, msg := s.authorizeAndResolveListNamespaces(r.Context(), "automationruns", ns)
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
	items := s.joinRunRecords(r.Context(), runs)
	s.writeJSON(w, http.StatusOK, map[string]any{
		"items": items,
		"count": len(items),
	})
}

// RunListItem is a store run joined with the compact trust decision, evidence
// and verification record from its AutomationRun status when the CR still
// exists. Old runs whose CR expired keep only the store fields.
type RunListItem struct {
	store.Run
	TrustDecision *faberv1beta1.TrustDecisionStatus `json:"trustDecision,omitempty"`
	Evidence      *faberv1beta1.EvidenceStatus      `json:"evidence,omitempty"`
	Verification  *faberv1beta1.VerificationStatus  `json:"verification,omitempty"`
}

func (s *Server) joinRunRecords(ctx context.Context, runs []store.Run) []RunListItem {
	items := make([]RunListItem, len(runs))
	namespaces := map[string]struct{}{}
	for i := range runs {
		items[i] = RunListItem{Run: runs[i]}
		if runs[i].Namespace != "" {
			namespaces[runs[i].Namespace] = struct{}{}
		}
	}
	if s.k8sReader == nil || len(items) == 0 {
		return items
	}
	statuses := map[string]*faberv1beta1.AutomationRunStatus{}
	for ns := range namespaces {
		var list faberv1beta1.AutomationRunList
		if err := s.k8sReader.List(ctx, &list, client.InNamespace(ns)); err != nil {
			s.logger.Warn("list AutomationRuns for run records failed", slog.String("namespace", ns), slog.Any("error", err))
			continue
		}
		for j := range list.Items {
			statuses[list.Items[j].Namespace+"/"+list.Items[j].Name] = &list.Items[j].Status
		}
	}
	for i := range items {
		if st, ok := statuses[items[i].Namespace+"/"+items[i].Name]; ok {
			items[i].TrustDecision = st.TrustDecision
			items[i].Evidence = st.Evidence
			items[i].Verification = st.Verification
		}
	}
	return items
}

func (s *Server) handleGetRun(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	run, err := s.store.GetRun(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		if code, msg := s.auth.authorizeRead(r.Context(), "get", "automationruns", "", ""); code != 0 {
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
	if code, msg := s.auth.authorizeRead(r.Context(), "get", "automationruns", run.Namespace, run.Name); code != 0 {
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
	if s.k8sReader != nil && run.Namespace != "" && run.Name != "" {
		var cr faberv1beta1.AutomationRun
		if crErr := s.k8sReader.Get(r.Context(), client.ObjectKey{Namespace: run.Namespace, Name: run.Name}, &cr); crErr == nil {
			if cr.Status.TrustDecision != nil {
				payload["trustDecision"] = cr.Status.TrustDecision
			}
			if cr.Status.Evidence != nil {
				payload["evidence"] = cr.Status.Evidence
			}
			if cr.Status.Verification != nil {
				payload["verification"] = cr.Status.Verification
			}
			if len(cr.Status.ActionResults) > 0 {
				payload["actionResults"] = cr.Status.ActionResults
			}
		} else if !apierrors.IsNotFound(crErr) {
			s.logger.Warn("load AutomationRun record for run detail failed", slog.String("run_id", id), slog.Any("error", crErr))
		}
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
		if code, msg := s.auth.authorizeRead(r.Context(), "get", "automationruns", "", ""); code != 0 {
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
	if code, msg := s.auth.authorizeRead(r.Context(), "get", "automationruns", artNS, artRunName); code != 0 {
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
	targetNS, code, msg := s.authorizeAndResolveListNamespaces(r.Context(), "automations", ns)
	if code != 0 {
		s.writeJSON(w, code, map[string]string{"error": msg})
		return
	}
	if s.k8sReader == nil {
		s.writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "kubernetes reader is not configured"})
		return
	}

	var autoItems []faberv1beta1.Automation
	playbooksByKey := make(map[string]*faberv1beta1.Playbook)
	connectorsByKey := make(map[string]*faberv1beta1.Connector)
	defaultLLMByNS := make(map[string]*faberv1beta1.Connector)
	defaultLLMCountByNS := make(map[string]int)

	for _, queryNS := range targetNS {
		opts := listOptionsForNamespace(queryNS)
		var list faberv1beta1.AutomationList
		if err := s.k8sReader.List(r.Context(), &list, opts...); err != nil {
			s.logger.Error("list Automations failed", slog.String("namespace", queryNS), slog.Any("error", err))
			s.writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to list automations"})
			return
		}
		autoItems = append(autoItems, list.Items...)

		var pbList faberv1beta1.PlaybookList
		if err := s.k8sReader.List(r.Context(), &pbList, opts...); err == nil {
			for i := range pbList.Items {
				pb := pbList.Items[i].DeepCopy()
				playbooksByKey[pb.Namespace+"/"+pb.Name] = pb
			}
		}
		var connList faberv1beta1.ConnectorList
		if err := s.k8sReader.List(r.Context(), &connList, opts...); err == nil {
			for i := range connList.Items {
				conn := connList.Items[i].DeepCopy()
				connectorsByKey[conn.Namespace+"/"+conn.Name] = conn
				if conn.Spec.Type == faberv1beta1.ConnectorTypeLLM && conn.Spec.Default {
					defaultLLMCountByNS[conn.Namespace]++
					defaultLLMByNS[conn.Namespace] = conn
				}
			}
		}
	}

	items := make([]PolicyView, 0, len(autoItems))
	for i := range autoItems {
		auto := autoItems[i]
		view := PolicyView{
			Name:              auto.Name,
			Namespace:         auto.Namespace,
			CreationTimestamp: auto.CreationTimestamp,
			Spec:              auto.Spec,
			Status:            auto.Status,
		}

		var pb *faberv1beta1.Playbook
		if auto.Spec.PlaybookRef != nil && strings.TrimSpace(auto.Spec.PlaybookRef.Name) != "" {
			pb = playbooksByKey[auto.Namespace+"/"+strings.TrimSpace(auto.Spec.PlaybookRef.Name)]
		}

		if auto.Spec.Overrides != nil && strings.TrimSpace(auto.Spec.Overrides.Model) != "" {
			view.EffectiveModel = strings.TrimSpace(auto.Spec.Overrides.Model)
		} else {
			var llmConn *faberv1beta1.Connector
			if auto.Spec.Overrides != nil && auto.Spec.Overrides.ModelConnectorRef != nil && strings.TrimSpace(auto.Spec.Overrides.ModelConnectorRef.Name) != "" {
				llmConn = connectorsByKey[auto.Namespace+"/"+strings.TrimSpace(auto.Spec.Overrides.ModelConnectorRef.Name)]
			} else if defaultLLMCountByNS[auto.Namespace] == 1 {
				llmConn = defaultLLMByNS[auto.Namespace]
			}
			if llmConn != nil && llmConn.Spec.Config != nil {
				view.EffectiveModel = strings.TrimSpace(llmConn.Spec.Config["defaultModel"])
			}
		}

		if auto.Spec.Overrides != nil && auto.Spec.Overrides.Limits != nil {
			view.EffectiveLimits = auto.Spec.Overrides.Limits.DeepCopy()
		} else if pb != nil && pb.Spec.Limits != nil {
			view.EffectiveLimits = pb.Spec.Limits.DeepCopy()
		}

		if pb != nil {
			if len(pb.Spec.Routes) > 0 {
				view.EffectiveRoutes = append([]faberv1beta1.PlaybookRoute(nil), pb.Spec.Routes...)
			}
			if len(pb.Spec.Triggers) > 0 {
				view.EffectiveTriggers = append([]faberv1beta1.PlaybookTrigger(nil), pb.Spec.Triggers...)
			}
		}

		for _, ref := range auto.Spec.Notify {
			if conn, ok := connectorsByKey[auto.Namespace+"/"+strings.TrimSpace(ref.Name)]; ok {
				view.EffectiveNotifications = append(view.EffectiveNotifications, EffectiveNotificationView{
					Name:         conn.Name,
					Type:         conn.Spec.Type,
					URL:          sanitizeNotificationURL(conn.Spec.Type, conn.Spec.URL),
					RoomID:       conn.Spec.Config["roomId"],
					HasSecretRef: conn.Spec.SecretRef != nil,
				})
			}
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
	if _, code, msg := s.authorizeAndResolveListNamespaces(r.Context(), "automations", ns); code != 0 {
		s.writeJSON(w, code, map[string]string{"error": msg})
		return
	}
	if ns == "" {
		ns = "faber"
	}
	repo := strings.TrimSpace(r.URL.Query().Get("repo"))
	snap := catalog.EmbeddedCoreCatalog()
	items := make([]StarterPresetView, 0)
	for _, b := range snap.Bundles {
		if b.Pack.Metadata.Category != catalog.CategoryPlaybooks {
			continue
		}
		params := map[string]string{
			"name":      b.Pack.Metadata.Name,
			"namespace": ns,
		}
		if repo != "" && b.Pack.DefaultTrustMode() != catalog.TrustModeObserve {
			params["repositoryRef"] = repo
		}
		rendered, err := catalog.RenderPack(b, params, b.SourceRef, b.Digest)
		if err != nil {
			continue
		}
		items = append(items, StarterPresetView{
			Name:           b.Pack.Metadata.Name,
			Title:          b.Pack.Metadata.Title,
			Description:    b.Pack.Metadata.Description,
			Tier:           b.Pack.Spec.Tier,
			DefaultTrust:   b.Pack.DefaultTrustMode(),
			RBACRules:      rendered.RBACDelta.Read,
			HelmRBACValues: rendered.RBACDelta.HelmRBACValues,
			SampleYAML:     rendered.YAML,
		})
	}
	s.writeJSON(w, http.StatusOK, map[string]any{
		"items": items,
		"count": len(items),
	})
}

func (s *Server) handleListConnectors(w http.ResponseWriter, r *http.Request) {
	ns := strings.TrimSpace(r.URL.Query().Get("namespace"))
	targetNS, code, msg := s.authorizeAndResolveListNamespaces(r.Context(), "connectors", ns)
	if code != 0 {
		s.writeJSON(w, code, map[string]string{"error": msg})
		return
	}
	if s.k8sReader == nil {
		s.writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "kubernetes reader is not configured"})
		return
	}

	items := make([]ConnectorView, 0)
	for _, queryNS := range targetNS {
		var list faberv1beta1.ConnectorList
		if err := s.k8sReader.List(r.Context(), &list, listOptionsForNamespace(queryNS)...); err != nil {
			s.logger.Error("list Connectors failed", slog.String("namespace", queryNS), slog.Any("error", err))
			s.writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to list connectors"})
			return
		}
		for i := range list.Items {
			conn := list.Items[i]
			items = append(items, ConnectorView{
				Name:              conn.Name,
				Namespace:         conn.Namespace,
				Type:              conn.Spec.Type,
				Default:           conn.Spec.Default,
				Ready:             conn.Status.Ready,
				CreationTimestamp: conn.CreationTimestamp,
				Spec:              conn.Spec,
				Status:            conn.Status,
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

func (s *Server) handleListPlaybooks(w http.ResponseWriter, r *http.Request) {
	ns := strings.TrimSpace(r.URL.Query().Get("namespace"))
	targetNS, code, msg := s.authorizeAndResolveListNamespaces(r.Context(), "playbooks", ns)
	if code != 0 {
		s.writeJSON(w, code, map[string]string{"error": msg})
		return
	}
	if s.k8sReader == nil {
		s.writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "kubernetes reader is not configured"})
		return
	}

	items := make([]PlaybookView, 0)
	for _, queryNS := range targetNS {
		var list faberv1beta1.PlaybookList
		if err := s.k8sReader.List(r.Context(), &list, listOptionsForNamespace(queryNS)...); err != nil {
			s.logger.Error("list Playbooks failed", slog.String("namespace", queryNS), slog.Any("error", err))
			s.writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to list playbooks"})
			return
		}
		for i := range list.Items {
			pb := list.Items[i]
			items = append(items, PlaybookView{
				Name:              pb.Name,
				Namespace:         pb.Namespace,
				CreationTimestamp: pb.CreationTimestamp,
				Spec:              pb.Spec,
				Status:            pb.Status,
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

func (s *Server) handleListTrustPolicies(w http.ResponseWriter, r *http.Request) {
	ns := strings.TrimSpace(r.URL.Query().Get("namespace"))
	targetNS, code, msg := s.authorizeAndResolveListNamespaces(r.Context(), "trustpolicies", ns)
	if code != 0 {
		s.writeJSON(w, code, map[string]string{"error": msg})
		return
	}
	if s.k8sReader == nil {
		s.writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "kubernetes reader is not configured"})
		return
	}

	items := make([]TrustPolicyView, 0)
	for _, queryNS := range targetNS {
		var list faberv1beta1.TrustPolicyList
		if err := s.k8sReader.List(r.Context(), &list, listOptionsForNamespace(queryNS)...); err != nil {
			s.logger.Error("list TrustPolicies failed", slog.String("namespace", queryNS), slog.Any("error", err))
			s.writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to list trust policies"})
			return
		}
		for i := range list.Items {
			tp := list.Items[i]
			items = append(items, TrustPolicyView{
				Name:              tp.Name,
				Namespace:         tp.Namespace,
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

func sanitizeNotificationURL(connType faberv1beta1.ConnectorType, raw string) string {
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
	if connType == faberv1beta1.ConnectorTypeSlack {
		if parsed.Path != "" && parsed.Path != "/" {
			return parsed.Scheme + "://" + parsed.Host + "/[REDACTED]"
		}
	}
	return parsed.String()
}

func (s *Server) handleListRepositories(w http.ResponseWriter, r *http.Request) {
	ns := strings.TrimSpace(r.URL.Query().Get("namespace"))
	targetNS, code, msg := s.authorizeAndResolveListNamespaces(r.Context(), "repositories", ns)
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
		var list faberv1beta1.RepositoryList
		if err := s.k8sReader.List(r.Context(), &list, listOptionsForNamespace(queryNS)...); err != nil {
			s.logger.Error("list Repositories failed", slog.String("namespace", queryNS), slog.Any("error", err))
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
	if code, msg := s.auth.authorizeRead(r.Context(), "list", "automationruns", evNS, ""); code != 0 {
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

func (s *Server) handleScorecard(w http.ResponseWriter, r *http.Request) {
	ns := strings.TrimSpace(r.URL.Query().Get("namespace"))
	targetNS, code, msg := s.authorizeAndResolveListNamespaces(r.Context(), "automationruns", ns)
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

	format := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("format")))
	if format == "" {
		format = "json"
	}
	if format != "json" && format != "markdown" && format != "md" {
		s.writeJSON(w, http.StatusBadRequest, map[string]string{"error": "format must be json or markdown"})
		return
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
			emptyCard := store.ShadowScorecard{
				WindowDays:              days,
				SaaSBenchmarkPerRunUSD:  store.DefaultSaaSBenchmarkPerRunUSD,
				HumanAckBaselineSeconds: store.DefaultHumanAckBaselineSeconds,
				ByPolicy:                []store.PolicyShadowSummary{},
			}
			s.writeScorecardResponse(w, emptyCard, format)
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
	s.writeScorecardResponse(w, card, format)
}

func (s *Server) writeScorecardResponse(w http.ResponseWriter, card store.ShadowScorecard, format string) {
	if format == "markdown" || format == "md" {
		w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="faber-scorecard-%dd.md"`, card.WindowDays))
		w.WriteHeader(http.StatusOK)
		// #nosec G705 -- Markdown attachment served as text/markdown with nosniff, not HTML
		if _, err := w.Write([]byte(store.FormatShadowScorecardMarkdown(card))); err != nil {
			s.logger.Debug("write scorecard markdown failed", slog.Any("error", err))
		}
		return
	}
	s.writeJSON(w, http.StatusOK, card)
}

func (s *Server) handleGetLearning(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	ns := strings.TrimSpace(q.Get("namespace"))
	repo := strings.TrimSpace(q.Get("repo"))

	targetNS, code, msg := s.authorizeAndResolveListNamespaces(r.Context(), "repositories", ns)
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
				var repo faberv1beta1.Repository
				if err := s.k8sReader.Get(ctx, client.ObjectKey{Namespace: ns, Name: repoName}, &repo); err == nil {
					matches = append(matches, ns)
				}
			}
		} else {
			var list faberv1beta1.RepositoryList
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
	if _, code, msg := s.authorizeAndResolveListNamespaces(r.Context(), "automations", ""); code != 0 {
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

func (s *Server) setSystemPauseInternal(ctx context.Context, paused bool, reason, actor string, origin faberv1beta1.TriggerOrigin) (store.SystemPauseState, error) {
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
