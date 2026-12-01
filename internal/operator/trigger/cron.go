package trigger

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/robfig/cron/v3"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	faberv1alpha1 "github.com/faberops/faber/api/v1alpha1"
	"github.com/faberops/faber/internal/observability"
	"github.com/faberops/faber/internal/operator/presets"
)

const (
	// LabelPolicy links a RemediationRun to its MaintenancePolicy name.
	LabelPolicy = "faberops.dev/policy"
	// LabelTriggerSource records the trigger mechanism on a RemediationRun.
	LabelTriggerSource = "faberops.dev/trigger-source"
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

// CronScheduler manages periodic cron triggers for MaintenancePolicy objects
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

// SyncPolicy reconciles the scheduled cron entries for policy. Suspended
// policies have all cron entries removed.
func (s *CronScheduler) SyncPolicy(policy *faberv1alpha1.MaintenancePolicy) error {
	if policy == nil {
		return nil
	}
	expanded, err := presets.ExpandPolicy(policy)
	if err != nil {
		return err
	}
	policy = expanded
	key := policy.Namespace + "/" + policy.Name

	s.mu.Lock()
	defer s.mu.Unlock()

	s.removePolicyLocked(key)
	if policy.Spec.Suspended {
		return nil
	}

	var added []cron.EntryID
	for idx, trig := range policy.Spec.Triggers {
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
		ns := policy.Namespace
		name := policy.Name
		cronSpec := *trig.Cron
		trigName := trig.Name
		if trigName == "" {
			trigName = fmt.Sprintf("cron-%d", idx)
		}
		entryID := s.cron.Schedule(sched, &scheduledCronJob{
			scheduler:   s,
			namespace:   ns,
			policyName:  name,
			triggerName: trigName,
			cronSpec:    cronSpec,
		})
		added = append(added, entryID)
	}
	if len(added) > 0 {
		s.entries[key] = added
	}
	return nil
}

type scheduledCronJob struct {
	scheduler   *CronScheduler
	namespace   string
	policyName  string
	triggerName string
	cronSpec    faberv1alpha1.CronTrigger
}

func (j *scheduledCronJob) Run() {
	j.scheduler.runScheduledJob(j.namespace, j.policyName, j.triggerName, j.cronSpec)
}

func (s *CronScheduler) runScheduledJob(ns, name, trigName string, cronSpec faberv1alpha1.CronTrigger) {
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
			slog.String("policy", name),
			slog.String("trigger", trigName),
			slog.Any("error", err),
		)
	}
}

// RemovePolicy unregisters all cron entries belonging to the named policy.
func (s *CronScheduler) RemovePolicy(namespace, name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.removePolicyLocked(namespace + "/" + name)
}

func (s *CronScheduler) removePolicyLocked(key string) {
	for _, id := range s.entries[key] {
		s.cron.Remove(id)
	}
	delete(s.entries, key)
}

// EntryCount returns the number of active scheduled entries for a policy.
func (s *CronScheduler) EntryCount(namespace, name string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.entries[namespace+"/"+name])
}

// Fire executes one cron tick for a policy, enforcing Suspended and
// ConcurrencyPolicy (Forbid, Replace or Allow), and returns the created
// RemediationRun and whether a run was created.
func (s *CronScheduler) Fire(ctx context.Context, namespace, policyName, triggerName string, cronSpec faberv1alpha1.CronTrigger) (*faberv1alpha1.RemediationRun, bool, error) {
	var rawPolicy faberv1alpha1.MaintenancePolicy
	if err := s.k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: policyName}, &rawPolicy); err != nil {
		return nil, false, fmt.Errorf("trigger: load policy %s/%s for cron: %w", namespace, policyName, err)
	}
	expanded, _, err := presets.ResolvePolicy(ctx, s.k8sClient, &rawPolicy)
	if err != nil {
		return nil, false, fmt.Errorf("trigger: resolve policy %s/%s for cron: %w", namespace, policyName, err)
	}
	policy := *expanded
	if policy.Spec.Suspended {
		return nil, false, nil
	}

	concurrency := cronSpec.ConcurrencyPolicy
	if concurrency == "" {
		concurrency = faberv1alpha1.CronConcurrencyForbid
	}

	if concurrency != faberv1alpha1.CronConcurrencyAllow {
		var runList faberv1alpha1.RemediationRunList
		if err := s.k8sClient.List(ctx, &runList, client.InNamespace(namespace)); err != nil {
			return nil, false, fmt.Errorf("trigger: list runs for cron concurrency: %w", err)
		}
		var active []*faberv1alpha1.RemediationRun
		for i := range runList.Items {
			r := &runList.Items[i]
			if r.Spec.PolicyRef.Name != policyName {
				continue
			}
			if !r.Status.Phase.IsTerminal() {
				active = append(active, r)
			}
		}

		switch concurrency {
		case faberv1alpha1.CronConcurrencyForbid:
			if len(active) > 0 {
				return nil, false, nil
			}
		case faberv1alpha1.CronConcurrencyReplace:
			nowMeta := metav1.NewTime(s.now().UTC())
			for _, r := range active {
				r.Status.Phase = faberv1alpha1.RunPhaseCancelled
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
	dedupeKey, err := s.cel.EvalDedupeKey(policy.Spec.Policy.DedupeKey, inputMap)
	if err != nil {
		return nil, false, err
	}
	if dedupeKey == "" {
		dedupeKey = DefaultDedupeKey(policyName, inputMap)
	}

	rawInput, err := s.cel.EvalInput("", inputMap, nil)
	if err != nil {
		return nil, false, err
	}

	run := &faberv1alpha1.RemediationRun{
		ObjectMeta: metav1.ObjectMeta{
			Name:      generateRunName(policyName),
			Namespace: namespace,
			Labels: map[string]string{
				LabelPolicy:        policyName,
				LabelTriggerSource: "cron",
			},
		},
		Spec: faberv1alpha1.RemediationRunSpec{
			PolicyRef:     faberv1alpha1.LocalObjectRef{Name: policyName},
			TriggerSource: "cron",
			TriggerOrigin: faberv1alpha1.TriggerOriginTrigger,
			DedupeKey:     dedupeKey,
			Input:         &apiextensionsv1.JSON{Raw: rawInput},
		},
	}
	if err := s.k8sClient.Create(ctx, run); err != nil {
		return nil, false, fmt.Errorf("trigger: create cron remediation run: %w", err)
	}
	s.audit.Record(observability.AuditEvent{
		EventType: observability.AuditEventTriggerAccepted,
		Namespace: run.Namespace,
		Policy:    policyName,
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

func generateRunName(policyName string) string {
	prefix := strings.ToLower(strings.TrimSpace(policyName))
	if len(prefix) > 48 {
		prefix = prefix[:48]
	}
	prefix = strings.TrimRight(prefix, "-")
	if prefix == "" {
		prefix = "run"
	}
	suffix := strings.ReplaceAll(uuid.NewString(), "-", "")[:10]
	return prefix + "-" + suffix
}
