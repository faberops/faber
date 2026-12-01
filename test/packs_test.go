package test

import (
	"bytes"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/robfig/cron/v3"
	"go.yaml.in/yaml/v3"
	rbacv1 "k8s.io/api/rbac/v1"
	sigsyaml "sigs.k8s.io/yaml"

	faberv1alpha1 "github.com/faberops/faber/api/v1alpha1"
	"github.com/faberops/faber/internal/engine/schema"
	"github.com/faberops/faber/internal/operator/trigger"
)

func splitYAMLDocuments(raw []byte) ([][]byte, error) {
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	var docs [][]byte
	for {
		var node yaml.Node
		err := dec.Decode(&node)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		if node.Kind == 0 || (node.Kind == yaml.DocumentNode && len(node.Content) == 0) {
			continue
		}
		encoded, err := yaml.Marshal(&node)
		if err != nil {
			return nil, err
		}
		docs = append(docs, encoded)
	}
	return docs, nil
}

func TestAllExamplePacksValidCRDAndCEL(t *testing.T) {
	t.Parallel()

	packsDir := filepath.Join("..", "examples", "packs")
	celEval, err := trigger.NewCELEvaluator()
	if err != nil {
		t.Fatalf("NewCELEvaluator: %v", err)
	}

	var yamlFiles []string
	if err := filepath.WalkDir(packsDir, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if !d.IsDir() && (strings.HasSuffix(d.Name(), ".yaml") || strings.HasSuffix(d.Name(), ".yml")) {
			yamlFiles = append(yamlFiles, p)
		}
		return nil
	}); err != nil {
		t.Fatalf("WalkDir(%s): %v", packsDir, err)
	}

	if len(yamlFiles) < 8 {
		t.Fatalf("expected at least 8 pack YAML files under %s, got %d: %v", packsDir, len(yamlFiles), yamlFiles)
	}

	policiesValidated := 0
	rbacDocsValidated := 0

	for _, filePath := range yamlFiles {
		raw, err := os.ReadFile(filePath)
		if err != nil {
			t.Fatalf("read %s: %v", filePath, err)
		}
		if strings.Contains(string(raw), "faber.home-operations.com") {
			t.Fatalf("%s references forbidden domain faber.home-operations.com", filePath)
		}

		docs, err := splitYAMLDocuments(raw)
		if err != nil {
			t.Fatalf("split YAML %s: %v", filePath, err)
		}
		if len(docs) == 0 {
			t.Fatalf("%s contains no YAML documents", filePath)
		}

		for docIdx, docBytes := range docs {
			var header struct {
				APIVersion string `json:"apiVersion"`
				Kind       string `json:"kind"`
			}
			if err := sigsyaml.Unmarshal(docBytes, &header); err != nil {
				t.Fatalf("%s doc[%d] decode header: %v", filePath, docIdx, err)
			}

			switch {
			case header.APIVersion == faberv1alpha1.GroupVersion.String() && header.Kind == "MaintenancePolicy":
				var pol faberv1alpha1.MaintenancePolicy
				if err := sigsyaml.UnmarshalStrict(docBytes, &pol); err != nil {
					t.Fatalf("%s doc[%d] strict decode MaintenancePolicy: %v", filePath, docIdx, err)
				}
				validateMaintenancePolicyPack(t, filePath, &pol, celEval)
				policiesValidated++

			case header.APIVersion == "rbac.authorization.k8s.io/v1" && header.Kind == "ClusterRole":
				var role rbacv1.ClusterRole
				if err := sigsyaml.UnmarshalStrict(docBytes, &role); err != nil {
					t.Fatalf("%s doc[%d] strict decode ClusterRole: %v", filePath, docIdx, err)
				}
				for _, rule := range role.Rules {
					for _, verb := range rule.Verbs {
						if verb != "get" && verb != "list" && verb != "watch" {
							t.Fatalf("%s ClusterRole grants non-readonly verb %q", filePath, verb)
						}
					}
					for _, res := range rule.Resources {
						if strings.EqualFold(res, "secrets") || strings.EqualFold(res, "secret") {
							t.Fatalf("%s ClusterRole must never grant access to secrets", filePath)
						}
					}
				}
				rbacDocsValidated++

			case header.APIVersion == "rbac.authorization.k8s.io/v1" && header.Kind == "ClusterRoleBinding":
				var binding rbacv1.ClusterRoleBinding
				if err := sigsyaml.UnmarshalStrict(docBytes, &binding); err != nil {
					t.Fatalf("%s doc[%d] strict decode ClusterRoleBinding: %v", filePath, docIdx, err)
				}
				if binding.RoleRef.Name == "" || len(binding.Subjects) == 0 {
					t.Fatalf("%s ClusterRoleBinding missing roleRef or subjects", filePath)
				}
				rbacDocsValidated++

			default:
				t.Fatalf("%s doc[%d] unexpected resource %s %s", filePath, docIdx, header.APIVersion, header.Kind)
			}
		}
	}

	if policiesValidated < 7 {
		t.Fatalf("expected at least 7 MaintenancePolicy packs validated, got %d", policiesValidated)
	}
	if rbacDocsValidated < 2 {
		t.Fatalf("expected at least 2 Argo CD RBAC docs validated, got %d", rbacDocsValidated)
	}
}

func validateMaintenancePolicyPack(t *testing.T, path string, pol *faberv1alpha1.MaintenancePolicy, celEval *trigger.CELEvaluator) {
	t.Helper()

	if strings.TrimSpace(pol.Name) == "" {
		t.Fatalf("%s missing metadata.name", path)
	}
	if !pol.Spec.Suspended {
		t.Fatalf("%s must default to spec.suspended: true", path)
	}
	if strings.TrimSpace(pol.Spec.RepositoryRef.Name) == "" {
		t.Fatalf("%s missing spec.repositoryRef.name", path)
	}
	if strings.TrimSpace(pol.Spec.Model.Primary) == "" {
		t.Fatalf("%s missing spec.model.primary", path)
	}
	if strings.TrimSpace(pol.Spec.SystemPrompt) == "" {
		t.Fatalf("%s missing spec.systemPrompt", path)
	}
	if pol.Spec.Policy.MaxQueuedRuns < 0 {
		t.Fatalf("%s policy.maxQueuedRuns must be non-negative", path)
	}
	if err := celEval.ValidateDedupeKey(pol.Spec.Policy.DedupeKey); err != nil {
		t.Fatalf("%s invalid policy.dedupeKey CEL: %v", path, err)
	}
	if pol.Spec.InputSchema != nil && len(pol.Spec.InputSchema.Raw) > 0 {
		if _, err := schema.Compile(pol.Spec.InputSchema.Raw); err != nil {
			t.Fatalf("%s invalid inputSchema: %v", path, err)
		}
	}
	if pol.Spec.OutputSchema != nil && len(pol.Spec.OutputSchema.Raw) > 0 {
		if _, err := schema.Compile(pol.Spec.OutputSchema.Raw); err != nil {
			t.Fatalf("%s invalid outputSchema: %v", path, err)
		}
	}
	if len(pol.Spec.Triggers) == 0 {
		t.Fatalf("%s must declare at least one trigger", path)
	}

	for i, trig := range pol.Spec.Triggers {
		if trig.Cron != nil {
			if _, err := cron.ParseStandard(trig.Cron.Schedule); err != nil {
				t.Fatalf("%s triggers[%d].cron invalid schedule: %v", path, i, err)
			}
			if trig.Cron.TimeZone != "" {
				if _, err := time.LoadLocation(trig.Cron.TimeZone); err != nil {
					t.Fatalf("%s triggers[%d].cron invalid timeZone %q: %v", path, i, trig.Cron.TimeZone, err)
				}
			}
		}
		if trig.Webhook != nil {
			if strings.TrimSpace(trig.Webhook.Path) == "" {
				t.Fatalf("%s triggers[%d].webhook missing path", path, i)
			}
			if err := celEval.ValidateMatch(trig.Webhook.Match); err != nil {
				t.Fatalf("%s triggers[%d].webhook.match invalid CEL: %v", path, i, err)
			}
			if err := celEval.ValidateInput(trig.Webhook.Input); err != nil {
				t.Fatalf("%s triggers[%d].webhook.input invalid CEL: %v", path, i, err)
			}
		}
		if trig.Kubernetes != nil {
			if err := trigger.ValidateKubernetesTrigger(trig.Kubernetes, nil, celEval); err != nil {
				t.Fatalf("%s triggers[%d].kubernetes invalid: %v", path, i, err)
			}
		}
	}

	for i, scope := range pol.Spec.Tools.Kubernetes {
		for _, res := range scope.Resources {
			if strings.EqualFold(res, "secrets") || strings.EqualFold(res, "secret") {
				t.Fatalf("%s tools.kubernetes[%d] must never grant access to secrets", path, i)
			}
		}
	}
	if pol.Spec.Tools.Sandbox != nil {
		for i, profile := range pol.Spec.Tools.Sandbox.ValidationProfiles {
			if !profile.IsValid() {
				t.Fatalf("%s tools.sandbox.validationProfiles[%d] %q is invalid", path, i, profile)
			}
		}
	}

	for i, route := range pol.Spec.Routes {
		if err := celEval.ValidateRouteWhen(route.When); err != nil {
			t.Fatalf("%s routes[%d].when invalid CEL: %v", path, i, err)
		}
	}
}

func TestFluxFailureFixerCELRejectsTransientCascadeReasons(t *testing.T) {
	t.Parallel()

	celEval, err := trigger.NewCELEvaluator()
	if err != nil {
		t.Fatalf("NewCELEvaluator: %v", err)
	}

	deployBytes, err := os.ReadFile(filepath.Join("..", "deploy", "home-ops", "faber", "policies", "flux-failure-fixer.yaml"))
	if err != nil {
		t.Fatalf("read deploy flux-failure-fixer.yaml: %v", err)
	}
	sampleBytes, err := os.ReadFile(filepath.Join("..", "config", "samples", "flux-failure-fixer-policy.yaml"))
	if err != nil {
		t.Fatalf("read sample flux-failure-fixer-policy.yaml: %v", err)
	}
	if !bytes.Equal(deployBytes, sampleBytes) {
		t.Fatal("deploy/home-ops/faber/policies/flux-failure-fixer.yaml and config/samples/flux-failure-fixer-policy.yaml must match")
	}

	packBytes, err := os.ReadFile(filepath.Join("..", "examples", "packs", "flux", "flux-failure-fixer.yaml"))
	if err != nil {
		t.Fatalf("read pack flux-failure-fixer.yaml: %v", err)
	}

	for name, raw := range map[string][]byte{
		"deploy": deployBytes,
		"pack":   packBytes,
	} {
		var pol faberv1alpha1.MaintenancePolicy
		if err := sigsyaml.UnmarshalStrict(raw, &pol); err != nil {
			t.Fatalf("%s unmarshal flux-failure-fixer: %v", name, err)
		}
		if pol.Spec.Policy.MaxQueuedRuns != 5 {
			t.Fatalf("%s spec.policy.maxQueuedRuns = %d, want 5", name, pol.Spec.Policy.MaxQueuedRuns)
		}
		if len(pol.Spec.Triggers) != 2 {
			t.Fatalf("%s expected 2 triggers (Kustomization, HelmRelease), got %d", name, len(pol.Spec.Triggers))
		}

		for _, trig := range pol.Spec.Triggers {
			matchExpr := trig.Kubernetes.Match

			rejectedReasons := []string{
				"DependencyNotReady",
				"Progressing",
				"ProgressingWithRetry",
				"SourceNotReady",
				"WaitingForRevision",
			}
			for _, reason := range rejectedReasons {
				ev := map[string]any{
					"type": "Modified",
					"object": map[string]any{
						"status": map[string]any{
							"conditions": []any{
								map[string]any{
									"type":   "Ready",
									"status": "False",
									"reason": reason,
								},
							},
						},
					},
				}
				matched, evalErr := celEval.EvalMatch(matchExpr, ev, nil)
				if evalErr != nil {
					t.Fatalf("%s/%s eval transient reason %q: %v", name, trig.Name, reason, evalErr)
				}
				if matched {
					t.Fatalf("%s/%s matched transient reason %q, want false", name, trig.Name, reason)
				}
			}

			acceptedReasons := []string{
				"ReconciliationFailed",
				"BuildFailed",
				"InstallFailed",
				"UpgradeFailed",
			}
			for _, reason := range acceptedReasons {
				ev := map[string]any{
					"type": "Modified",
					"object": map[string]any{
						"status": map[string]any{
							"conditions": []any{
								map[string]any{
									"type":   "Ready",
									"status": "False",
									"reason": reason,
								},
							},
						},
					},
				}
				matched, evalErr := celEval.EvalMatch(matchExpr, ev, nil)
				if evalErr != nil {
					t.Fatalf("%s/%s eval real failure reason %q: %v", name, trig.Name, reason, evalErr)
				}
				if !matched {
					t.Fatalf("%s/%s did not match real failure reason %q, want true", name, trig.Name, reason)
				}
			}
		}
	}
}

func TestArgoCDSyncFixerCELMatchesFailuresAndExcludesProgressing(t *testing.T) {
	t.Parallel()

	celEval, err := trigger.NewCELEvaluator()
	if err != nil {
		t.Fatalf("NewCELEvaluator: %v", err)
	}

	raw, err := os.ReadFile(filepath.Join("..", "examples", "packs", "argocd", "argocd-sync-fixer.yaml"))
	if err != nil {
		t.Fatalf("read argocd-sync-fixer.yaml: %v", err)
	}
	var pol faberv1alpha1.MaintenancePolicy
	if err := sigsyaml.UnmarshalStrict(raw, &pol); err != nil {
		t.Fatalf("unmarshal argocd-sync-fixer.yaml: %v", err)
	}
	matchExpr := pol.Spec.Triggers[0].Kubernetes.Match

	cases := []struct {
		name   string
		status map[string]any
		want   bool
	}{
		{
			name: "healthy and synced",
			status: map[string]any{
				"health":         map[string]any{"status": "Healthy"},
				"sync":           map[string]any{"status": "Synced"},
				"operationState": map[string]any{"phase": "Succeeded"},
			},
			want: false,
		},
		{
			name: "progressing health excluded",
			status: map[string]any{
				"health":         map[string]any{"status": "Progressing"},
				"operationState": map[string]any{"phase": "Failed"},
			},
			want: false,
		},
		{
			name: "running operation excluded",
			status: map[string]any{
				"health":         map[string]any{"status": "Degraded"},
				"operationState": map[string]any{"phase": "Running"},
			},
			want: false,
		},
		{
			name: "degraded health matched",
			status: map[string]any{
				"health":         map[string]any{"status": "Degraded"},
				"sync":           map[string]any{"status": "Synced"},
				"operationState": map[string]any{"phase": "Succeeded"},
			},
			want: true,
		},
		{
			name: "sync failed matched",
			status: map[string]any{
				"health":         map[string]any{"status": "Healthy"},
				"sync":           map[string]any{"status": "OutOfSync"},
				"operationState": map[string]any{"phase": "Failed"},
			},
			want: true,
		},
		{
			name: "comparison error condition matched",
			status: map[string]any{
				"health": map[string]any{"status": "Healthy"},
				"conditions": []any{
					map[string]any{"type": "ComparisonError", "message": "manifest generation error"},
				},
			},
			want: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ev := map[string]any{
				"type": "Modified",
				"object": map[string]any{
					"status": tc.status,
				},
			}
			got, evalErr := celEval.EvalMatch(matchExpr, ev, nil)
			if evalErr != nil {
				t.Fatalf("EvalMatch: %v", evalErr)
			}
			if got != tc.want {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
}
