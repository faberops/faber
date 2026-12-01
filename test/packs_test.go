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

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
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

	playbooksValidated := 0
	automationsValidated := 0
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
			case header.APIVersion == faberv1beta1.GroupVersion.String() && header.Kind == "Playbook":
				var pb faberv1beta1.Playbook
				if err := sigsyaml.UnmarshalStrict(docBytes, &pb); err != nil {
					t.Fatalf("%s doc[%d] strict decode Playbook: %v", filePath, docIdx, err)
				}
				validatePlaybookPack(t, filePath, &pb, celEval)
				playbooksValidated++

			case header.APIVersion == faberv1beta1.GroupVersion.String() && header.Kind == "Automation":
				var auto faberv1beta1.Automation
				if err := sigsyaml.UnmarshalStrict(docBytes, &auto); err != nil {
					t.Fatalf("%s doc[%d] strict decode Automation: %v", filePath, docIdx, err)
				}
				validateAutomationPack(t, filePath, &auto, celEval)
				automationsValidated++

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

	if playbooksValidated < 7 {
		t.Fatalf("expected at least 7 Playbook packs validated, got %d", playbooksValidated)
	}
	if automationsValidated < 7 {
		t.Fatalf("expected at least 7 Automation packs validated, got %d", automationsValidated)
	}
	if rbacDocsValidated < 2 {
		t.Fatalf("expected at least 2 Argo CD RBAC docs validated, got %d", rbacDocsValidated)
	}
}

func validatePlaybookPack(t *testing.T, path string, pb *faberv1beta1.Playbook, celEval *trigger.CELEvaluator) {
	t.Helper()

	if strings.TrimSpace(pb.Name) == "" {
		t.Fatalf("%s missing metadata.name", path)
	}
	if strings.TrimSpace(pb.Spec.Prompt) == "" {
		t.Fatalf("%s missing spec.prompt", path)
	}
	if pb.Spec.InputSchema != nil && len(pb.Spec.InputSchema.Raw) > 0 {
		if _, err := schema.Compile(pb.Spec.InputSchema.Raw); err != nil {
			t.Fatalf("%s invalid inputSchema: %v", path, err)
		}
	}
	if pb.Spec.OutputSchema != nil && len(pb.Spec.OutputSchema.Raw) > 0 {
		if _, err := schema.Compile(pb.Spec.OutputSchema.Raw); err != nil {
			t.Fatalf("%s invalid outputSchema: %v", path, err)
		}
	}
	if len(pb.Spec.Triggers) == 0 {
		t.Fatalf("%s must declare at least one trigger", path)
	}

	for i, trig := range pb.Spec.Triggers {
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

	if pb.Spec.Requires != nil {
		for i, scope := range pb.Spec.Requires.K8sReadScopes {
			for _, res := range scope.Resources {
				if strings.EqualFold(res, "secrets") || strings.EqualFold(res, "secret") {
					t.Fatalf("%s requires.k8sReadScopes[%d] must never grant access to secrets", path, i)
				}
			}
		}
		if pb.Spec.Requires.Validator != nil {
			for i, profile := range pb.Spec.Requires.Validator.Profiles {
				switch profile {
				case faberv1beta1.ValidatorProfileKubeconform,
					faberv1beta1.ValidatorProfileHelmTemplate,
					faberv1beta1.ValidatorProfileKustomizeBuild,
					faberv1beta1.ValidatorProfileKyverno,
					faberv1beta1.ValidatorProfileConftest:
				default:
					t.Fatalf("%s requires.validator.profiles[%d] %q is invalid", path, i, profile)
				}
			}
		}
	}

	for i, route := range pb.Spec.Routes {
		if err := celEval.ValidateRouteWhen(route.When); err != nil {
			t.Fatalf("%s routes[%d].when invalid CEL: %v", path, i, err)
		}
	}
}

func validateAutomationPack(t *testing.T, path string, auto *faberv1beta1.Automation, celEval *trigger.CELEvaluator) {
	t.Helper()

	if strings.TrimSpace(auto.Name) == "" {
		t.Fatalf("%s Automation missing metadata.name", path)
	}
	if auto.Spec.PlaybookRef == nil && (auto.Spec.Playbook == nil || auto.Spec.Playbook.OCI == "") {
		t.Fatalf("%s Automation missing playbookRef or playbook.oci", path)
	}
	if auto.Spec.Overrides != nil && auto.Spec.Overrides.DedupeKey != "" {
		if err := celEval.ValidateDedupeKey(auto.Spec.Overrides.DedupeKey); err != nil {
			t.Fatalf("%s invalid overrides.dedupeKey CEL: %v", path, err)
		}
	}
}

func loadPlaybookFromMultiDoc(t *testing.T, raw []byte) *faberv1beta1.Playbook {
	t.Helper()
	docs, err := splitYAMLDocuments(raw)
	if err != nil {
		t.Fatalf("splitYAMLDocuments: %v", err)
	}
	for _, doc := range docs {
		var hdr struct {
			Kind string `json:"kind"`
		}
		if err := sigsyaml.Unmarshal(doc, &hdr); err != nil {
			t.Fatalf("unmarshal header: %v", err)
		}
		if hdr.Kind == "Playbook" {
			var pb faberv1beta1.Playbook
			if err := sigsyaml.UnmarshalStrict(doc, &pb); err != nil {
				t.Fatalf("unmarshal Playbook: %v", err)
			}
			return &pb
		}
	}
	t.Fatal("no Playbook document found")
	return nil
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
		pb := loadPlaybookFromMultiDoc(t, raw)
		if len(pb.Spec.Triggers) != 2 {
			t.Fatalf("%s expected 2 triggers (Kustomization, HelmRelease), got %d", name, len(pb.Spec.Triggers))
		}

		for _, trig := range pb.Spec.Triggers {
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
	pb := loadPlaybookFromMultiDoc(t, raw)
	matchExpr := pb.Spec.Triggers[0].Kubernetes.Match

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
