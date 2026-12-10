package governor

import (
	"errors"
	"strings"
	"testing"
)

func TestGovernor_RecordToolOutcome_WarnsThenStalls(t *testing.T) {
	g := New(Config{MaxRepeatedErrors: 3})

	// 1st error: no warning, no stall
	w, err := g.RecordToolOutcome("sandbox_run_cmd", true, "fatal: ambiguous argument HEAD~1")
	if w != "" || err != nil {
		t.Fatalf("1st error: got warn=%q err=%v, want empty", w, err)
	}

	// 2nd identical error: stall warning nudge
	w, err = g.RecordToolOutcome("sandbox_run_cmd", true, "fatal:   ambiguous argument HEAD~1\n")
	if err != nil || !strings.Contains(w, "[STALL WARNING]") {
		t.Fatalf("2nd identical error: expected stall warning, got warn=%q err=%v", w, err)
	}

	// 3rd identical error: clean ErrStalled abort
	_, err = g.RecordToolOutcome("sandbox_run_cmd", true, "fatal: ambiguous argument HEAD~1")
	if !errors.Is(err, ErrStalled) || !IsGovernorError(err) {
		t.Fatalf("3rd identical error: expected ErrStalled, got %v", err)
	}
}

func TestGovernor_RecordToolOutcome_SuccessResetsStreak(t *testing.T) {
	g := New(Config{MaxRepeatedErrors: 3})
	if _, err := g.RecordToolOutcome("k8s_get", true, "not found"); err != nil {
		t.Fatalf("unexpected error on 1st call: %v", err)
	}
	if _, err := g.RecordToolOutcome("k8s_get", true, "not found"); err != nil {
		t.Fatalf("unexpected error on 2nd call: %v", err)
	}
	if w, err := g.RecordToolOutcome("k8s_get", false, "ok"); w != "" || err != nil {
		t.Fatalf("success should reset streak: warn=%q err=%v", w, err)
	}
	if w, err := g.RecordToolOutcome("k8s_get", true, "not found"); w != "" || err != nil {
		t.Fatalf("1st error after reset should not warn or stall: warn=%q err=%v", w, err)
	}
}
