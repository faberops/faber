package observability

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestAuditLoggerMemoryRingAndQuery(t *testing.T) {
	base := time.Date(2026, 11, 29, 1, 0, 0, 0, time.UTC)
	idx := 0
	al, err := NewAuditLogger(AuditLoggerConfig{
		RingSize: 3,
		Now: func() time.Time {
			ts := base.Add(time.Duration(idx) * time.Minute)
			idx++
			return ts
		},
	})
	if err != nil {
		t.Fatalf("NewAuditLogger: %v", err)
	}
	t.Cleanup(func() {
		if err := al.Close(); err != nil {
			t.Errorf("close audit logger: %v", err)
		}
	})

	al.Record(AuditEvent{EventType: AuditEventTriggerAccepted, Namespace: "faber", Policy: "p1", RunID: "r1", Outcome: "accepted"})
	al.Record(AuditEvent{EventType: AuditEventDiffGateEvaluated, Namespace: "faber", Policy: "p1", RunID: "r1", Outcome: "allowed"})
	al.Record(AuditEvent{EventType: AuditEventApprovalDecided, Namespace: "team-a", Policy: "p2", RunID: "r2", Actor: "jan@example.com", Outcome: "approved"})
	// Exceeds ringSize=3 -> evicts r1 trigger.accepted
	al.Record(AuditEvent{EventType: AuditEventPRSynced, Namespace: "team-a", Policy: "p2", RunID: "r2", CommitSHA: "abc123", PRURL: "https://github.com/org/repo/pull/9", CostUSD: 0.04})

	all, err := al.Query(AuditQuery{})
	if err != nil {
		t.Fatalf("Query all: %v", err)
	}
	if len(all) != 3 {
		t.Fatalf("ring len = %d, want 3", len(all))
	}
	if all[0].EventType != AuditEventDiffGateEvaluated || all[2].EventType != AuditEventPRSynced {
		t.Fatalf("unexpected ring order: %+v", all)
	}

	byNS, err := al.Query(AuditQuery{Namespace: "team-a"})
	if err != nil {
		t.Fatalf("Query by namespace: %v", err)
	}
	if len(byNS) != 2 {
		t.Fatalf("team-a len = %d, want 2", len(byNS))
	}

	byType, err := al.Query(AuditQuery{EventType: AuditEventApprovalDecided})
	if err != nil {
		t.Fatalf("Query by type: %v", err)
	}
	if len(byType) != 1 || byType[0].Actor != "jan@example.com" {
		t.Fatalf("unexpected approval event: %+v", byType)
	}

	sinceFiltered, err := al.Query(AuditQuery{Since: base.Add(3 * time.Minute)})
	if err != nil {
		t.Fatalf("Query since: %v", err)
	}
	if len(sinceFiltered) != 1 || sinceFiltered[0].CommitSHA != "abc123" {
		t.Fatalf("unexpected since result: %+v", sinceFiltered)
	}

	limited, err := al.Query(AuditQuery{Limit: 1})
	if err != nil {
		t.Fatalf("Query limit: %v", err)
	}
	if len(limited) != 1 || limited[0].EventType != AuditEventPRSynced {
		t.Fatalf("expected latest event for limit=1, got %+v", limited)
	}
}

func TestAuditLoggerFilePersistencePermissionsAndConcurrency(t *testing.T) {
	auditPath := filepath.Join(t.TempDir(), "sub", "audit.jsonl")
	al, err := NewAuditLogger(AuditLoggerConfig{
		Path:     auditPath,
		RingSize: 2,
	})
	if err != nil {
		t.Fatalf("NewAuditLogger file: %v", err)
	}

	info, err := os.Stat(auditPath)
	if err != nil {
		t.Fatalf("stat audit file: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("audit file mode = %#o, want 0600", perm)
	}

	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			al.Record(AuditEvent{
				EventType: AuditEventTriggerAccepted,
				Namespace: "faber",
				Policy:    "ops-hygiene",
				Outcome:   "accepted",
				Details:   map[string]any{"idx": n},
			})
		}(i)
	}
	wg.Wait()

	if err := al.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Reopen a fresh AuditLogger pointing at the same file and verify full read-back beyond RingSize=2.
	al2, err := NewAuditLogger(AuditLoggerConfig{
		Path:     auditPath,
		RingSize: 2,
	})
	if err != nil {
		t.Fatalf("reopen NewAuditLogger: %v", err)
	}
	t.Cleanup(func() {
		if err := al2.Close(); err != nil {
			t.Errorf("close audit logger 2: %v", err)
		}
	})

	got, err := al2.Query(AuditQuery{Policy: "ops-hygiene"})
	if err != nil {
		t.Fatalf("Query from file: %v", err)
	}
	if len(got) != 10 {
		t.Fatalf("read back %d events from file, want 10", len(got))
	}
}

func TestAuditLoggerStdoutAndNilSafety(t *testing.T) {
	var buf bytes.Buffer
	al, err := NewAuditLogger(AuditLoggerConfig{
		Path:   "stdout",
		Stdout: &buf,
	})
	if err != nil {
		t.Fatalf("NewAuditLogger stdout: %v", err)
	}
	al.Record(AuditEvent{
		EventType: AuditEventCircuitBreakerTripped,
		Namespace: "team-b",
		Policy:    "flux-fixer",
		Outcome:   "skipped",
		Reason:    "NamespaceCostCapExceeded",
		CostUSD:   1.5,
	})

	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != 1 {
		t.Fatalf("stdout lines = %d, want 1", len(lines))
	}
	var decoded AuditEvent
	if err := json.Unmarshal([]byte(lines[0]), &decoded); err != nil {
		t.Fatalf("unmarshal stdout JSONL: %v", err)
	}
	if decoded.EventType != AuditEventCircuitBreakerTripped || decoded.Reason != "NamespaceCostCapExceeded" {
		t.Fatalf("unexpected stdout event: %+v", decoded)
	}

	// Nil receiver safety.
	var nilLogger *AuditLogger
	nilLogger.Record(AuditEvent{EventType: AuditEventPRClosed})
	res, err := nilLogger.Query(AuditQuery{})
	if err != nil || len(res) != 0 {
		t.Fatalf("nil Query = (%v, %v), want empty nil err", res, err)
	}
	if err := nilLogger.Close(); err != nil {
		t.Fatalf("nil Close: %v", err)
	}
}

func TestV160AuditEventConstants(t *testing.T) {
	al, err := NewAuditLogger(AuditLoggerConfig{RingSize: 8})
	if err != nil {
		t.Fatalf("NewAuditLogger: %v", err)
	}
	t.Cleanup(func() {
		if err := al.Close(); err != nil {
			t.Errorf("close audit logger: %v", err)
		}
	})

	al.Record(AuditEvent{EventType: AuditEventAuthzDenied, Actor: "bob", Outcome: "denied", Reason: "not_owner"})
	al.Record(AuditEvent{EventType: AuditEventFleetCommandQueued, Actor: "jan", Outcome: "queued"})
	al.Record(AuditEvent{EventType: AuditEventFleetCommandExecuted, Actor: "spoke-1", Outcome: "acked"})

	got, err := al.Query(AuditQuery{})
	if err != nil {
		t.Fatalf("Query: %v", err)
	}
	if len(got) != 3 {
		t.Fatalf("events len = %d, want 3", len(got))
	}
	if got[0].EventType != "authz.denied" || got[1].EventType != "fleet.command.queued" || got[2].EventType != "fleet.command.executed" {
		t.Fatalf("unexpected v1.6.0 audit event types: %+v", got)
	}
}
