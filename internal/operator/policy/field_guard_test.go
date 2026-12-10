package policy

import (
	"strings"
	"testing"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/engine/sandbox"
	"github.com/faberops/faber/internal/observability"
)

const deploymentBaselineYAML = `apiVersion: apps/v1
kind: Deployment
metadata:
  name: checkout-api
  namespace: payments
  annotations:
    cert-manager.io/inject-ca-from: payments/checkout-cert
spec:
  replicas: 3
  template:
    spec:
      containers:
        - name: app
          image: ghcr.io/acme/checkout:1.4.0
          env:
            - name: DB_POOL_MAX_SIZE
              value: "20"
          resources:
            limits:
              cpu: "500m"
              memory: "512Mi"
        - name: sidecar
          image: ghcr.io/acme/proxy:2.1.0
          resources:
            limits:
              cpu: "100m"
              memory: "128Mi"
`

func passValidation() *sandbox.ValidationResult {
	return &sandbox.ValidationResult{
		Passed: true,
		Commands: []sandbox.ValidationCommandResult{
			{Command: "kubeconform -strict", ExitCode: 0},
		},
	}
}

func TestFieldAllowlistAllowsPermittedFieldAndDeniesOthers(t *testing.T) {
	t.Parallel()
	eval := NewEvaluator(nil)

	br := &faberv1beta1.BlastRadius{
		Paths: []string{"kubernetes/apps/**"},
		Fields: []faberv1beta1.FieldAllowRule{
			{
				Kind:      "Deployment",
				Namespace: "payments",
				Name:      "checkout-api",
				AllowedPaths: []string{
					"spec.template.spec.containers[name=app].resources.limits.cpu",
				},
			},
		},
	}

	t.Run("allowed CPU limit change passes", func(t *testing.T) {
		t.Parallel()
		modified := strings.Replace(deploymentBaselineYAML, `cpu: "500m"`, `cpu: "1000m"`, 1)
		res := eval.Evaluate(EvalRequest{
			BlastRadius: br,
			Diff: &sandbox.DiffResult{
				ChangedFiles: 1,
				ChangedLines: 2,
				Additions: []sandbox.FileChange{{
					Path:       "kubernetes/apps/payments/deployment.yaml",
					OldContent: []byte(deploymentBaselineYAML),
					Content:    []byte(modified),
				}},
			},
			Validation: passValidation(),
		})
		if !res.Allowed {
			t.Fatalf("expected allowed CPU limit change to pass, got %v", res.Err())
		}
	})

	t.Run("disallowed field on same object in same file is denied", func(t *testing.T) {
		t.Parallel()
		modified := strings.Replace(deploymentBaselineYAML, "replicas: 3", "replicas: 6", 1)
		res := eval.Evaluate(EvalRequest{
			BlastRadius: br,
			Diff: &sandbox.DiffResult{
				ChangedFiles: 1,
				ChangedLines: 2,
				Additions: []sandbox.FileChange{{
					Path:       "kubernetes/apps/payments/deployment.yaml",
					OldContent: []byte(deploymentBaselineYAML),
					Content:    []byte(modified),
				}},
			},
			Validation: passValidation(),
		})
		if res.Allowed {
			t.Fatal("expected replicas change to be denied")
		}
		if len(res.Violations) != 1 || res.Violations[0].Reason != observability.DenialReasonDisallowedField {
			t.Fatalf("unexpected violations: %+v", res.Violations)
		}
		if !strings.Contains(res.Violations[0].Message, "spec.replicas") {
			t.Fatalf("expected spec.replicas in message, got %q", res.Violations[0].Message)
		}
	})

	t.Run("disallowed container in same object is denied", func(t *testing.T) {
		t.Parallel()
		modified := strings.Replace(deploymentBaselineYAML, `cpu: "100m"`, `cpu: "250m"`, 1)
		res := eval.Evaluate(EvalRequest{
			BlastRadius: br,
			Diff: &sandbox.DiffResult{
				ChangedFiles: 1,
				ChangedLines: 2,
				Additions: []sandbox.FileChange{{
					Path:       "kubernetes/apps/payments/deployment.yaml",
					OldContent: []byte(deploymentBaselineYAML),
					Content:    []byte(modified),
				}},
			},
			Validation: passValidation(),
		})
		if res.Allowed {
			t.Fatal("expected sidecar CPU change to be denied")
		}
		if res.Violations[0].Reason != observability.DenialReasonDisallowedField {
			t.Fatalf("unexpected reason: %+v", res.Violations)
		}
	})

	t.Run("change to another object in an allowed file is denied", func(t *testing.T) {
		t.Parallel()
		otherObj := `apiVersion: apps/v1
kind: Deployment
metadata:
  name: billing-api
  namespace: payments
spec:
  replicas: 2
`
		multiOld := deploymentBaselineYAML + "---\n" + otherObj
		multiNew := deploymentBaselineYAML + "---\n" + strings.Replace(otherObj, "replicas: 2", "replicas: 4", 1)
		res := eval.Evaluate(EvalRequest{
			BlastRadius: br,
			Diff: &sandbox.DiffResult{
				ChangedFiles: 1,
				ChangedLines: 2,
				Additions: []sandbox.FileChange{{
					Path:       "kubernetes/apps/payments/all.yaml",
					OldContent: []byte(multiOld),
					Content:    []byte(multiNew),
				}},
			},
			Validation: passValidation(),
		})
		if res.Allowed {
			t.Fatal("expected change to unmatched object billing-api to be denied")
		}
		if res.Violations[0].Reason != observability.DenialReasonDisallowedField || !strings.Contains(res.Violations[0].Message, "billing-api") {
			t.Fatalf("unexpected violations: %+v", res.Violations)
		}
	})

	t.Run("playbook without blastRadius.fields behaves unchanged", func(t *testing.T) {
		t.Parallel()
		modified := strings.Replace(deploymentBaselineYAML, "replicas: 3", "replicas: 6", 1)
		res := eval.Evaluate(EvalRequest{
			BlastRadius: &faberv1beta1.BlastRadius{
				Paths: []string{"kubernetes/apps/**"},
			},
			Diff: &sandbox.DiffResult{
				ChangedFiles: 1,
				ChangedLines: 2,
				Additions: []sandbox.FileChange{{
					Path:       "kubernetes/apps/payments/deployment.yaml",
					OldContent: []byte(deploymentBaselineYAML),
					Content:    []byte(modified),
				}},
			},
			Validation: passValidation(),
		})
		if !res.Allowed {
			t.Fatalf("expected playbook without blastRadius.fields to allow replicas edit, got %v", res.Err())
		}
	})
}

func TestFieldAllowlistSupportsDottedAnnotationsWildcardsAndNamedEnv(t *testing.T) {
	t.Parallel()
	eval := NewEvaluator(nil)

	br := &faberv1beta1.BlastRadius{
		Paths: []string{"kubernetes/**"},
		Fields: []faberv1beta1.FieldAllowRule{
			{
				Kind: "Deployment",
				AllowedPaths: []string{
					"metadata.annotations.cert-manager.io/inject-ca-from",
					"spec.template.spec.containers[*].env[name=DB_POOL_MAX_SIZE].value",
				},
			},
		},
	}

	modified := strings.Replace(deploymentBaselineYAML, "payments/checkout-cert", "payments/checkout-cert-v2", 1)
	modified = strings.Replace(modified, `value: "20"`, `value: "13"`, 1)
	res := eval.Evaluate(EvalRequest{
		BlastRadius: br,
		Diff: &sandbox.DiffResult{
			ChangedFiles: 1,
			ChangedLines: 4,
			Additions: []sandbox.FileChange{{
				Path:       "kubernetes/apps/payments/deployment.yaml",
				OldContent: []byte(deploymentBaselineYAML),
				Content:    []byte(modified),
			}},
		},
		Validation: passValidation(),
	})
	if !res.Allowed {
		t.Fatalf("expected dotted annotation and named env value edit to pass, got %v", res.Err())
	}

	// Adding an unapproved annotation in metadata.annotations must be denied.
	badAnn := strings.Replace(
		deploymentBaselineYAML,
		"cert-manager.io/inject-ca-from: payments/checkout-cert",
		"cert-manager.io/inject-ca-from: payments/checkout-cert\n    other.io/flag: enabled",
		1,
	)
	badRes := eval.Evaluate(EvalRequest{
		BlastRadius: br,
		Diff: &sandbox.DiffResult{
			ChangedFiles: 1,
			ChangedLines: 1,
			Additions: []sandbox.FileChange{{
				Path:       "kubernetes/apps/payments/deployment.yaml",
				OldContent: []byte(deploymentBaselineYAML),
				Content:    []byte(badAnn),
			}},
		},
		Validation: passValidation(),
	})
	if badRes.Allowed {
		t.Fatal("expected unapproved annotation to be denied")
	}
	if badRes.Violations[0].Reason != observability.DenialReasonDisallowedField {
		t.Fatalf("unexpected violation: %+v", badRes.Violations)
	}
}
