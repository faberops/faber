// Package correlate implements short-window cross-service incident correlation
// that collapses burst failures across related workloads into a single root-cause incident.
package correlate

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Supported GroupBy strategies for PolicyCorrelationSpec.
const (
	// GroupBySignature groups burst events sharing the same normalized failure signature.
	GroupBySignature = "signature"
	// GroupByNamespace groups burst events targeting workloads in the same namespace.
	GroupByNamespace = "namespace"
	// GroupByOwner groups burst events sharing the same Kubernetes owner reference.
	GroupByOwner = "owner"
	// GroupByPolicy groups all burst events targeting the same MaintenancePolicy.
	GroupByPolicy = "policy"

	// DefaultWindow is the default correlation aggregation window.
	DefaultWindow = 30 * time.Second
	// DefaultMaxGroupSize is the default event count threshold that triggers an immediate flush.
	DefaultMaxGroupSize = 20
	// MaxAffectedWorkloads bounds CorrelatedIncident.AffectedWorkloads to protect CR status size.
	MaxAffectedWorkloads = 50
	// MaxStoredEvents bounds CorrelatedIncident.Events to cap memory and status payload growth.
	MaxStoredEvents = 50

	defaultShutdownFlushTimeout = 10 * time.Second
)

// Event represents a normalized trigger event submitted to the correlator.
type Event struct {
	PolicyNamespace   string         `json:"policyNamespace"`
	PolicyName        string         `json:"policyName"`
	TriggerSource     string         `json:"triggerSource,omitempty"`
	Signature         string         `json:"signature,omitempty"`
	ResourceNamespace string         `json:"resourceNamespace,omitempty"`
	ResourceKind      string         `json:"resourceKind,omitempty"`
	ResourceName      string         `json:"resourceName,omitempty"`
	OwnerRef          string         `json:"ownerRef,omitempty"`
	DedupeKey         string         `json:"dedupeKey,omitempty"`
	Summary           string         `json:"summary,omitempty"`
	Payload           map[string]any `json:"payload,omitempty"`
	ObservedAt        time.Time      `json:"observedAt"`
}

// PolicyCorrelationSpec defines per-policy incident correlation behavior.
type PolicyCorrelationSpec struct {
	Enabled      bool          `json:"enabled"`
	Window       time.Duration `json:"window,omitempty"`
	GroupBy      string        `json:"groupBy,omitempty"`
	MaxGroupSize int           `json:"maxGroupSize,omitempty"`
}

// Normalize returns a copy of spec with defaults applied for unset fields.
func (s PolicyCorrelationSpec) Normalize() PolicyCorrelationSpec {
	out := s
	if out.Window <= 0 {
		out.Window = DefaultWindow
	}
	switch strings.ToLower(strings.TrimSpace(out.GroupBy)) {
	case GroupBySignature, GroupByNamespace, GroupByOwner, GroupByPolicy:
		out.GroupBy = strings.ToLower(strings.TrimSpace(out.GroupBy))
	default:
		out.GroupBy = GroupBySignature
	}
	if out.MaxGroupSize <= 0 {
		out.MaxGroupSize = DefaultMaxGroupSize
	}
	return out
}

// CorrelatedIncident is the single aggregated incident emitted when a correlation
// window expires, reaches MaxGroupSize, or flushes on shutdown.
type CorrelatedIncident struct {
	GroupID           string    `json:"groupId"`
	GroupBy           string    `json:"groupBy"`
	GroupKey          string    `json:"groupKey"`
	PrimaryEvent      Event     `json:"primaryEvent"`
	AbsorbedCount     int       `json:"absorbedCount"`
	AffectedWorkloads []string  `json:"affectedWorkloads"`
	Events            []Event   `json:"events"`
	WindowStartedAt   time.Time `json:"windowStartedAt"`
	WindowClosedAt    time.Time `json:"windowClosedAt"`
	Summary           string    `json:"summary"`
}

// EmitFunc is called once for each flushed CorrelatedIncident.
type EmitFunc func(ctx context.Context, incident CorrelatedIncident) error

// Config configures a Correlator instance.
type Config struct {
	// EmitFn receives each flushed correlated incident.
	EmitFn EmitFunc
	// OnAbsorbed is an optional hook invoked once per absorbed event for metrics reporting.
	OnAbsorbed func(policy, groupBy string)
	// OnEmitError is an optional hook invoked when an asynchronous flush returns an error from EmitFn.
	OnEmitError func(incident CorrelatedIncident, err error)
	// ShutdownFlushTimeout bounds emit calls triggered by context cancellation. Defaults to 10s.
	ShutdownFlushTimeout time.Duration
	// Now optionally overrides time.Now for deterministic testing.
	Now func() time.Time
}

type pendingGroup struct {
	groupKey        string
	groupBy         string
	maxGroupSize    int
	windowStartedAt time.Time
	totalCount      int
	primary         Event
	primaryIdx      int
	events          []Event
	workloads       map[string]struct{}
	doneCh          chan struct{}
	closed          bool
}

// Correlator buffers matching burst events over short windows and emits one
// CorrelatedIncident per group. It is safe for concurrent use.
type Correlator struct {
	emitFn               EmitFunc
	onAbsorbed           func(policy, groupBy string)
	onEmitError          func(incident CorrelatedIncident, err error)
	nowFn                func() time.Time
	shutdownFlushTimeout time.Duration

	seq atomic.Uint64

	mu     sync.Mutex
	stopCh chan struct{}
	groups map[string]*pendingGroup
	wg     sync.WaitGroup
}

// New constructs a new thread-safe Correlator.
func New(cfg Config) *Correlator {
	emitFn := cfg.EmitFn
	if emitFn == nil {
		emitFn = func(context.Context, CorrelatedIncident) error { return nil }
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	flushTimeout := cfg.ShutdownFlushTimeout
	if flushTimeout <= 0 {
		flushTimeout = defaultShutdownFlushTimeout
	}
	return &Correlator{
		emitFn:               emitFn,
		onAbsorbed:           cfg.OnAbsorbed,
		onEmitError:          cfg.OnEmitError,
		nowFn:                nowFn,
		shutdownFlushTimeout: flushTimeout,
		groups:               make(map[string]*pendingGroup),
	}
}

// Run binds the correlator lifecycle to ctx, blocks until ctx is cancelled,
// flushes all buffered groups gracefully, and waits for in-flight background flushes.
func (c *Correlator) Run(ctx context.Context) error {
	stopCh := make(chan struct{})
	c.mu.Lock()
	c.stopCh = stopCh
	c.mu.Unlock()

	<-ctx.Done()
	close(stopCh)

	flushCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), c.shutdownFlushTimeout)
	defer cancel()

	flushErr := c.Flush(flushCtx)
	c.wg.Wait()
	return flushErr
}

// Wait blocks until all background window timers and shutdown flushes have finished.
func (c *Correlator) Wait() {
	c.wg.Wait()
}

// PendingGroups returns the number of currently open correlation windows.
func (c *Correlator) PendingGroups() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.groups)
}

// Submit submits an event for correlation.
// When spec.Enabled is false, EmitFn is invoked immediately with AbsorbedCount=0.
// When spec.Enabled is true, matching events are buffered until spec.Window expires,
// spec.MaxGroupSize is reached, Flush is called, or the watched context is cancelled.
func (c *Correlator) Submit(ctx context.Context, spec PolicyCorrelationSpec, event Event) error {
	now := c.nowFn().UTC()
	ev := cloneEvent(event)
	if ev.ObservedAt.IsZero() {
		ev.ObservedAt = now
	} else {
		ev.ObservedAt = ev.ObservedAt.UTC()
	}

	norm := spec.Normalize()
	groupKey := GroupKey(norm.GroupBy, ev)

	// Disabled fast-path: invoke EmitFn immediately with zero added latency.
	if !spec.Enabled {
		incident := c.buildSingleEventIncident(norm.GroupBy, groupKey, ev, now)
		return c.emitFn(ctx, incident)
	}

	if err := ctx.Err(); err != nil {
		return err
	}

	var (
		absorbed        bool
		earlyIncident   *CorrelatedIncident
		startWaiter     bool
		waitGroup       *pendingGroup
		stopCh          <-chan struct{}
		absorbedPolicy  = ev.PolicyName
		absorbedGroupBy = norm.GroupBy
	)

	c.mu.Lock()
	g, exists := c.groups[groupKey]
	if !exists {
		g = &pendingGroup{
			groupKey:        groupKey,
			groupBy:         norm.GroupBy,
			maxGroupSize:    norm.MaxGroupSize,
			windowStartedAt: now,
			totalCount:      1,
			primary:         ev,
			primaryIdx:      0,
			events:          []Event{ev},
			workloads:       make(map[string]struct{}),
			doneCh:          make(chan struct{}),
		}
		if wl := formatWorkload(ev); wl != "" {
			g.workloads[wl] = struct{}{}
		}
		if g.totalCount >= g.maxGroupSize {
			g.closed = true
			close(g.doneCh)
			inc := c.buildGroupIncidentLocked(g, now)
			earlyIncident = &inc
		} else {
			c.groups[groupKey] = g
			startWaiter = true
			waitGroup = g
			stopCh = c.stopCh
			c.wg.Add(1)
		}
	} else {
		absorbed = true
		idx := g.totalCount
		g.totalCount++
		if len(g.events) < MaxStoredEvents {
			g.events = append(g.events, ev)
		}
		if wl := formatWorkload(ev); wl != "" {
			g.workloads[wl] = struct{}{}
		}
		if isHigherPriorityPrimary(ev, idx, g.primary, g.primaryIdx) {
			g.primary = ev
			g.primaryIdx = idx
		}
		if g.totalCount >= g.maxGroupSize {
			delete(c.groups, groupKey)
			if !g.closed {
				g.closed = true
				close(g.doneCh)
			}
			inc := c.buildGroupIncidentLocked(g, now)
			earlyIncident = &inc
		}
	}
	c.mu.Unlock()

	if startWaiter {
		go c.waitGroup(ctx, stopCh, groupKey, waitGroup, norm.Window)
	}

	if absorbed && c.onAbsorbed != nil {
		c.onAbsorbed(absorbedPolicy, absorbedGroupBy)
	}

	if earlyIncident != nil {
		return c.emitFn(ctx, *earlyIncident)
	}
	return nil
}

// Flush immediately drains and emits all currently buffered correlation groups.
func (c *Correlator) Flush(ctx context.Context) error {
	now := c.nowFn().UTC()

	c.mu.Lock()
	if len(c.groups) == 0 {
		c.mu.Unlock()
		return nil
	}
	drained := make([]*pendingGroup, 0, len(c.groups))
	for k, g := range c.groups {
		delete(c.groups, k)
		if !g.closed {
			g.closed = true
			close(g.doneCh)
		}
		drained = append(drained, g)
	}
	sort.Slice(drained, func(i, j int) bool {
		if !drained[i].windowStartedAt.Equal(drained[j].windowStartedAt) {
			return drained[i].windowStartedAt.Before(drained[j].windowStartedAt)
		}
		return drained[i].groupKey < drained[j].groupKey
	})
	incidents := make([]CorrelatedIncident, 0, len(drained))
	for _, g := range drained {
		incidents = append(incidents, c.buildGroupIncidentLocked(g, now))
	}
	c.mu.Unlock()

	var errs []error
	for _, inc := range incidents {
		if err := c.emitFn(ctx, inc); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (c *Correlator) waitGroup(submitCtx context.Context, stopCh <-chan struct{}, groupKey string, g *pendingGroup, window time.Duration) {
	defer c.wg.Done()

	timer := time.NewTimer(window)
	defer timer.Stop()

	if stopCh != nil {
		detachedCtx := context.WithoutCancel(submitCtx)
		select {
		case <-timer.C:
			c.flushSingleGroup(detachedCtx, groupKey, g, false)
		case <-g.doneCh:
			return
		case <-stopCh:
			c.flushSingleGroup(detachedCtx, groupKey, g, true)
		}
		return
	}

	select {
	case <-timer.C:
		c.flushSingleGroup(submitCtx, groupKey, g, false)
	case <-g.doneCh:
		return
	case <-submitCtx.Done():
		c.flushSingleGroup(submitCtx, groupKey, g, true)
	}
}

func (c *Correlator) flushSingleGroup(watchCtx context.Context, groupKey string, g *pendingGroup, shuttingDown bool) {
	now := c.nowFn().UTC()

	c.mu.Lock()
	cur, ok := c.groups[groupKey]
	if !ok || cur != g {
		c.mu.Unlock()
		return
	}
	delete(c.groups, groupKey)
	if !g.closed {
		g.closed = true
		close(g.doneCh)
	}
	incident := c.buildGroupIncidentLocked(g, now)
	c.mu.Unlock()

	emitCtx := watchCtx
	var cancel context.CancelFunc
	if shuttingDown {
		emitCtx, cancel = context.WithTimeout(context.WithoutCancel(watchCtx), c.shutdownFlushTimeout)
		defer cancel()
	}

	if err := c.emitFn(emitCtx, incident); err != nil && c.onEmitError != nil {
		c.onEmitError(incident, err)
	}
}

func (c *Correlator) buildSingleEventIncident(groupBy, groupKey string, ev Event, now time.Time) CorrelatedIncident {
	workloads := make([]string, 0, 1)
	if wl := formatWorkload(ev); wl != "" {
		workloads = append(workloads, wl)
	}
	return CorrelatedIncident{
		GroupID:           c.nextGroupID(groupKey),
		GroupBy:           groupBy,
		GroupKey:          groupKey,
		PrimaryEvent:      ev,
		AbsorbedCount:     0,
		AffectedWorkloads: workloads,
		Events:            []Event{ev},
		WindowStartedAt:   now,
		WindowClosedAt:    now,
		Summary:           buildIncidentSummary(groupBy, groupKey, ev, 1, 0, workloads),
	}
}

func (c *Correlator) buildGroupIncidentLocked(g *pendingGroup, closedAt time.Time) CorrelatedIncident {
	workloads := make([]string, 0, len(g.workloads))
	for wl := range g.workloads {
		workloads = append(workloads, wl)
	}
	sort.Strings(workloads)
	if len(workloads) > MaxAffectedWorkloads {
		workloads = workloads[:MaxAffectedWorkloads]
	}

	events := make([]Event, len(g.events))
	copy(events, g.events)
	sort.SliceStable(events, func(i, j int) bool {
		return events[i].ObservedAt.Before(events[j].ObservedAt)
	})

	absorbed := g.totalCount - 1
	if absorbed < 0 {
		absorbed = 0
	}

	return CorrelatedIncident{
		GroupID:           c.nextGroupID(g.groupKey),
		GroupBy:           g.groupBy,
		GroupKey:          g.groupKey,
		PrimaryEvent:      g.primary,
		AbsorbedCount:     absorbed,
		AffectedWorkloads: workloads,
		Events:            events,
		WindowStartedAt:   g.windowStartedAt,
		WindowClosedAt:    closedAt,
		Summary:           buildIncidentSummary(g.groupBy, g.groupKey, g.primary, g.totalCount, absorbed, workloads),
	}
}

func (c *Correlator) nextGroupID(groupKey string) string {
	seq := c.seq.Add(1)
	sum := sha256.Sum256([]byte(groupKey))
	return fmt.Sprintf("corr-%s-%06d", hex.EncodeToString(sum[:6]), seq)
}

// GroupKey computes the deterministic correlation group key for an event and groupBy mode.
func GroupKey(groupBy string, ev Event) string {
	policyKey := fmt.Sprintf("%s/%s", strings.TrimSpace(ev.PolicyNamespace), strings.TrimSpace(ev.PolicyName))
	mode := strings.ToLower(strings.TrimSpace(groupBy))
	switch mode {
	case GroupByNamespace:
		ns := strings.TrimSpace(ev.ResourceNamespace)
		if ns == "" {
			ns = strings.TrimSpace(ev.PolicyNamespace)
		}
		if ns == "" {
			ns = "default"
		}
		return fmt.Sprintf("%s|namespace:%s", policyKey, ns)
	case GroupByOwner:
		owner := strings.TrimSpace(ev.OwnerRef)
		if owner == "" {
			owner = formatWorkload(ev)
		}
		if owner == "" {
			owner = "unknown"
		}
		return fmt.Sprintf("%s|owner:%s", policyKey, owner)
	case GroupByPolicy:
		return fmt.Sprintf("%s|policy", policyKey)
	default:
		sig := strings.TrimSpace(ev.Signature)
		if sig == "" {
			sig = strings.TrimSpace(ev.DedupeKey)
		}
		if sig == "" {
			sig = formatWorkload(ev)
		}
		if sig == "" {
			sig = "unknown"
		}
		return fmt.Sprintf("%s|signature:%s", policyKey, sig)
	}
}

func formatWorkload(ev Event) string {
	ns := strings.TrimSpace(ev.ResourceNamespace)
	kind := strings.TrimSpace(ev.ResourceKind)
	name := strings.TrimSpace(ev.ResourceName)
	switch {
	case ns != "" && kind != "" && name != "":
		return fmt.Sprintf("%s/%s/%s", ns, kind, name)
	case kind != "" && name != "":
		return fmt.Sprintf("%s/%s", kind, name)
	case ns != "" && name != "":
		return fmt.Sprintf("%s/%s", ns, name)
	case name != "":
		return name
	case strings.TrimSpace(ev.OwnerRef) != "":
		return strings.TrimSpace(ev.OwnerRef)
	default:
		return ""
	}
}

func rootCausePriority(kind string) int {
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case "node", "cluster", "postgrescluster", "statefulset", "persistentvolumeclaim", "persistentvolume":
		return 0
	case "service", "endpoints", "endpointslice", "ingress", "httproute", "deployment", "daemonset", "replicaset", "job", "cronjob":
		return 1
	default:
		return 2
	}
}

func isHigherPriorityPrimary(candidate Event, candidateIdx int, current Event, currentIdx int) bool {
	candPrio := rootCausePriority(candidate.ResourceKind)
	currPrio := rootCausePriority(current.ResourceKind)
	if candPrio != currPrio {
		return candPrio < currPrio
	}
	if !candidate.ObservedAt.Equal(current.ObservedAt) {
		return candidate.ObservedAt.Before(current.ObservedAt)
	}
	return candidateIdx < currentIdx
}

func buildIncidentSummary(groupBy, groupKey string, primary Event, totalCount, absorbedCount int, workloads []string) string {
	workloadList := "unknown workload"
	if len(workloads) > 0 {
		workloadList = strings.Join(workloads, ", ")
	}
	primarySummary := strings.TrimSpace(primary.Summary)
	if len(primarySummary) > 200 {
		primarySummary = primarySummary[:200]
	}

	if absorbedCount == 0 {
		if primarySummary != "" {
			return fmt.Sprintf("Incident for group %s affecting %s: %s", groupKey, workloadList, primarySummary)
		}
		return fmt.Sprintf("Incident for group %s affecting %s", groupKey, workloadList)
	}

	base := fmt.Sprintf(
		"Correlated %d events (%d absorbed) for group %s (%s) affecting %d workload(s): %s",
		totalCount, absorbedCount, groupKey, groupBy, len(workloads), workloadList,
	)
	if primarySummary != "" {
		return base + ". Primary: " + primarySummary
	}
	return base
}

func cloneEvent(ev Event) Event {
	out := ev
	if ev.Payload != nil {
		out.Payload = cloneMap(ev.Payload)
	}
	return out
}

func cloneMap(src map[string]any) map[string]any {
	dst := make(map[string]any, len(src))
	for k, v := range src {
		dst[k] = cloneValue(v)
	}
	return dst
}

func cloneValue(v any) any {
	switch tv := v.(type) {
	case map[string]any:
		return cloneMap(tv)
	case []any:
		cp := make([]any, len(tv))
		for i, item := range tv {
			cp[i] = cloneValue(item)
		}
		return cp
	default:
		return v
	}
}
