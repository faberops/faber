package trigger

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/robfig/cron/v3"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/observability"
)

var standardCronParser = cron.NewParser(cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow)

// ParseCronSchedule validates a 5-field cron schedule and optional IANA timeZone.
func ParseCronSchedule(schedule, timeZone string) (cron.Schedule, error) {
	spec := strings.TrimSpace(schedule)
	if spec == "" {
		return nil, errors.New("trigger: cron schedule is required")
	}
	if tz := strings.TrimSpace(timeZone); tz != "" {
		if _, err := time.LoadLocation(tz); err != nil {
			return nil, fmt.Errorf("trigger: invalid cron timeZone %q: %w", tz, err)
		}
		spec = "CRON_TZ=" + tz + " " + spec
	}
	parsed, err := standardCronParser.Parse(spec)
	if err != nil {
		return nil, fmt.Errorf("trigger: parse cron schedule %q: %w", schedule, err)
	}
	return parsed, nil
}

// CronScheduler manages periodic cron triggers for Automation objects
// and implements controller-runtime's manager.Runnable interface.
type CronScheduler struct {
	k8sClient client.Client
	audit     *observability.AuditLogger
	cel       *CELEvaluator
	logger    *slog.Logger
	now       func() time.Time

	mu      sync.Mutex
	cron    *cron.Cron
	entries map[string][]cron.EntryID
	runCtx  context.Context
}

// CronSchedulerConfig configures CronScheduler.
type CronSchedulerConfig struct {
	K8sClient client.Client
	Audit     *observability.AuditLogger
	CEL       *CELEvaluator
	Logger    *slog.Logger
	Now       func() time.Time
}

// NewCronScheduler creates a CronScheduler backed by robfig/cron/v3.
func NewCronScheduler(cfg CronSchedulerConfig) (*CronScheduler, error) {
	if cfg.K8sClient == nil {
		return nil, errors.New("trigger: k8s client is required for cron scheduler")
	}
	celEval := cfg.CEL
	if celEval == nil {
		var err error
		celEval, err = NewCELEvaluator()
		if err != nil {
			return nil, err
		}
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	return &CronScheduler{
		k8sClient: cfg.K8sClient,
		audit:     cfg.Audit,
		cel:       celEval,
		logger:    logger,
		now:       nowFn,
		cron:      cron.New(cron.WithParser(standardCronParser)),
		entries:   make(map[string][]cron.EntryID),
	}, nil
}

// Start runs the cron loop until ctx is cancelled.
func (s *CronScheduler) Start(ctx context.Context) error {
	s.mu.Lock()
	s.runCtx = ctx
	s.cron.Start()
	s.mu.Unlock()

	<-ctx.Done()
	stopCtx := s.cron.Stop()
	<-stopCtx.Done()
	return nil
}

// SyncAutomation reconciles the scheduled cron entries for auto and its Playbook.
// Suspended automations have all cron entries removed.
func (s *CronScheduler) SyncAutomation(ctx context.Context, auto *faberv1beta1.Automation, pb *faberv1beta1.Playbook) error {
	if auto == nil {
		return nil
	}
	resolved, err := ResolveAutomationObject(ctx, s.k8sClient, auto, pb)
	if err != nil {
		return err
	}
	key := auto.Namespace + "/" + auto.Name

	s.mu.Lock()
	defer s.mu.Unlock()

	s.removeAutomationLocked(key)
	if auto.Spec.Suspended || resolved.Playbook == nil {
		return nil
	}

	var added []cron.EntryID
	for idx, trig := range resolved.Playbook.Spec.Triggers {
		if trig.Cron == nil {
			continue
		}
		sched, err := ParseCronSchedule(trig.Cron.Schedule, trig.Cron.TimeZone)
		if err != nil {
			for _, id := range added {
				s.cron.Remove(id)
			}
			return err
		}
		ns := auto.Namespace
		name := auto.Name
		cronSpec := *trig.Cron
		trigName := strings.TrimSpace(trig.Name)
		if trigName == "" {
			trigName = fmt.Sprintf("cron-%d", idx)
		}
		entryID := s.cron.Schedule(sched, &scheduledCronJob{
			scheduler:      s,
			namespace:      ns,
			automationName: name,
			triggerName:    trigName,
			cronSpec:       cronSpec,
		})
		added = append(added, entryID)
	}
	if len(added) > 0 {
		s.entries[key] = added
	}
	return nil
}

type scheduledCronJob struct {
	scheduler      *CronScheduler
	namespace      string
	automationName string
	triggerName    string
	cronSpec       faberv1beta1.CronTrigger
}

func (j *scheduledCronJob) Run() {
	j.scheduler.runScheduledJob(j.namespace, j.automationName, j.triggerName, j.cronSpec)
}

func (s *CronScheduler) runScheduledJob(ns, name, trigName string, cronSpec faberv1beta1.CronTrigger) {
	s.mu.Lock()
	baseCtx := s.runCtx
	s.mu.Unlock()
	if baseCtx == nil {
		return
	}
	fireCtx, cancel := context.WithTimeout(baseCtx, 30*time.Second)
	defer cancel()
	if _, _, err := s.Fire(fireCtx, ns, name, trigName, cronSpec); err != nil {
		s.logger.Error("cron trigger execution failed",
			slog.String("automation", name),
			slog.String("trigger", trigName),
			slog.Any("error", err),
		)
	}
}

// RemoveAutomation unregisters all cron entries belonging to the named Automation.
func (s *CronScheduler) RemoveAutomation(namespace, name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.removeAutomationLocked(namespace + "/" + name)
}

func (s *CronScheduler) removeAutomationLocked(key string) {
	for _, id := range s.entries[key] {
		s.cron.Remove(id)
	}
	delete(s.entries, key)
}

// EntryCount returns the number of active scheduled entries for an Automation.
func (s *CronScheduler) EntryCount(namespace, name string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.entries[namespace+"/"+name])
}

// Fire executes one cron tick for an Automation, enforcing Suspended and
// ConcurrencyPolicy (Forbid, Replace or Allow), and returns the created
// AutomationRun and whether a run was created.
func (s *CronScheduler) Fire(ctx context.Context, namespace, automationName, triggerName string, cronSpec faberv1beta1.CronTrigger) (*faberv1beta1.AutomationRun, bool, error) {
	resolved, err := ResolveAutomation(ctx, s.k8sClient, namespace, automationName)
	if err != nil {
		return nil, false, err
	}
	auto := resolved.Automation
	if auto.Spec.Suspended {
		return nil, false, nil
	}

	concurrency := cronSpec.ConcurrencyPolicy
	if concurrency == "" {
		concurrency = faberv1beta1.CronConcurrencyForbid
	}

	if concurrency != faberv1beta1.CronConcurrencyAllow {
		var runList faberv1beta1.AutomationRunList
		if err := s.k8sClient.List(ctx, &runList, client.InNamespace(namespace)); err != nil {
			return nil, false, fmt.Errorf("trigger: list runs for cron concurrency: %w", err)
		}
		var active []*faberv1beta1.AutomationRun
		for i := range runList.Items {
			r := &runList.Items[i]
			if r.Spec.AutomationRef.Name != automationName {
				continue
			}
			if !r.Status.Phase.IsTerminal() {
				active = append(active, r)
			}
		}

		switch concurrency {
		case faberv1beta1.CronConcurrencyForbid:
			if len(active) > 0 {
				return nil, false, nil
			}
		case faberv1beta1.CronConcurrencyReplace:
			nowMeta := metav1.NewTime(s.now().UTC())
			for _, r := range active {
				r.Status.Phase = faberv1beta1.RunPhaseCancelled
				r.Status.FinishedAt = &nowMeta
				r.Status.Error = "replaced by newer cron trigger"
				if err := s.k8sClient.Status().Update(ctx, r); err != nil {
					return nil, false, fmt.Errorf("trigger: cancel active run %s for replace: %w", r.Name, err)
				}
			}
		}
	}

	inputMap := map[string]any{
		"trigger":  triggerName,
		"schedule": cronSpec.Schedule,
		"time":     s.now().UTC().Format(time.RFC3339),
	}
	dedupeKey, err := s.cel.EvalDedupeKey(resolved.DedupeKey, inputMap)
	if err != nil {
		return nil, false, err
	}
	if dedupeKey == "" {
		dedupeKey = DefaultDedupeKey(automationName, inputMap)
	}

	rawInput, err := s.cel.EvalInput("", inputMap, nil)
	if err != nil {
		return nil, false, err
	}

	run := &faberv1beta1.AutomationRun{
		ObjectMeta: metav1.ObjectMeta{
			Name:      generateRunName(automationName, dedupeKey),
			Namespace: namespace,
			Labels: map[string]string{
				LabelAutomation:    automationName,
				LabelTriggerSource: "cron",
			},
		},
		Spec: faberv1beta1.AutomationRunSpec{
			AutomationRef: faberv1beta1.LocalObjectRef{Name: automationName},
			TriggerSource: "cron",
			TriggerOrigin: faberv1beta1.TriggerOriginTrigger,
			DedupeKey:     dedupeKey,
			Input:         &apiextensionsv1.JSON{Raw: rawInput},
		},
	}
	if err := s.k8sClient.Create(ctx, run); err != nil {
		return nil, false, fmt.Errorf("trigger: create cron automation run: %w", err)
	}
	s.audit.Record(observability.AuditEvent{
		EventType: observability.AuditEventTriggerAccepted,
		Namespace: run.Namespace,
		Policy:    automationName,
		Actor:     "cron",
		Outcome:   "accepted",
		Details: map[string]any{
			"runName":       run.Name,
			"trigger":       triggerName,
			"triggerSource": "cron",
			"dedupeKey":     dedupeKey,
		},
	})
	return run, true, nil
}

const (
	maxRunNameLen   = 63
	runNameHexLen   = 6
	maxRunAutoLen   = 24
	maxRunTargetLen = 31
)

func generateRunName(automationName string, targetHints ...string) string {
	autoShort := shortenAutomationName(automationName)
	targetSlug := ""
	for _, hint := range targetHints {
		if slug := extractRunTargetSlug(autoShort, automationName, hint); slug != "" {
			targetSlug = slug
			break
		}
	}

	suffix := strings.ReplaceAll(uuid.NewString(), "-", "")[:runNameHexLen]
	maxPrefix := maxRunNameLen - 1 - runNameHexLen

	if targetSlug == "" {
		if len(autoShort) > maxPrefix {
			autoShort = strings.TrimRight(autoShort[:maxPrefix], "-")
		}
		if autoShort == "" {
			autoShort = "run"
		}
		return autoShort + "-" + suffix
	}

	if len(autoShort) > maxRunAutoLen {
		autoShort = strings.TrimRight(autoShort[:maxRunAutoLen], "-")
	}
	if autoShort == "" {
		autoShort = "run"
	}
	availTarget := maxPrefix - len(autoShort) - 1
	if availTarget > maxRunTargetLen {
		availTarget = maxRunTargetLen
	}
	if len(targetSlug) > availTarget {
		targetSlug = strings.TrimRight(targetSlug[:availTarget], "-")
	}
	if targetSlug == "" || targetSlug == autoShort {
		return autoShort + "-" + suffix
	}
	return autoShort + "-" + targetSlug + "-" + suffix
}

func shortenAutomationName(raw string) string {
	norm := sanitizeDNS1123Label(raw)
	if norm == "" {
		return "run"
	}
	switch {
	case strings.Contains(norm, "dependency-upgrader"),
		strings.Contains(norm, "dependency-upgrade"),
		strings.Contains(norm, "dep-upgrader"),
		strings.Contains(norm, "dep-upgrade"):
		return "deps"
	case strings.Contains(norm, "flux-reconciliation-fixer"),
		strings.Contains(norm, "flux-fixer"):
		return "flux-fix"
	default:
		return norm
	}
}

func extractRunTargetSlug(autoShort, autoFull, rawHint string) string {
	hint := strings.TrimSpace(rawHint)
	if hint == "" {
		return ""
	}
	if idx := strings.IndexByte(hint, '#'); idx >= 0 {
		hint = strings.TrimSpace(hint[:idx])
	}
	if hint == "" {
		return ""
	}

	lower := strings.ToLower(hint)
	switch {
	case strings.HasPrefix(lower, "upgrade/") || strings.HasPrefix(lower, "deps/"):
		if strings.HasPrefix(lower, "upgrade/") {
			hint = hint[len("upgrade/"):]
		} else {
			hint = hint[len("deps/"):]
		}
		if at := strings.LastIndexByte(hint, '@'); at > 0 && hint[at-1] != ':' && hint[at-1] != '/' {
			hint = hint[:at]
		}
		if colon := strings.LastIndexByte(hint, ':'); colon > 0 {
			hint = hint[colon+1:]
		}
		hint = strings.TrimPrefix(strings.TrimSpace(hint), "group:")
		hint = path.Base(strings.Trim(hint, "/"))
	default:
		normAutoFull := sanitizeDNS1123Label(autoFull)
		for _, pfx := range []string{strings.ToLower(strings.TrimSpace(autoFull)) + "-", normAutoFull + "-", autoShort + "-"} {
			if pfx != "-" && strings.HasPrefix(lower, pfx) {
				rem := strings.TrimSpace(hint[len(pfx):])
				if isLongHexString(rem) {
					return ""
				}
				hint = rem
				break
			}
		}
		if strings.Contains(hint, "/") {
			if base := path.Base(strings.Trim(hint, "/")); base != "" && base != "." && base != "/" {
				hint = base
			}
		}
		if strings.Contains(hint, ":") {
			low := strings.ToLower(hint)
			if strings.HasPrefix(low, "pr:") || strings.HasPrefix(low, "mr:") {
				hint = strings.ReplaceAll(hint, ":", "-")
			} else if colon := strings.LastIndexByte(hint, ':'); colon >= 0 && colon+1 < len(hint) {
				hint = hint[colon+1:]
			}
		}
	}

	slug := sanitizeDNS1123Label(hint)
	if slug == "" || isLongHexString(slug) {
		return ""
	}
	if slug == autoShort || slug == sanitizeDNS1123Label(autoFull) {
		return ""
	}
	return slug
}

func sanitizeDNS1123Label(raw string) string {
	var b strings.Builder
	prevDash := false
	for _, r := range strings.ToLower(strings.TrimSpace(raw)) {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'):
			b.WriteRune(r)
			prevDash = false
		default:
			if !prevDash {
				b.WriteByte('-')
				prevDash = true
			}
		}
	}
	return strings.Trim(b.String(), "-")
}

func isLongHexString(raw string) bool {
	s := strings.TrimSpace(raw)
	if len(s) < 12 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		isHex := (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
		if !isHex {
			return false
		}
	}
	return true
}
