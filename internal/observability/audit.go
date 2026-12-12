package observability

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	// DefaultAuditRingSize is the default in-memory ring buffer capacity for AuditLogger.
	DefaultAuditRingSize = 4096
	maxAuditLineBytes    = 2 << 20 // 2 MiB
)

// Audit event type constants emitted across controller, trigger and API lifecycles.
const (
	AuditEventTriggerAccepted       = "trigger.accepted"
	AuditEventTriggerDropped        = "trigger.dropped"
	AuditEventDiffGateEvaluated     = "diff_gate.evaluated"
	AuditEventVerifierCompleted     = "verifier.completed"
	AuditEventApprovalRequested     = "approval.requested"
	AuditEventApprovalDecided       = "approval.decided"
	AuditEventCircuitBreakerTripped = "circuit_breaker.tripped"
	AuditEventPRSynced              = "pr.synced"
	AuditEventPRClosed              = "pr.closed"
	AuditEventSystemPaused          = "system.paused"
	AuditEventSystemResumed         = "system.resumed"
	AuditEventLearningProposed      = "learning.proposed"
	AuditEventAuthzDenied           = "authz.denied"
	AuditEventFleetCommandQueued    = "fleet.command.queued"
	AuditEventFleetCommandExecuted  = "fleet.command.executed"
	AuditEventMemoryPromoted        = "memory.promoted"
	AuditEventMemoryDeleted         = "memory.deleted"
	AuditEventUpgradeQuarantined    = "upgrade.quarantined"
	AuditEventUpgradeUnquarantined  = "upgrade.unquarantined"
	AuditEventUpgradeTriggered      = "upgrade.triggered"
	AuditEventUpgradeAutoReverted   = "upgrade.auto_reverted"
	AuditEventAITLGatekeeper        = "aitl.gatekeeper"
	AuditEventTrustPromoted         = "trust.promoted"
)

// AuditEvent is one immutable structured governance and lifecycle audit record.
type AuditEvent struct {
	Timestamp time.Time      `json:"timestamp"`
	EventType string         `json:"eventType"`
	Namespace string         `json:"namespace,omitempty"`
	Policy    string         `json:"policy,omitempty"`
	RunID     string         `json:"runId,omitempty"`
	Actor     string         `json:"actor,omitempty"`
	Outcome   string         `json:"outcome,omitempty"`
	Reason    string         `json:"reason,omitempty"`
	CommitSHA string         `json:"commitSha,omitempty"`
	PRURL     string         `json:"prUrl,omitempty"`
	CostUSD   float64        `json:"costUsd,omitempty"`
	Details   map[string]any `json:"details,omitempty"`
}

// AuditQuery filters immutable audit records returned by AuditLogger.Query.
type AuditQuery struct {
	Policy    string
	Namespace string
	EventType string
	Since     time.Time
	Limit     int
}

// AuditLoggerConfig configures an AuditLogger instance.
type AuditLoggerConfig struct {
	// Path selects the durable output sink:
	//   ""       -> in-memory ring buffer only
	//   "stdout" -> JSONL to Stdout (default os.Stdout) plus memory ring
	//   <path>   -> mode 0600 append-only JSONL file plus memory ring and disk read-back
	Path     string
	RingSize int
	Stdout   io.Writer
	Logger   *slog.Logger
	Now      func() time.Time
}

// AuditLogger records structured JSONL audit events thread-safely to an
// in-memory ring buffer and optional stdout or append-only 0600 file sink.
type AuditLogger struct {
	mu       sync.Mutex
	filePath string
	file     *os.File
	writer   io.Writer
	ringSize int
	ring     []AuditEvent
	logger   *slog.Logger
	now      func() time.Time
	closed   bool
}

// NewAuditLogger creates a thread-safe AuditLogger.
func NewAuditLogger(cfg AuditLoggerConfig) (*AuditLogger, error) {
	ringSize := cfg.RingSize
	if ringSize <= 0 {
		ringSize = DefaultAuditRingSize
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	l := &AuditLogger{
		ringSize: ringSize,
		ring:     make([]AuditEvent, 0, min(ringSize, 128)),
		logger:   logger,
		now:      nowFn,
	}

	rawPath := strings.TrimSpace(cfg.Path)
	switch {
	case rawPath == "":
		// In-memory ring only.
	case strings.EqualFold(rawPath, "stdout"):
		if cfg.Stdout != nil {
			l.writer = cfg.Stdout
		} else {
			l.writer = os.Stdout
		}
	default:
		cleanPath := filepath.Clean(rawPath)
		dir := filepath.Dir(cleanPath)
		if dir != "" && dir != "." {
			if err := os.MkdirAll(dir, 0o750); err != nil {
				return nil, fmt.Errorf("observability: create audit log directory %q: %w", dir, err)
			}
		}
		// #nosec G304 -- audit log path is explicitly configured by the operator via --audit-log-path
		f, err := os.OpenFile(cleanPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			return nil, fmt.Errorf("observability: open audit log %q: %w", cleanPath, err)
		}
		if chmodErr := f.Chmod(0o600); chmodErr != nil {
			return nil, errors.Join(fmt.Errorf("observability: chmod audit log %q: %w", cleanPath, chmodErr), f.Close())
		}
		l.filePath = cleanPath
		l.file = f
		l.writer = f
	}

	return l, nil
}

// Record appends one AuditEvent to the ring buffer and configured JSONL sink.
// Calling Record on a nil AuditLogger is a safe no-op.
func (l *AuditLogger) Record(ev AuditEvent) {
	if l == nil {
		return
	}

	if ev.Timestamp.IsZero() {
		ev.Timestamp = l.now().UTC()
	} else {
		ev.Timestamp = ev.Timestamp.UTC()
	}
	if len(ev.Details) > 0 {
		copied := make(map[string]any, len(ev.Details))
		for k, v := range ev.Details {
			copied[k] = v
		}
		ev.Details = copied
	}

	line, marshalErr := json.Marshal(ev)
	if marshalErr != nil {
		l.logger.Warn("marshal audit event failed", slog.String("event_type", ev.EventType), slog.Any("error", marshalErr))
		return
	}
	line = append(line, '\n')

	l.mu.Lock()
	defer l.mu.Unlock()

	if len(l.ring) >= l.ringSize {
		copy(l.ring, l.ring[1:])
		l.ring[len(l.ring)-1] = ev
	} else {
		l.ring = append(l.ring, ev)
	}

	if l.writer != nil && !l.closed {
		if _, err := l.writer.Write(line); err != nil {
			l.logger.Warn("write audit event failed", slog.String("event_type", ev.EventType), slog.Any("error", err))
		}
	}
}

// Query returns matching audit events in chronological order. When Limit is
// positive and more events match than Limit, the most recent Limit matching
// events are returned in chronological order.
func (l *AuditLogger) Query(q AuditQuery) ([]AuditEvent, error) {
	if l == nil {
		return []AuditEvent{}, nil
	}

	l.mu.Lock()
	defer l.mu.Unlock()

	if l.filePath != "" {
		events, err := readAuditFile(l.filePath, q)
		if err != nil {
			return nil, err
		}
		return events, nil
	}

	matched := make([]AuditEvent, 0, len(l.ring))
	for i := range l.ring {
		if matchesAuditQuery(l.ring[i], q) {
			matched = append(matched, cloneAuditEvent(l.ring[i]))
		}
	}
	if q.Limit > 0 && len(matched) > q.Limit {
		matched = matched[len(matched)-q.Limit:]
	}
	return matched, nil
}

// Close closes the underlying audit file handle if configured. Safe on nil and idempotent.
func (l *AuditLogger) Close() error {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return nil
	}
	l.closed = true
	if l.file != nil {
		err := l.file.Close()
		l.file = nil
		l.writer = nil
		return err
	}
	return nil
}

func readAuditFile(path string, q AuditQuery) (out []AuditEvent, err error) {
	// #nosec G304 -- path is the validated operator-configured audit log file
	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return []AuditEvent{}, nil
		}
		return nil, fmt.Errorf("observability: read audit log %q: %w", path, err)
	}
	defer func() {
		err = errors.Join(err, f.Close())
	}()

	matched := []AuditEvent{}
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64<<10), maxAuditLineBytes)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var ev AuditEvent
		if unmarshalErr := json.Unmarshal([]byte(line), &ev); unmarshalErr != nil {
			continue
		}
		if matchesAuditQuery(ev, q) {
			matched = append(matched, ev)
		}
	}
	if scanErr := scanner.Err(); scanErr != nil {
		return nil, fmt.Errorf("observability: scan audit log %q: %w", path, scanErr)
	}
	if q.Limit > 0 && len(matched) > q.Limit {
		matched = matched[len(matched)-q.Limit:]
	}
	return matched, nil
}

func matchesAuditQuery(ev AuditEvent, q AuditQuery) bool {
	if q.Policy != "" && ev.Policy != q.Policy {
		return false
	}
	if q.Namespace != "" && ev.Namespace != q.Namespace {
		return false
	}
	if q.EventType != "" && ev.EventType != q.EventType {
		return false
	}
	if !q.Since.IsZero() && ev.Timestamp.Before(q.Since.UTC()) {
		return false
	}
	return true
}

func cloneAuditEvent(ev AuditEvent) AuditEvent {
	if len(ev.Details) > 0 {
		copied := make(map[string]any, len(ev.Details))
		for k, v := range ev.Details {
			copied[k] = v
		}
		ev.Details = copied
	}
	return ev
}
