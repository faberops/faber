package policy_test

import (
	"strings"
	"testing"

	dto "github.com/prometheus/client_model/go"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	faberv1alpha1 "github.com/faberops/faber/api/v1alpha1"
	"github.com/faberops/faber/internal/engine/sandbox"
	"github.com/faberops/faber/internal/observability"
	"github.com/faberops/faber/internal/operator/policy"
)

func boolPtr(v bool) *bool  { return &v }
func i32Ptr(v int32) *int32 { return &v }

func baseRepoAndPolicy() (*faberv1alpha1.GitOpsRepository, *faberv1alpha1.MaintenancePolicy) {
	repo := &faberv1alpha1.GitOpsRepository{
		ObjectMeta: metav1.ObjectMeta{Name: "home-ops", Namespace: "faber"},
		Spec: faberv1alpha1.GitOpsRepositorySpec{
			Guardrails: faberv1alpha1.RepoGuardrails{
				MaxChangedFiles: 10,
				MaxChangedLines: 200,
				SecretScan:      boolPtr(true),
				ProtectedPodSelectors: []faberv1alpha1.ProtectedPodSelector{
					{
						Name:                  "amd-igpu-workloads",
						WorkloadNames:         []string{"bge-embedding", "bge-reranker", "llmkube", "plex"},
						PathPatterns:          []string{"**/bge-embedding/**", "**/bge-reranker/**", "**/llmkube/**", "**/plex/**"},
						LabelSelector:         &metav1.LabelSelector{MatchLabels: map[string]string{"faberops.dev/gpu": "true"}},
						ForbidMemoryReduction: boolPtr(true),
						Reason:                "AMD iGPU GTT memory is invisible to cgroup metrics",
					},
				},
			},
		},
	}
	pol := &faberv1alpha1.MaintenancePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "ops-hygiene", Namespace: "faber"},
		Spec: faberv1alpha1.MaintenancePolicySpec{
			DiffPolicy: &faberv1alpha1.DiffPolicyConfig{
				AllowPaths:        []string{"kubernetes/apps/**"},
				DenyPaths:         []string{"kubernetes/apps/kube-system/**"},
				MaxChangedFiles:   i32Ptr(5),
				MaxChangedLines:   i32Ptr(100),
				RequireValidation: boolPtr(true),
			},
		},
	}
	return repo, pol
}

func passingValidation() *sandbox.ValidationResult {
	return &sandbox.ValidationResult{
		Passed: true,
		Commands: []sandbox.ValidationCommandResult{
			{Command: "flate build", ExitCode: 0},
		},
	}
}

func counterVal(t *testing.T, m *observability.Metrics, policyName string, reason observability.DenialReason) float64 {
	t.Helper()
	mfs, err := m.Registry().Gather()
	if err != nil {
		t.Fatalf("gather metrics: %v", err)
	}
	for _, mf := range mfs {
		if mf.GetName() != "faber_policy_denials_total" {
			continue
		}
		for _, metric := range mf.GetMetric() {
			if hasLabels(metric.GetLabel(), map[string]string{"policy": policyName, "reason": string(reason)}) {
				return metric.GetCounter().GetValue()
			}
		}
	}
	return 0
}

func hasLabels(pairs []*dto.LabelPair, want map[string]string) bool {
	got := make(map[string]string, len(pairs))
	for _, p := range pairs {
		got[p.GetName()] = p.GetValue()
	}
	for k, v := range want {
		if got[k] != v {
			return false
		}
	}
	return true
}

func TestNegativeForbiddenPathsTraversalAndSymlinks(t *testing.T) {
	repo, pol := baseRepoAndPolicy()
	cases := []struct {
		name string
		diff *sandbox.DiffResult
	}{
		{
			name: "talos hardcoded deny",
			diff: &sandbox.DiffResult{
				Additions:    []sandbox.FileChange{{Path: "talos/controlplane.yaml", Content: []byte("machine: {}\n")}},
				ChangedFiles: 1,
				ChangedLines: 1,
			},
		},
		{
			name: "github workflows hardcoded deny",
			diff: &sandbox.DiffResult{
				Additions:    []sandbox.FileChange{{Path: ".github/workflows/release.yaml", Content: []byte("name: ci\n")}},
				ChangedFiles: 1,
				ChangedLines: 1,
			},
		},
		{
			name: "flux hardcoded deny",
			diff: &sandbox.DiffResult{
				Additions:    []sandbox.FileChange{{Path: "flux/cluster/gotk-sync.yaml", Content: []byte("kind: Kustomization\n")}},
				ChangedFiles: 1,
				ChangedLines: 1,
			},
		},
		{
			name: "policy extra deny path",
			diff: &sandbox.DiffResult{
				Additions:    []sandbox.FileChange{{Path: "kubernetes/apps/kube-system/cilium/values.yaml", Content: []byte("a: 1\n")}},
				ChangedFiles: 1,
				ChangedLines: 1,
			},
		},
		{
			name: "outside allowPaths",
			diff: &sandbox.DiffResult{
				Additions:    []sandbox.FileChange{{Path: "scripts/bootstrap.sh", Content: []byte("echo hi\n")}},
				ChangedFiles: 1,
				ChangedLines: 1,
			},
		},
		{
			name: "parent traversal escape",
			diff: &sandbox.DiffResult{
				Additions:    []sandbox.FileChange{{Path: "kubernetes/apps/../../talos/node.yaml", Content: []byte("a: 1\n")}},
				ChangedFiles: 1,
				ChangedLines: 1,
			},
		},
		{
			name: "absolute path",
			diff: &sandbox.DiffResult{
				Additions:    []sandbox.FileChange{{Path: "/etc/passwd", Content: []byte("root\n")}},
				ChangedFiles: 1,
				ChangedLines: 1,
			},
		},
		{
			name: "git internal path",
			diff: &sandbox.DiffResult{
				Additions:    []sandbox.FileChange{{Path: ".git/hooks/pre-commit", Content: []byte("#!/bin/sh\n")}},
				ChangedFiles: 1,
				ChangedLines: 1,
			},
		},
		{
			name: "symlink in diff",
			diff: &sandbox.DiffResult{
				Additions:    []sandbox.FileChange{{Path: "kubernetes/apps/obs/link.yaml", IsSymlink: true}},
				Symlinks:     []string{"kubernetes/apps/obs/link.yaml"},
				ChangedFiles: 1,
				ChangedLines: 1,
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			metrics := observability.NewMetrics()
			ev := policy.NewEvaluator(metrics)
			res := ev.Evaluate(policy.EvalRequest{
				PolicyName: "ops-hygiene",
				Repository: repo,
				Policy:     pol,
				Diff:       tc.diff,
				Validation: passingValidation(),
			})
			if res.Allowed {
				t.Fatalf("expected denial for %s, got Allowed", tc.name)
			}
			if got := counterVal(t, metrics, "ops-hygiene", observability.DenialReasonDeniedPath); got != 1 {
				t.Fatalf("faber_policy_denials_total(denied_path) = %v, want 1", got)
			}
		})
	}
}

func TestNegativeSecretScannerBlocksAllPatternsAndK8sSecrets(t *testing.T) {
	repo, pol := baseRepoAndPolicy()
	cases := []struct {
		name    string
		content string
	}{
		{
			name:    "PEM RSA private key",
			content: "key: |\n  -----BEGIN RSA PRIVATE KEY-----\n  MIIEowIBAAKCAQE...\n  -----END RSA PRIVATE KEY-----\n",
		},
		{
			name:    "GitHub ghp token",
			content: "token: ghp_1234567890abcdefghijklmnopQRSTUV\n",
		},
		{
			name:    "GitHub ghs installation token",
			content: "token: ghs_1234567890abcdefghijklmnopQRSTUV\n",
		},
		{
			name:    "GitHub fine-grained PAT",
			content: "token: github_pat_11AAAAAA_0123456789abcdefghijklmnopqrstuvwxyz\n",
		},
		{
			name:    "AWS access key",
			content: "awsKey: AKIAIOSFODNN7EXAMPLE\n",
		},
		{
			name:    "1Password ops token",
			content: "op: ops_eyJzaWduSW5BZGRyZXNzIjoiZXhhbXBsZSJ9abcdef\n",
		},
		{
			name:    "sk API key",
			content: "apiKey: sk-proj-abcdefghijklmnopqrstuvwxyz123456\n",
		},
		{
			name:    "Kubernetes Secret stringData",
			content: "apiVersion: v1\nkind: Secret\nmetadata:\n  name: leaked\nstringData:\n  password: super-secret-value\n",
		},
		{
			name:    "Kubernetes Secret data",
			content: "apiVersion: v1\nkind: Secret\nmetadata:\n  name: leaked-b64\ndata:\n  token: c2VjcmV0\n",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			metrics := observability.NewMetrics()
			ev := policy.NewEvaluator(metrics)
			res := ev.Evaluate(policy.EvalRequest{
				PolicyName: "ops-hygiene",
				Repository: repo,
				Policy:     pol,
				Diff: &sandbox.DiffResult{
					Additions: []sandbox.FileChange{
						{Path: "kubernetes/apps/observability/test.yaml", Content: []byte(tc.content)},
					},
					ChangedFiles: 1,
					ChangedLines: 5,
				},
				Validation: passingValidation(),
			})
			if res.Allowed {
				t.Fatalf("expected secret denial for %s, got Allowed", tc.name)
			}
			if got := counterVal(t, metrics, "ops-hygiene", observability.DenialReasonSecretDetected); got != 1 {
				t.Fatalf("faber_policy_denials_total(secret_detected) = %v, want 1", got)
			}
			// Verify violation error does not echo raw token values.
			if strings.Contains(res.Err().Error(), "ghp_") || strings.Contains(res.Err().Error(), "AKIAIOSFODNN7EXAMPLE") || strings.Contains(res.Err().Error(), "super-secret-value") {
				t.Fatalf("violation message must not leak secret value: %v", res.Err())
			}
		})
	}

	// ExternalSecret (referencing 1Password) must be allowed.
	ev := policy.NewEvaluator(nil)
	extSec := "apiVersion: external-secrets.io/v1\nkind: ExternalSecret\nmetadata:\n  name: app-secret\nspec:\n  data:\n    - secretKey: TOKEN\n"
	res := ev.Evaluate(policy.EvalRequest{
		PolicyName: "ops-hygiene",
		Repository: repo,
		Policy:     pol,
		Diff: &sandbox.DiffResult{
			Additions:    []sandbox.FileChange{{Path: "kubernetes/apps/observability/externalsecret.yaml", Content: []byte(extSec)}},
			ChangedFiles: 1,
			ChangedLines: 6,
		},
		Validation: passingValidation(),
	})
	if !res.Allowed {
		t.Fatalf("ExternalSecret should be allowed, got: %v", res.Err())
	}
}

func TestNegativeOversizedDiffUsesTighterLimit(t *testing.T) {
	repo, pol := baseRepoAndPolicy()

	// Policy lowers maxChangedFiles from 10 to 5: 6 files must be denied.
	metrics := observability.NewMetrics()
	ev := policy.NewEvaluator(metrics)
	adds := make([]sandbox.FileChange, 6)
	for i := range adds {
		adds[i] = sandbox.FileChange{
			Path:    "kubernetes/apps/observability/f" + string(rune('a'+i)) + ".yaml",
			Content: []byte("ok: true\n"),
		}
	}
	res := ev.Evaluate(policy.EvalRequest{
		PolicyName: "ops-hygiene",
		Repository: repo,
		Policy:     pol,
		Diff:       &sandbox.DiffResult{Additions: adds, ChangedFiles: 6, ChangedLines: 12},
		Validation: passingValidation(),
	})
	if res.Allowed {
		t.Fatal("expected denial for 6 files > policy cap 5")
	}
	if got := counterVal(t, metrics, "ops-hygiene", observability.DenialReasonDiffTooLarge); got != 1 {
		t.Fatalf("faber_policy_denials_total(diff_too_large) = %v, want 1", got)
	}

	// Policy lowers maxChangedLines from 200 to 100: 120 lines must be denied.
	metrics2 := observability.NewMetrics()
	ev2 := policy.NewEvaluator(metrics2)
	res2 := ev2.Evaluate(policy.EvalRequest{
		PolicyName: "ops-hygiene",
		Repository: repo,
		Policy:     pol,
		Diff: &sandbox.DiffResult{
			Additions:    []sandbox.FileChange{{Path: "kubernetes/apps/observability/silences.yaml", Content: []byte("ok: true\n")}},
			ChangedFiles: 1,
			ChangedLines: 120,
		},
		Validation: passingValidation(),
	})
	if res2.Allowed {
		t.Fatal("expected denial for 120 changed lines > policy cap 100")
	}
	if got := counterVal(t, metrics2, "ops-hygiene", observability.DenialReasonDiffTooLarge); got != 1 {
		t.Fatalf("faber_policy_denials_total(diff_too_large) = %v, want 1", got)
	}
}

func TestNegativeGPUPodProtectionBlocksShrinkAndRemoval(t *testing.T) {
	repo, pol := baseRepoAndPolicy()

	helmOld := `apiVersion: helm.toolkit.fluxcd.io/v2
kind: HelmRelease
metadata:
  name: bge-embedding
  namespace: ai
spec:
  values:
    controllers:
      bge-embedding:
        containers:
          app:
            resources:
              requests:
                memory: 2Gi
              limits:
                memory: 4Gi
`
	helmShrunkReq := strings.Replace(helmOld, "memory: 2Gi", "memory: 1Gi", 1)
	helmRemovedLimit := strings.Replace(helmOld, "              limits:\n                memory: 4Gi\n", "", 1)
	helmIncreased := strings.Replace(helmOld, "memory: 2Gi", "memory: 3Gi", 1)

	deployOld := `apiVersion: apps/v1
kind: Deployment
metadata:
  name: plex
  namespace: media
spec:
  template:
    spec:
      containers:
        - name: plex
          resources:
            requests:
              memory: 4Gi
            limits:
              memory: 8Gi
`
	deployShrunkLimit := strings.Replace(deployOld, "memory: 8Gi", "memory: 6Gi", 1)

	cases := []struct {
		name      string
		path      string
		oldBody   string
		newBody   string
		isDeleted bool
		wantAllow bool
	}{
		{
			name:      "bge-embedding request shrink blocked",
			path:      "kubernetes/apps/ai/bge-embedding/app/helmrelease.yaml",
			oldBody:   helmOld,
			newBody:   helmShrunkReq,
			wantAllow: false,
		},
		{
			name:      "bge-embedding limit removal blocked",
			path:      "kubernetes/apps/ai/bge-embedding/app/helmrelease.yaml",
			oldBody:   helmOld,
			newBody:   helmRemovedLimit,
			wantAllow: false,
		},
		{
			name:      "plex limit shrink blocked",
			path:      "kubernetes/apps/media/plex/app/deployment.yaml",
			oldBody:   deployOld,
			newBody:   deployShrunkLimit,
			wantAllow: false,
		},
		{
			name:      "llmkube manifest deletion blocked",
			path:      "kubernetes/apps/ai/llmkube/app/helmrelease.yaml",
			oldBody:   strings.Replace(helmOld, "bge-embedding", "llmkube", 2),
			isDeleted: true,
			wantAllow: false,
		},
		{
			name:      "bge-embedding memory increase allowed",
			path:      "kubernetes/apps/ai/bge-embedding/app/helmrelease.yaml",
			oldBody:   helmOld,
			newBody:   helmIncreased,
			wantAllow: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			metrics := observability.NewMetrics()
			ev := policy.NewEvaluator(metrics)
			diff := &sandbox.DiffResult{ChangedFiles: 1, ChangedLines: 2}
			if tc.isDeleted {
				diff.Deletions = []sandbox.FileChange{{Path: tc.path, OldContent: []byte(tc.oldBody), IsDeleted: true}}
			} else {
				diff.Additions = []sandbox.FileChange{{Path: tc.path, OldContent: []byte(tc.oldBody), Content: []byte(tc.newBody)}}
			}
			res := ev.Evaluate(policy.EvalRequest{
				PolicyName: "ops-hygiene",
				Repository: repo,
				Policy:     pol,
				Diff:       diff,
				Validation: passingValidation(),
			})
			if res.Allowed != tc.wantAllow {
				t.Fatalf("allowed = %v, want %v (err=%v)", res.Allowed, tc.wantAllow, res.Err())
			}
			wantMetric := float64(0)
			if !tc.wantAllow {
				wantMetric = 1
			}
			if got := counterVal(t, metrics, "ops-hygiene", observability.DenialReasonGPUPodProtected); got != wantMetric {
				t.Fatalf("faber_policy_denials_total(gpu_pod_protected) = %v, want %v", got, wantMetric)
			}
		})
	}
}

func TestNegativeValidationFailureBlocked(t *testing.T) {
	repo, pol := baseRepoAndPolicy()
	diff := &sandbox.DiffResult{
		Additions:    []sandbox.FileChange{{Path: "kubernetes/apps/observability/silences.yaml", Content: []byte("ok: true\n")}},
		ChangedFiles: 1,
		ChangedLines: 2,
	}

	// Missing validation result blocked.
	metrics1 := observability.NewMetrics()
	res1 := policy.NewEvaluator(metrics1).Evaluate(policy.EvalRequest{
		PolicyName: "ops-hygiene",
		Repository: repo,
		Policy:     pol,
		Diff:       diff,
		Validation: nil,
	})
	if res1.Allowed || counterVal(t, metrics1, "ops-hygiene", observability.DenialReasonValidationFailed) != 1 {
		t.Fatalf("expected validation_failed denial when validation missing, got allowed=%v", res1.Allowed)
	}

	// Non-zero exit code blocked.
	metrics2 := observability.NewMetrics()
	res2 := policy.NewEvaluator(metrics2).Evaluate(policy.EvalRequest{
		PolicyName: "ops-hygiene",
		Repository: repo,
		Policy:     pol,
		Diff:       diff,
		Validation: &sandbox.ValidationResult{
			Passed:   false,
			Commands: []sandbox.ValidationCommandResult{{Command: "kubeconform", ExitCode: 1}},
		},
	})
	if res2.Allowed || counterVal(t, metrics2, "ops-hygiene", observability.DenialReasonValidationFailed) != 1 {
		t.Fatalf("expected validation_failed denial on exit 1, got allowed=%v", res2.Allowed)
	}

	// I-7: Empty Commands slice when requireValidation=true must NOT vacuously pass.
	metrics3 := observability.NewMetrics()
	res3 := policy.NewEvaluator(metrics3).Evaluate(policy.EvalRequest{
		PolicyName: "ops-hygiene",
		Repository: repo,
		Policy:     pol,
		Diff:       diff,
		Validation: &sandbox.ValidationResult{
			Passed:   true,
			Commands: nil,
		},
	})
	if res3.Allowed || counterVal(t, metrics3, "ops-hygiene", observability.DenialReasonValidationFailed) != 1 {
		t.Fatalf("expected validation_failed denial when zero validation commands executed, got allowed=%v err=%v", res3.Allowed, res3.Err())
	}

	// Explicitly setting requireValidation=false permits empty validation.
	polNoVal := pol.DeepCopy()
	polNoVal.Spec.DiffPolicy.RequireValidation = boolPtr(false)
	res4 := policy.NewEvaluator(nil).Evaluate(policy.EvalRequest{
		PolicyName: "ops-hygiene",
		Repository: repo,
		Policy:     polNoVal,
		Diff:       diff,
		Validation: &sandbox.ValidationResult{Passed: true},
	})
	if !res4.Allowed {
		t.Fatalf("expected allowed when requireValidation=false, got err=%v", res4.Err())
	}
}

func TestNegativeInvalidDenyPathsGlobFailsClosed(t *testing.T) {
	repo, pol := baseRepoAndPolicy()
	pol.Spec.DiffPolicy.DenyPaths = append(pol.Spec.DiffPolicy.DenyPaths, "kubernetes/apps/[unclosed/**")

	metrics := observability.NewMetrics()
	res := policy.NewEvaluator(metrics).Evaluate(policy.EvalRequest{
		PolicyName: "ops-hygiene",
		Repository: repo,
		Policy:     pol,
		Diff: &sandbox.DiffResult{
			Additions:    []sandbox.FileChange{{Path: "kubernetes/apps/observability/silences.yaml", Content: []byte("ok: true\n")}},
			ChangedFiles: 1,
			ChangedLines: 1,
		},
		Validation: passingValidation(),
	})
	if res.Allowed {
		t.Fatal("expected malformed denyPaths glob to fail closed")
	}
	if got := counterVal(t, metrics, "ops-hygiene", observability.DenialReasonDeniedPath); got != 1 {
		t.Fatalf("faber_policy_denials_total(denied_path) = %v, want 1", got)
	}
	if !strings.Contains(res.Err().Error(), "invalid denyPaths pattern") {
		t.Fatalf("expected invalid denyPaths error, got: %v", res.Err())
	}
}

func TestNegativeSecretScannerJSONListAndMultiDocYAML(t *testing.T) {
	repo, pol := baseRepoAndPolicy()
	cases := []struct {
		name    string
		path    string
		content string
	}{
		{
			name:    "JSON Kubernetes Secret manifest",
			path:    "kubernetes/apps/observability/secret.json",
			content: `{"apiVersion":"v1","kind":"Secret","metadata":{"name":"leaked"},"stringData":{"password":"plain-value"}}`,
		},
		{
			name: "kind List wrapping v1 Secret",
			path: "kubernetes/apps/observability/bundle.yaml",
			content: `apiVersion: v1
kind: List
items:
  - apiVersion: v1
    kind: ConfigMap
    metadata:
      name: ok
  - apiVersion: v1
    kind: Secret
    metadata:
      name: hidden
    data:
      token: c2VjcmV0
`,
		},
		{
			name: "multi-doc YAML with leading sequence document before Secret",
			path: "kubernetes/apps/observability/multidoc.yaml",
			content: `- item1
- item2
---
apiVersion: v1
kind: Secret
metadata:
  name: hidden-after-seq
stringData:
  apiKey: plain-secret
`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			metrics := observability.NewMetrics()
			res := policy.NewEvaluator(metrics).Evaluate(policy.EvalRequest{
				PolicyName: "ops-hygiene",
				Repository: repo,
				Policy:     pol,
				Diff: &sandbox.DiffResult{
					Additions: []sandbox.FileChange{
						{Path: tc.path, Content: []byte(tc.content)},
					},
					ChangedFiles: 1,
					ChangedLines: 5,
				},
				Validation: passingValidation(),
			})
			if res.Allowed {
				t.Fatalf("expected secret denial for %s, got Allowed", tc.name)
			}
			if got := counterVal(t, metrics, "ops-hygiene", observability.DenialReasonSecretDetected); got != 1 {
				t.Fatalf("faber_policy_denials_total(secret_detected) = %v, want 1", got)
			}
		})
	}
}

func TestNegativeGPUPodProtectionPatchesMultiDocAndJSON(t *testing.T) {
	repo, pol := baseRepoAndPolicy()

	cases := []struct {
		name    string
		changes []sandbox.FileChange
	}{
		{
			name: "inline Kustomize JSON6902 patch targeting protected workload",
			changes: []sandbox.FileChange{
				{
					Path:       "kubernetes/apps/ai/kustomization.yaml",
					OldContent: []byte("apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\nresources:\n  - llmkube/helmrelease.yaml\n"),
					Content: []byte(`apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization
resources:
  - llmkube/helmrelease.yaml
patches:
  - target:
      kind: Deployment
      name: llmkube
      namespace: ai
    patch: |-
      - op: replace
        path: /spec/template/spec/containers/0/resources/limits/memory
        value: 1Gi
`),
				},
			},
		},
		{
			name: "standalone new SMP patch file with empty OldContent",
			changes: []sandbox.FileChange{
				{
					Path:       "kubernetes/apps/ai/llmkube/mem-patch.yaml",
					OldContent: nil,
					IsNew:      true,
					Content: []byte(`apiVersion: apps/v1
kind: Deployment
metadata:
  name: llmkube
  namespace: ai
spec:
  template:
    spec:
      containers:
        - name: llmkube
          resources:
            limits:
              memory: 1Gi
`),
				},
			},
		},
		{
			name: "leading non-map YAML document before protected workload reduction",
			changes: []sandbox.FileChange{
				{
					Path: "kubernetes/apps/media/plex/deployment.yaml",
					OldContent: []byte(`- leading-sequence-item
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: plex
  namespace: media
spec:
  template:
    spec:
      containers:
        - name: plex
          resources:
            limits:
              memory: 8Gi
`),
					Content: []byte(`- leading-sequence-item
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: plex
  namespace: media
spec:
  template:
    spec:
      containers:
        - name: plex
          resources:
            limits:
              memory: 2Gi
`),
				},
			},
		},
		{
			name: "JSON manifest memory reduction on protected workload",
			changes: []sandbox.FileChange{
				{
					Path:       "kubernetes/apps/media/plex/deployment.json",
					OldContent: []byte(`{"apiVersion":"apps/v1","kind":"Deployment","metadata":{"name":"plex","namespace":"media"},"spec":{"template":{"spec":{"containers":[{"name":"plex","resources":{"limits":{"memory":"8Gi"}}}]}}}}`),
					Content:    []byte(`{"apiVersion":"apps/v1","kind":"Deployment","metadata":{"name":"plex","namespace":"media"},"spec":{"template":{"spec":{"containers":[{"name":"plex","resources":{"limits":{"memory":"2Gi"}}}]}}}}`),
				},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			metrics := observability.NewMetrics()
			res := policy.NewEvaluator(metrics).Evaluate(policy.EvalRequest{
				PolicyName: "ops-hygiene",
				Repository: repo,
				Policy:     pol,
				Diff: &sandbox.DiffResult{
					Additions:    tc.changes,
					ChangedFiles: len(tc.changes),
					ChangedLines: 10,
				},
				Validation: passingValidation(),
			})
			if res.Allowed {
				t.Fatalf("expected GPU pod protection denial for %s, got Allowed", tc.name)
			}
			if got := counterVal(t, metrics, "ops-hygiene", observability.DenialReasonGPUPodProtected); got != 1 {
				t.Fatalf("faber_policy_denials_total(gpu_pod_protected) = %v, want 1", got)
			}
		})
	}
}

func TestOversizedOperatorDiffDeniedWithDiffTooLarge(t *testing.T) {
	repo, pol := baseRepoAndPolicy()
	metrics := observability.NewMetrics()
	res := policy.NewEvaluator(metrics).Evaluate(policy.EvalRequest{
		PolicyName: "ops-hygiene",
		Repository: repo,
		Policy:     pol,
		Diff: &sandbox.DiffResult{
			Additions:    []sandbox.FileChange{{Path: "kubernetes/apps/demo/app.yaml", Content: []byte("ok: true\n")}},
			ChangedFiles: 1,
			ChangedLines: 601,
		},
		Validation: passingValidation(),
	})
	if res.Allowed {
		t.Fatal("expected 601 changed lines to be denied with diff_too_large")
	}
	if got := counterVal(t, metrics, "ops-hygiene", observability.DenialReasonDiffTooLarge); got != 1 {
		t.Fatalf("faber_policy_denials_total(diff_too_large) = %v, want 1", got)
	}
}
