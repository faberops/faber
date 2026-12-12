package ui

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/observability"
	"github.com/faberops/faber/internal/operator/trigger"
	"github.com/faberops/faber/internal/store"
	"github.com/faberops/faber/internal/upgrades"
)

// UpgradeTriggerer triggers immediate soak-bypassing upgrade runs and surfaces
// live cluster pre-flight scan snapshots. *trigger.DependencyScanPoller implements this interface.
type UpgradeTriggerer interface {
	TriggerPackageNow(ctx context.Context, namespace, automationName, repo, packageName, targetVersion string, authorize func(context.Context, *faberv1beta1.Automation) error) (*faberv1beta1.AutomationRun, error)
	PackageHealthSnapshots(namespace string) []trigger.PackageScanSnapshot
	UpgradeConcurrencyHolds(namespace string) []trigger.UpgradeConcurrencyHold
}

// soakStatusUnknown marks an observation whose soak deadline could not be
// resolved. Such an entry must never be reported as ready.
const soakStatusUnknown = "unknown"

// UpgradeObservationView enriches a stored PackageObservation with live soak status
// and cluster-aware pre-flight health signals for Proba and faberctl.
type UpgradeObservationView struct {
	TenantNamespace    string     `json:"tenantNamespace"`
	Repo               string     `json:"repo"`
	Manager            string     `json:"manager"`
	PackageName        string     `json:"packageName"`
	CurrentVersion     string     `json:"currentVersion,omitempty"`
	Version            string     `json:"version"`
	Digest             string     `json:"digest,omitempty"`
	UpdateType         string     `json:"updateType,omitempty"`
	FirstSeenAt        time.Time  `json:"firstSeenAt"`
	ReleasePublishedAt *time.Time `json:"releasePublishedAt,omitempty"`
	UpdatedAt          time.Time  `json:"updatedAt"`
	SoakStatus         string     `json:"soakStatus"`
	SoakRemainingSec   int64      `json:"soakRemainingSeconds"`
	SoakReadyAt        *time.Time `json:"soakReadyAt,omitempty"`
	ClusterHealth      string     `json:"clusterHealth"`
	PreflightReason    string     `json:"preflightReason,omitempty"`
	ExternallyExposed  bool       `json:"externallyExposed,omitempty"`
	ActiveCVEs         []string   `json:"activeCves,omitempty"`
	BypassSoak         bool       `json:"bypassSoak,omitempty"`
	BypassSoakReason   string     `json:"bypassSoakReason,omitempty"`
	AutomationName     string     `json:"automationName,omitempty"`
}

// UpgradeActiveRunView summarizes an active or open-PR upgrade AutomationRun.
type UpgradeActiveRunView struct {
	RunID               string    `json:"runId"`
	Name                string    `json:"name"`
	Namespace           string    `json:"namespace"`
	Automation          string    `json:"automation"`
	Repo                string    `json:"repo,omitempty"`
	PackageName         string    `json:"packageName,omitempty"`
	UpdateType          string    `json:"updateType,omitempty"`
	Phase               string    `json:"phase"`
	PRURL               string    `json:"prUrl,omitempty"`
	PRNumber            int       `json:"prNumber,omitempty"`
	PRState             string    `json:"prState,omitempty"`
	PRBranch            string    `json:"prBranch,omitempty"`
	VerdictDigest       string    `json:"verdictDigest,omitempty"`
	VerificationState   string    `json:"verificationState,omitempty"`
	RevertPRURL         string    `json:"revertPrUrl,omitempty"`
	QuarantinedVersions []string  `json:"quarantinedVersions,omitempty"`
	AITLDecision        string    `json:"aitlDecision,omitempty"`
	StartedAt           time.Time `json:"startedAt"`
}

// UpgradesSummary aggregates high-level upgrade queue counters.
type UpgradesSummary struct {
	Observations int `json:"observations"`
	Soaking      int `json:"soaking"`
	Ready        int `json:"ready"`
	Deferred     int `json:"deferred"`
	Unknown      int `json:"unknown"`
	ActiveRuns   int `json:"activeRuns"`
	OpenPRs      int `json:"openPrs"`
	Quarantines  int `json:"quarantines"`
}

// UpgradesListResponse is returned by GET /api/v1/upgrades.
type UpgradesListResponse struct {
	Observations     []UpgradeObservationView         `json:"observations"`
	ActiveRuns       []UpgradeActiveRunView           `json:"activeRuns"`
	Quarantines      []store.VersionQuarantine        `json:"quarantines"`
	Summary          UpgradesSummary                  `json:"summary"`
	ConcurrencyHolds []trigger.UpgradeConcurrencyHold `json:"concurrencyHolds,omitempty"`
}

// UpgradeQuarantineRequest is the JSON body accepted by POST /api/v1/upgrades/quarantine.
type UpgradeQuarantineRequest struct {
	Namespace   string     `json:"namespace,omitempty"`
	Repo        string     `json:"repo"`
	PackageName string     `json:"packageName"`
	Version     string     `json:"version"`
	Reason      string     `json:"reason,omitempty"`
	RunID       string     `json:"runId,omitempty"`
	TTL         string     `json:"ttl,omitempty"`
	ExpiresAt   *time.Time `json:"expiresAt,omitempty"`
}

// UpgradeQuarantineDeleteResponse is returned by DELETE /api/v1/upgrades/quarantine/{id}.
type UpgradeQuarantineDeleteResponse struct {
	Status string `json:"status"`
	ID     string `json:"id"`
}

// UpgradeTriggerRequest is the JSON body accepted by POST /api/v1/upgrades/trigger.
type UpgradeTriggerRequest struct {
	Namespace     string `json:"namespace,omitempty"`
	Automation    string `json:"automation,omitempty"`
	Repo          string `json:"repo,omitempty"`
	PackageName   string `json:"packageName"`
	TargetVersion string `json:"targetVersion,omitempty"`
}

// UpgradeTriggerResponse is returned by POST /api/v1/upgrades/trigger.
type UpgradeTriggerResponse struct {
	Status        string `json:"status"`
	Namespace     string `json:"namespace"`
	Automation    string `json:"automation"`
	RunName       string `json:"runName"`
	PackageName   string `json:"packageName"`
	TargetVersion string `json:"targetVersion,omitempty"`
}

func (s *Server) handleListUpgrades(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	reqNS := strings.TrimSpace(q.Get("namespace"))
	repoFilter := strings.TrimSpace(q.Get("repo"))
	pkgFilter := strings.TrimSpace(q.Get("package"))
	mgrFilter := strings.TrimSpace(q.Get("manager"))

	includeExpired := false
	if rawInc := strings.TrimSpace(q.Get("includeExpired")); rawInc != "" {
		parsed, err := strconv.ParseBool(rawInc)
		if err != nil {
			s.writeJSON(w, http.StatusBadRequest, map[string]string{"error": "includeExpired must be a boolean"})
			return
		}
		includeExpired = parsed
	}

	limit := 200
	if rawLimit := strings.TrimSpace(q.Get("limit")); rawLimit != "" {
		parsed, err := strconv.Atoi(rawLimit)
		if err != nil || parsed < 1 || parsed > 1000 {
			s.writeJSON(w, http.StatusBadRequest, map[string]string{"error": "limit must be an integer between 1 and 1000"})
			return
		}
		limit = parsed
	}

	targetNS, code, msg := s.authorizeAndResolveListNamespaces(r.Context(), "automations", reqNS)
	if code != 0 {
		s.writeJSON(w, code, map[string]string{"error": msg})
		return
	}

	queryNamespaces := s.resolveUpgradeQueryNamespaces(r.Context(), targetNS)
	now := s.now().UTC()

	// Build snapshot lookup from live DependencyScanPoller when attached.
	snapMap := make(map[string]trigger.PackageScanSnapshot)
	var concurrencyHolds []trigger.UpgradeConcurrencyHold
	if s.upgradeTriggerer != nil {
		for _, ns := range queryNamespaces {
			for _, hold := range s.upgradeTriggerer.UpgradeConcurrencyHolds(ns) {
				if repoFilter == "" || strings.EqualFold(hold.Repo, repoFilter) {
					concurrencyHolds = append(concurrencyHolds, hold)
				}
			}
			for _, sn := range s.upgradeTriggerer.PackageHealthSnapshots(ns) {
				k := fmt.Sprintf("%s|%s|%s|%s", sn.TenantNamespace, sn.Repo, sn.Manager, sn.PackageName)
				snapMap[k] = sn
				if tv := strings.TrimSpace(sn.TargetVersion); tv != "" {
					snapMap[k+"|"+tv] = sn
				}
			}
		}
	}

	minAgeLookup := s.loadUpgradeSoakAgeLookup(r.Context(), queryNamespaces)

	observations := make([]UpgradeObservationView, 0)
	quarantines := make([]store.VersionQuarantine, 0)

	for _, ns := range queryNamespaces {
		obsList, err := s.store.ListPackageObservations(r.Context(), store.PackageObservationFilter{
			TenantNamespace: ns,
			Repo:            repoFilter,
			Manager:         mgrFilter,
			PackageName:     pkgFilter,
			Limit:           limit,
		})
		if err != nil {
			s.logger.Error("list package observations failed", slog.String("namespace", ns), slog.Any("error", err))
			s.writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to list upgrade observations"})
			return
		}
		for _, obs := range obsList {
			view := buildUpgradeObservationView(obs, snapMap, minAgeLookup, now)
			observations = append(observations, view)
		}

		qList, err := s.store.ListVersionQuarantines(r.Context(), store.VersionQuarantineFilter{
			TenantNamespace: ns,
			Repo:            repoFilter,
			PackageName:     pkgFilter,
			IncludeExpired:  includeExpired,
			Now:             now,
			Limit:           limit,
		})
		if err != nil {
			s.logger.Error("list version quarantines failed", slog.String("namespace", ns), slog.Any("error", err))
			s.writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to list version quarantines"})
			return
		}
		quarantines = append(quarantines, qList...)
	}

	activeRuns := s.collectActiveUpgradeRuns(r.Context(), queryNamespaces, repoFilter, pkgFilter, limit)

	summary := UpgradesSummary{
		Observations: len(observations),
		ActiveRuns:   len(activeRuns),
		Quarantines:  len(quarantines),
	}
	for _, obs := range observations {
		switch obs.SoakStatus {
		case "soaking":
			summary.Soaking++
		case "deferred":
			summary.Deferred++
		case soakStatusUnknown:
			summary.Unknown++
		default:
			summary.Ready++
		}
	}
	for _, run := range activeRuns {
		if strings.EqualFold(run.PRState, string(faberv1beta1.PullRequestStateOpen)) {
			summary.OpenPRs++
		}
	}

	s.writeJSON(w, http.StatusOK, UpgradesListResponse{
		Observations:     observations,
		ActiveRuns:       activeRuns,
		Quarantines:      quarantines,
		Summary:          summary,
		ConcurrencyHolds: concurrencyHolds,
	})
}

func (s *Server) handleAddUpgradeQuarantine(w http.ResponseWriter, r *http.Request) {
	var req UpgradeQuarantineRequest
	if err := decodeOptionalJSONBody(r.Body, &req); err != nil {
		s.writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	req.Repo = strings.TrimSpace(req.Repo)
	req.PackageName = strings.TrimSpace(req.PackageName)
	req.Version = strings.TrimSpace(req.Version)
	req.Reason = strings.TrimSpace(req.Reason)
	req.RunID = strings.TrimSpace(req.RunID)

	if req.Repo == "" {
		s.writeJSON(w, http.StatusBadRequest, map[string]string{"error": "repo is required"})
		return
	}
	if req.PackageName == "" {
		s.writeJSON(w, http.StatusBadRequest, map[string]string{"error": "packageName is required"})
		return
	}
	if req.Version == "" {
		s.writeJSON(w, http.StatusBadRequest, map[string]string{"error": "version is required"})
		return
	}

	ns := s.resolveUpgradeMutationNamespace(strings.TrimSpace(req.Namespace))
	if len(s.watchNamespaces) > 0 && !s.isWatchedNamespace(ns) {
		s.writeJSON(w, http.StatusForbidden, map[string]string{
			"error": fmt.Sprintf("namespace %q is not watched by this controller", ns),
		})
		return
	}
	if code, msg := s.auth.authorizeMutation(r.Context(), "create", ns, ""); code != 0 {
		s.writeJSON(w, code, map[string]string{"error": msg})
		return
	}

	now := s.now().UTC()
	var expiresAt *time.Time
	if req.ExpiresAt != nil && !req.ExpiresAt.IsZero() {
		t := req.ExpiresAt.UTC()
		expiresAt = &t
	} else if ttlStr := strings.TrimSpace(req.TTL); ttlStr != "" {
		dur, err := time.ParseDuration(ttlStr)
		if err != nil || dur <= 0 {
			s.writeJSON(w, http.StatusBadRequest, map[string]string{"error": "ttl must be a positive Go duration (for example 168h)"})
			return
		}
		t := now.Add(dur)
		expiresAt = &t
	}

	q := store.VersionQuarantine{
		TenantNamespace: ns,
		Repo:            req.Repo,
		PackageName:     req.PackageName,
		Version:         req.Version,
		Reason:          req.Reason,
		RunID:           req.RunID,
		CreatedAt:       now,
		ExpiresAt:       expiresAt,
	}
	if err := s.store.AddVersionQuarantine(r.Context(), &q); err != nil {
		s.logger.Error("add version quarantine failed", slog.Any("error", err))
		s.writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to record version quarantine"})
		return
	}

	origin := parseRequestOrigin(r)
	actor := s.resolveRequestActor(r.Context())
	s.audit.Record(observability.AuditEvent{
		EventType: observability.AuditEventUpgradeQuarantined,
		Namespace: q.TenantNamespace,
		RunID:     q.RunID,
		Actor:     actor,
		Outcome:   "quarantined",
		Reason:    q.Reason,
		Details: map[string]any{
			"id":          q.ID,
			"repo":        q.Repo,
			"packageName": q.PackageName,
			"version":     q.Version,
			"origin":      string(origin),
		},
	})

	s.writeJSON(w, http.StatusCreated, q)
}

func (s *Server) handleDeleteUpgradeQuarantine(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		s.writeJSON(w, http.StatusBadRequest, map[string]string{"error": "quarantine id is required"})
		return
	}

	existing, err := s.store.GetVersionQuarantine(r.Context(), id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			s.writeJSON(w, http.StatusNotFound, map[string]string{"error": "version quarantine not found"})
			return
		}
		s.logger.Error("get version quarantine for delete failed", slog.String("id", id), slog.Any("error", err))
		s.writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to load version quarantine"})
		return
	}

	if len(s.watchNamespaces) > 0 && !s.isWatchedNamespace(existing.TenantNamespace) {
		s.writeJSON(w, http.StatusForbidden, map[string]string{
			"error": fmt.Sprintf("namespace %q is not watched by this controller", existing.TenantNamespace),
		})
		return
	}
	if code, msg := s.auth.authorizeMutation(r.Context(), "delete", existing.TenantNamespace, existing.ID); code != 0 {
		s.writeJSON(w, code, map[string]string{"error": msg})
		return
	}

	if err := s.store.RemoveVersionQuarantineByID(r.Context(), existing.ID); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			s.writeJSON(w, http.StatusNotFound, map[string]string{"error": "version quarantine not found"})
			return
		}
		s.logger.Error("delete version quarantine failed", slog.String("id", id), slog.Any("error", err))
		s.writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to remove version quarantine"})
		return
	}

	origin := parseRequestOrigin(r)
	actor := s.resolveRequestActor(r.Context())
	s.audit.Record(observability.AuditEvent{
		EventType: observability.AuditEventUpgradeUnquarantined,
		Namespace: existing.TenantNamespace,
		Actor:     actor,
		Outcome:   "deleted",
		Details: map[string]any{
			"id":          existing.ID,
			"repo":        existing.Repo,
			"packageName": existing.PackageName,
			"version":     existing.Version,
			"origin":      string(origin),
		},
	})

	s.writeJSON(w, http.StatusOK, UpgradeQuarantineDeleteResponse{
		Status: "deleted",
		ID:     existing.ID,
	})
}

func (s *Server) handleTriggerUpgrade(w http.ResponseWriter, r *http.Request) {
	var req UpgradeTriggerRequest
	if err := decodeOptionalJSONBody(r.Body, &req); err != nil {
		s.writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	req.PackageName = strings.TrimSpace(req.PackageName)
	req.Automation = strings.TrimSpace(req.Automation)
	req.Repo = strings.TrimSpace(req.Repo)
	req.TargetVersion = strings.TrimSpace(req.TargetVersion)

	if req.PackageName == "" {
		s.writeJSON(w, http.StatusBadRequest, map[string]string{"error": "packageName is required"})
		return
	}

	ns := s.resolveUpgradeMutationNamespace(strings.TrimSpace(req.Namespace))
	if len(s.watchNamespaces) > 0 && !s.isWatchedNamespace(ns) {
		s.writeJSON(w, http.StatusForbidden, map[string]string{
			"error": fmt.Sprintf("namespace %q is not watched by this controller", ns),
		})
		return
	}
	if code, msg := s.auth.authorizeMutation(r.Context(), "create", ns, req.Automation); code != 0 {
		s.writeJSON(w, code, map[string]string{"error": msg})
		return
	}

	actor := s.resolveRequestActor(r.Context())
	principal, verified := PrincipalFromContext(r.Context())
	var denialStatus int
	authorize := func(ctx context.Context, auto *faberv1beta1.Automation) error {
		code, msg := s.authorizePolicyOwner(ctx, auto, "trigger", principal, verified, actor)
		if code != 0 {
			denialStatus = code
			return errors.New(msg)
		}
		return nil
	}

	var (
		run *faberv1beta1.AutomationRun
		err error
	)
	switch {
	case s.upgradeTriggerer != nil:
		run, err = s.upgradeTriggerer.TriggerPackageNow(r.Context(), ns, req.Automation, req.Repo, req.PackageName, req.TargetVersion, authorize)
	case s.k8sClient != nil && req.Automation != "":
		var auto faberv1beta1.Automation
		if err := s.k8sClient.Get(r.Context(), client.ObjectKey{Namespace: ns, Name: req.Automation}, &auto); err != nil {
			if apierrors.IsNotFound(err) {
				s.writeError(w, http.StatusNotFound, "automation not found")
			} else {
				s.writeError(w, http.StatusInternalServerError, "failed to load automation")
			}
			return
		}
		if err = authorize(r.Context(), &auto); err == nil {
			run, err = s.createDirectManualUpgradeRun(r.Context(), ns, req)
		}
	default:
		s.writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "upgrade triggerer is not configured"})
		return
	}
	if err != nil {
		if denialStatus != 0 {
			s.writeError(w, denialStatus, err.Error())
			return
		}
		s.logger.Warn("trigger immediate upgrade failed",
			slog.String("namespace", ns),
			slog.String("automation", req.Automation),
			slog.String("package", req.PackageName),
			slog.Any("error", err),
		)
		s.writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}

	origin := parseRequestOrigin(r)
	s.audit.Record(observability.AuditEvent{
		EventType: observability.AuditEventUpgradeTriggered,
		Namespace: run.Namespace,
		Policy:    run.Spec.AutomationRef.Name,
		RunID:     run.Name,
		Actor:     actor,
		Outcome:   "triggered",
		Details: map[string]any{
			"repo":          req.Repo,
			"packageName":   req.PackageName,
			"targetVersion": req.TargetVersion,
			"runName":       run.Name,
			"origin":        string(origin),
		},
	})

	s.writeJSON(w, http.StatusCreated, UpgradeTriggerResponse{
		Status:        "triggered",
		Namespace:     run.Namespace,
		Automation:    run.Spec.AutomationRef.Name,
		RunName:       run.Name,
		PackageName:   req.PackageName,
		TargetVersion: req.TargetVersion,
	})
}

func (s *Server) createDirectManualUpgradeRun(ctx context.Context, ns string, req UpgradeTriggerRequest) (*faberv1beta1.AutomationRun, error) {
	now := s.now().UTC()
	runIn := upgrades.RunInput{
		Repo:             req.Repo,
		Key:              fmt.Sprintf("%s@%s", req.PackageName, req.TargetVersion),
		Kind:             upgrades.UpgradeKindSingle,
		PackageName:      req.PackageName,
		UpdateType:       upgrades.UpdateTypeMinor,
		RequiresHITL:     true,
		SoakBypassed:     true,
		BypassSoakReason: "manual_trigger",
		ManualTrigger:    true,
		PreflightSignals: upgrades.PreflightSignals{
			Healthy:          true,
			BypassSoak:       true,
			BypassSoakReason: "manual_trigger",
		},
	}
	raw, err := json.Marshal(upgrades.BuildRunInputMap(runIn))
	if err != nil {
		return nil, err
	}
	run := &faberv1beta1.AutomationRun{
		ObjectMeta: metav1.ObjectMeta{
			GenerateName: req.Automation + "-upgrade-",
			Namespace:    ns,
			Labels: map[string]string{
				trigger.LabelAutomation:    req.Automation,
				trigger.LabelTriggerSource: trigger.TriggerSourceDependencyScan,
			},
		},
		Spec: faberv1beta1.AutomationRunSpec{
			AutomationRef: faberv1beta1.LocalObjectRef{Name: req.Automation},
			TriggerSource: trigger.TriggerSourceDependencyScan,
			DedupeKey:     fmt.Sprintf("upgrade-manual-%d", now.UnixNano()),
			Input:         &apiextensionsv1.JSON{Raw: raw},
		},
	}
	if err := s.k8sClient.Create(ctx, run); err != nil {
		return nil, err
	}
	return run, nil
}

func (s *Server) resolveUpgradeMutationNamespace(requestedNS string) string {
	if requestedNS != "" {
		return requestedNS
	}
	if len(s.watchNamespaces) > 0 {
		return s.watchNamespaces[0]
	}
	return "default"
}

func (s *Server) resolveUpgradeQueryNamespaces(ctx context.Context, targetNS []string) []string {
	nsSet := make(map[string]struct{})
	for _, ns := range targetNS {
		if trimmed := strings.TrimSpace(ns); trimmed != "" {
			nsSet[trimmed] = struct{}{}
		}
	}
	if len(nsSet) == 0 {
		// Cluster-wide read: discover namespaces from Automations and stored runs.
		if s.k8sReader != nil {
			var autos faberv1beta1.AutomationList
			if err := s.k8sReader.List(ctx, &autos); err == nil {
				for i := range autos.Items {
					if autos.Items[i].Namespace != "" {
						nsSet[autos.Items[i].Namespace] = struct{}{}
					}
				}
			}
		}
		if s.upgradeTriggerer != nil {
			for _, sn := range s.upgradeTriggerer.PackageHealthSnapshots("") {
				if sn.TenantNamespace != "" {
					nsSet[sn.TenantNamespace] = struct{}{}
				}
			}
		}
		if runs, err := s.store.ListRuns(ctx, store.RunFilter{Limit: 200}); err == nil {
			for _, r := range runs {
				if r.Namespace != "" {
					nsSet[r.Namespace] = struct{}{}
				}
			}
		}
		if len(nsSet) == 0 {
			nsSet["default"] = struct{}{}
		}
	}
	out := make([]string, 0, len(nsSet))
	for ns := range nsSet {
		out = append(out, ns)
	}
	sort.Strings(out)
	return out
}

type upgradeSoakAgeLookup struct {
	byAuto      map[string]*faberv1beta1.MinimumReleaseAgeConfig // key: ns/automationName
	byNamespace map[string]*faberv1beta1.MinimumReleaseAgeConfig // key: ns (fallback)
}

func (l *upgradeSoakAgeLookup) resolve(namespace, automationName string) *faberv1beta1.MinimumReleaseAgeConfig {
	if l == nil {
		return nil
	}
	ns := strings.TrimSpace(namespace)
	auto := strings.TrimSpace(automationName)
	if ns != "" && auto != "" {
		if cfg, ok := l.byAuto[ns+"/"+auto]; ok && cfg != nil {
			return cfg
		}
	}
	if ns != "" {
		if cfg, ok := l.byNamespace[ns]; ok && cfg != nil {
			return cfg
		}
	}
	return nil
}

func (s *Server) loadUpgradeSoakAgeLookup(ctx context.Context, namespaces []string) *upgradeSoakAgeLookup {
	lookup := &upgradeSoakAgeLookup{
		byAuto:      make(map[string]*faberv1beta1.MinimumReleaseAgeConfig),
		byNamespace: make(map[string]*faberv1beta1.MinimumReleaseAgeConfig),
	}
	if s.k8sReader == nil {
		return lookup
	}

	for _, ns := range namespaces {
		var pbList faberv1beta1.PlaybookList
		pbByName := make(map[string]*faberv1beta1.Playbook)
		pbByOCI := make(map[string]*faberv1beta1.Playbook)
		if err := s.k8sReader.List(ctx, &pbList, listOptionsForNamespace(ns)...); err == nil {
			sort.Slice(pbList.Items, func(i, j int) bool {
				return pbList.Items[i].Name < pbList.Items[j].Name
			})
			for i := range pbList.Items {
				pb := &pbList.Items[i]
				pbByName[pb.Name] = pb
				if pb.Spec.Source != nil && strings.TrimSpace(pb.Spec.Source.OCI) != "" {
					pbByOCI[strings.TrimSpace(pb.Spec.Source.OCI)] = pb
				}
				if _, hasNS := lookup.byNamespace[ns]; !hasNS {
					if cfg := extractPlaybookMinimumReleaseAge(pb); cfg != nil {
						lookup.byNamespace[ns] = cfg
					}
				}
			}
		}

		var autoList faberv1beta1.AutomationList
		if err := s.k8sReader.List(ctx, &autoList, listOptionsForNamespace(ns)...); err == nil {
			sort.Slice(autoList.Items, func(i, j int) bool {
				return autoList.Items[i].Name < autoList.Items[j].Name
			})
			for i := range autoList.Items {
				auto := &autoList.Items[i]
				var pb *faberv1beta1.Playbook
				if auto.Spec.PlaybookRef != nil && strings.TrimSpace(auto.Spec.PlaybookRef.Name) != "" {
					pb = pbByName[strings.TrimSpace(auto.Spec.PlaybookRef.Name)]
				} else if auto.Spec.Playbook != nil && strings.TrimSpace(auto.Spec.Playbook.OCI) != "" {
					pb = pbByOCI[strings.TrimSpace(auto.Spec.Playbook.OCI)]
				}
				cfg := extractPlaybookMinimumReleaseAge(pb)
				if cfg != nil {
					lookup.byAuto[ns+"/"+auto.Name] = cfg
					if !auto.Spec.Suspended {
						lookup.byNamespace[ns] = cfg
					}
				}
			}
		}
	}
	return lookup
}

func extractPlaybookMinimumReleaseAge(pb *faberv1beta1.Playbook) *faberv1beta1.MinimumReleaseAgeConfig {
	if pb == nil {
		return nil
	}
	for _, trig := range pb.Spec.Triggers {
		if trig.DependencyScan != nil {
			if trig.DependencyScan.MinimumReleaseAge != nil {
				return trig.DependencyScan.MinimumReleaseAge.DeepCopy()
			}
			// Return a non-nil empty config so EffectiveForUpdateType applies the
			// canonical default soak duration (72h) for dependencyScan triggers.
			return &faberv1beta1.MinimumReleaseAgeConfig{}
		}
	}
	return nil
}

func buildUpgradeObservationView(
	obs store.PackageObservation,
	snapMap map[string]trigger.PackageScanSnapshot,
	minAgeLookup *upgradeSoakAgeLookup,
	now time.Time,
) UpgradeObservationView {
	view := UpgradeObservationView{
		TenantNamespace:    obs.TenantNamespace,
		Repo:               obs.Repo,
		Manager:            obs.Manager,
		PackageName:        obs.PackageName,
		Version:            obs.Version,
		Digest:             obs.Digest,
		FirstSeenAt:        obs.FirstSeenAt,
		ReleasePublishedAt: obs.ReleasePublishedAt,
		UpdatedAt:          obs.UpdatedAt,
		SoakStatus:         soakStatusUnknown,
		ClusterHealth:      "unknown",
	}

	baseKey := fmt.Sprintf("%s|%s|%s|%s", obs.TenantNamespace, obs.Repo, obs.Manager, obs.PackageName)
	sn, ok := snapMap[baseKey+"|"+obs.Version]
	if !ok && obs.Digest != "" {
		sn, ok = snapMap[baseKey+"|"+obs.Digest]
	}
	if !ok {
		if cand, exists := snapMap[baseKey]; exists &&
			(cand.TargetVersion == "" || cand.TargetVersion == obs.Version || cand.TargetVersion == obs.Digest) {
			sn, ok = cand, true
		}
	}
	if ok {
		view.CurrentVersion = sn.CurrentVersion
		view.UpdateType = string(sn.UpdateType)
		view.AutomationName = sn.AutomationName
		view.ExternallyExposed = sn.Preflight.ExternallyExposed
		view.ActiveCVEs = append([]string(nil), sn.Preflight.ActiveCVEs...)
		view.BypassSoak = sn.Preflight.BypassSoak
		view.BypassSoakReason = sn.Preflight.BypassSoakReason
		if sn.Preflight.Healthy {
			view.ClusterHealth = "healthy"
		} else {
			view.ClusterHealth = "unhealthy"
			view.PreflightReason = sn.Preflight.DeferReason
		}
		switch {
		case sn.Preflight.Deferred:
			view.SoakStatus = "deferred"
		case sn.Preflight.BypassSoak:
			view.SoakStatus = "bypassed"
		case sn.ReadyAt != nil && now.Before(*sn.ReadyAt):
			view.SoakStatus = "soaking"
			view.SoakRemainingSec = int64(sn.ReadyAt.Sub(now).Seconds())
			readyCopy := sn.ReadyAt.UTC()
			view.SoakReadyAt = &readyCopy
		case sn.ReadyAt != nil:
			// The soak window already elapsed, so the entry is ready and still
			// reports the deadline it matured against.
			view.SoakStatus = "ready"
			readyCopy := sn.ReadyAt.UTC()
			view.SoakReadyAt = &readyCopy
		case sn.SoakRemaining > 0:
			view.SoakStatus = "soaking"
			view.SoakRemainingSec = int64(sn.SoakRemaining.Seconds())
		default:
			// No soak deadline is known, so the entry must not claim to be ready.
			view.SoakStatus = soakStatusUnknown
		}
		return view
	}

	// Fallback after controller restart when live in-memory scan snapshots are empty:
	// reconstruct pre-flight fields from persisted metadata and recompute soakStatus
	// and soakRemainingSeconds dynamically against now.
	var effectiveReadyAt *time.Time
	if obs.Metadata != nil {
		view.CurrentVersion = obs.Metadata.CurrentVersion
		view.UpdateType = obs.Metadata.UpdateType
		view.AutomationName = obs.Metadata.AutomationName
		view.ExternallyExposed = obs.Metadata.ExternallyExposed
		view.ActiveCVEs = append([]string(nil), obs.Metadata.ActiveCVEs...)
		view.BypassSoak = obs.Metadata.BypassSoak
		view.BypassSoakReason = obs.Metadata.BypassSoakReason
		view.PreflightReason = obs.Metadata.PreflightReason
		if obs.Metadata.ClusterHealth != "" {
			view.ClusterHealth = obs.Metadata.ClusterHealth
		}
		if obs.Metadata.SoakReadyAt != nil && !obs.Metadata.SoakReadyAt.IsZero() {
			t := obs.Metadata.SoakReadyAt.UTC()
			effectiveReadyAt = &t
		}
	}

	// Also support legacy observations (persisted before v2.3.1 metadata_json) by
	// computing readyAt from release_published_at / first_seen_at + Automation MinimumReleaseAge.
	var (
		soakKnown    bool
		soakRequired bool
	)
	if effectiveReadyAt == nil && (obs.Metadata == nil || (!obs.Metadata.BypassSoak && !obs.Metadata.PreflightDeferred)) {
		if minAgeCfg := minAgeLookup.resolve(obs.TenantNamespace, view.AutomationName); minAgeCfg != nil {
			soakKnown = true
			if requiredAge := minAgeCfg.EffectiveForUpdateType(view.UpdateType); requiredAge > 0 {
				soakRequired = true
				observedAt := obs.FirstSeenAt.UTC()
				if obs.ReleasePublishedAt != nil && !obs.ReleasePublishedAt.IsZero() {
					observedAt = obs.ReleasePublishedAt.UTC()
				}
				if !observedAt.IsZero() {
					ready := observedAt.Add(requiredAge)
					effectiveReadyAt = &ready
				}
			}
		}
	}

	switch {
	case obs.Metadata != nil && obs.Metadata.PreflightDeferred:
		view.SoakStatus = "deferred"
	case obs.Metadata != nil && obs.Metadata.BypassSoak:
		view.SoakStatus = "bypassed"
	case effectiveReadyAt != nil && now.Before(*effectiveReadyAt):
		view.SoakStatus = "soaking"
		view.SoakRemainingSec = int64(effectiveReadyAt.Sub(now).Seconds())
		readyCopy := effectiveReadyAt.UTC()
		view.SoakReadyAt = &readyCopy
	case effectiveReadyAt != nil:
		view.SoakStatus = "ready"
		readyCopy := effectiveReadyAt.UTC()
		view.SoakReadyAt = &readyCopy
	case !soakRequired && soakKnown:
		// No soak applies to this entry, so it is ready as soon as it was seen.
		view.SoakStatus = "ready"
		seenCopy := obs.FirstSeenAt.UTC()
		view.SoakReadyAt = &seenCopy
	default:
		// A soak applies but no deadline could be resolved, so the entry must not
		// claim to be ready.
		view.SoakStatus = soakStatusUnknown
	}
	return view
}

func (s *Server) collectActiveUpgradeRuns(
	ctx context.Context,
	namespaces []string,
	repoFilter, pkgFilter string,
	limit int,
) []UpgradeActiveRunView {
	seen := make(map[string]struct{})
	out := make([]UpgradeActiveRunView, 0)

	// 1. Collect from live AutomationRuns when k8sReader is available.
	if s.k8sReader != nil {
		for _, ns := range namespaces {
			var list faberv1beta1.AutomationRunList
			if err := s.k8sReader.List(ctx, &list, listOptionsForNamespace(ns)...); err != nil {
				continue
			}
			for i := range list.Items {
				r := &list.Items[i]
				if r.Spec.TriggerSource != trigger.TriggerSourceDependencyScan {
					if r.Spec.Input == nil {
						continue
					}
					if _, ok := upgrades.ParseRunInput(r.Spec.Input.Raw); !ok {
						continue
					}
				}
				isActive := !r.Status.Phase.IsTerminal()
				hasOpenPR := r.Status.PR != nil && r.Status.PR.State == faberv1beta1.PullRequestStateOpen
				hasActiveVerification := r.Status.Verification != nil &&
					(r.Status.Verification.State == faberv1beta1.VerificationStatePending ||
						strings.TrimSpace(r.Status.Verification.RevertPRURL) != "" ||
						len(r.Status.Verification.QuarantinedVersions) > 0)
				if !isActive && !hasOpenPR && !hasActiveVerification {
					continue
				}

				var pkgName, upType, repoSlug string
				if r.Spec.Input != nil {
					if in, ok := upgrades.ParseRunInput(r.Spec.Input.Raw); ok {
						pkgName = in.PackageName
						upType = string(in.UpdateType)
						repoSlug = in.Repo
					}
				}
				if repoFilter != "" && !strings.EqualFold(repoSlug, repoFilter) {
					continue
				}
				if pkgFilter != "" && !strings.EqualFold(pkgName, pkgFilter) {
					continue
				}

				runID := strings.TrimSpace(r.Status.TranscriptRef)
				if runID == "" {
					runID = r.Name
				}
				seen[runID] = struct{}{}

				item := UpgradeActiveRunView{
					RunID:       runID,
					Name:        r.Name,
					Namespace:   r.Namespace,
					Automation:  r.Spec.AutomationRef.Name,
					Repo:        repoSlug,
					PackageName: pkgName,
					UpdateType:  upType,
					Phase:       string(r.Status.Phase),
					StartedAt:   r.CreationTimestamp.Time,
				}
				if r.Status.StartedAt != nil {
					item.StartedAt = r.Status.StartedAt.Time
				}
				if r.Status.PR != nil {
					item.PRURL = r.Status.PR.URL
					item.PRNumber = int(r.Status.PR.Number)
					item.PRState = string(r.Status.PR.State)
					item.PRBranch = r.Status.PR.Branch
				}
				if r.Status.Evidence != nil {
					item.VerdictDigest = r.Status.Evidence.VerdictDigest
				}
				if r.Status.Verification != nil {
					item.VerificationState = string(r.Status.Verification.State)
					item.RevertPRURL = strings.TrimSpace(r.Status.Verification.RevertPRURL)
					if len(r.Status.Verification.QuarantinedVersions) > 0 {
						item.QuarantinedVersions = append([]string(nil), r.Status.Verification.QuarantinedVersions...)
					}
					if r.Status.Verification.AITLGatekeeper != nil {
						item.AITLDecision = strings.TrimSpace(r.Status.Verification.AITLGatekeeper.Decision)
					}
				}
				out = append(out, item)
			}
		}
	}

	// 2. Also include persisted store runs with TriggerSourceDependencyScan and active/open PR state.
	runs, err := s.store.ListRuns(ctx, store.RunFilter{
		Namespaces: namespaces,
		Limit:      limit,
	})
	if err == nil {
		for _, r := range runs {
			if _, exists := seen[r.ID]; exists {
				continue
			}
			if r.TriggerSource != trigger.TriggerSourceDependencyScan {
				continue
			}
			isActive := !faberv1beta1.RunPhase(r.Phase).IsTerminal()
			hasOpenPR := strings.EqualFold(r.PRState, string(faberv1beta1.PullRequestStateOpen))
			if !isActive && !hasOpenPR {
				continue
			}
			var pkgName, upType, repoSlug string
			if in, ok := upgrades.ParseRunInput([]byte(r.InputJSON)); ok {
				pkgName = in.PackageName
				upType = string(in.UpdateType)
				repoSlug = in.Repo
			}
			if repoSlug == "" {
				repoSlug = r.RepoName
			}
			if repoFilter != "" && !strings.EqualFold(repoSlug, repoFilter) {
				continue
			}
			if pkgFilter != "" && !strings.EqualFold(pkgName, pkgFilter) {
				continue
			}
			out = append(out, UpgradeActiveRunView{
				RunID:       r.ID,
				Name:        r.Name,
				Namespace:   r.Namespace,
				Automation:  r.PolicyName,
				Repo:        repoSlug,
				PackageName: pkgName,
				UpdateType:  upType,
				Phase:       r.Phase,
				PRURL:       r.PRURL,
				PRNumber:    r.PRNumber,
				PRState:     r.PRState,
				PRBranch:    r.PRBranch,
				StartedAt:   r.StartedAt,
			})
		}
	}

	sort.Slice(out, func(i, j int) bool {
		if !out[i].StartedAt.Equal(out[j].StartedAt) {
			return out[i].StartedAt.After(out[j].StartedAt)
		}
		return out[i].Name < out[j].Name
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out
}
