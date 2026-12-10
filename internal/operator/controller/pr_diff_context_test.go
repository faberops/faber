package controller

import (
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
)

func TestExtractPRNumberForDiff(t *testing.T) {
	run := &faberv1beta1.AutomationRun{
		ObjectMeta: metav1.ObjectMeta{
			Annotations: map[string]string{
				faberv1beta1.AnnotationPRNumber: "2110",
			},
		},
	}
	if got := extractPRNumberForDiff(run, nil); got != 2110 {
		t.Fatalf("expected 2110 from annotation, got %d", got)
	}
	if got := extractPRNumberForDiff(nil, []byte(`{"prNumber":42}`)); got != 42 {
		t.Fatalf("expected 42 from prNumber, got %d", got)
	}
	if got := extractPRNumberForDiff(nil, []byte(`{"pr":{"number":99}}`)); got != 99 {
		t.Fatalf("expected 99 from nested pr.number, got %d", got)
	}
}

func TestFormatPRDiffContextSection(t *testing.T) {
	sec := formatPRDiffContextSection(2110, "diff --git a/a.yaml b/a.yaml\n+tag: main\n")
	if !strings.Contains(sec, "Pull Request #2110 Unified Diff") {
		t.Fatalf("missing PR heading: %s", sec)
	}
	if !strings.Contains(sec, "/workspace/.faber-context/pr-diff.patch") {
		t.Fatalf("missing mounted path hint: %s", sec)
	}
	if !strings.Contains(sec, "+tag: main") {
		t.Fatalf("missing diff content: %s", sec)
	}
}

func TestExtractReviewComments_MultiLineSuggestion(t *testing.T) {
	comments := extractReviewComments(map[string]any{
		"comments": []any{
			map[string]any{
				"path":       "kubernetes/apps/faber/faber/app/helmrelease.yaml",
				"startLine":  float64(20),
				"line":       float64(22),
				"side":       "RIGHT",
				"body":       "Pin pullPolicy explicitly",
				"suggestion": "tag: main\npullPolicy: Always",
			},
		},
	})
	if len(comments) != 1 {
		t.Fatalf("expected 1 comment, got %d", len(comments))
	}
	if comments[0].StartLine != 20 || comments[0].Line != 22 {
		t.Fatalf("unexpected line range: %+v", comments[0])
	}
	if comments[0].Suggestion != "tag: main\npullPolicy: Always" {
		t.Fatalf("unexpected suggestion: %q", comments[0].Suggestion)
	}
}
