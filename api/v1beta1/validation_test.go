package v1beta1

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"
	apiextensionsinternal "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	crdvalidation "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/validation"
	structuralschema "k8s.io/apiextensions-apiserver/pkg/apiserver/schema"
	celvalidator "k8s.io/apiextensions-apiserver/pkg/apiserver/schema/cel"
	schemadefaulting "k8s.io/apiextensions-apiserver/pkg/apiserver/schema/defaulting"
	apiservervalidation "k8s.io/apiextensions-apiserver/pkg/apiserver/validation"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	celconfig "k8s.io/apiserver/pkg/apis/cel"
	sigsyaml "sigs.k8s.io/yaml"
)

type compiledV1Beta1CRDValidator struct {
	crd             apiextensionsv1.CustomResourceDefinition
	schemaValidator apiservervalidation.SchemaValidator
	structural      *structuralschema.Structural
	celValidator    *celvalidator.Validator
}

func (v *compiledV1Beta1CRDValidator) validate(ctx context.Context, obj, oldObj map[string]any) []string {
	defaulted := runtime.DeepCopyJSON(obj)
	schemadefaulting.Default(defaulted, v.structural)

	var errs []string
	for _, ferr := range apiservervalidation.ValidateCustomResource(nil, defaulted, v.schemaValidator) {
		errs = append(errs, ferr.Error())
	}
	if v.celValidator != nil {
		var defaultedOld map[string]any
		if oldObj != nil {
			defaultedOld = runtime.DeepCopyJSON(oldObj)
			schemadefaulting.Default(defaultedOld, v.structural)
		}
		celErrs, _ := v.celValidator.Validate(ctx, nil, v.structural, defaulted, defaultedOld, celconfig.RuntimeCELCostBudget)
		for _, ferr := range celErrs {
			errs = append(errs, ferr.Error())
		}
	}
	return errs
}

func loadV1Beta1CRDValidators(t *testing.T) map[string]*compiledV1Beta1CRDValidator {
	t.Helper()

	crdDir := filepath.Join("..", "..", "config", "crd", "bases")
	entries, err := os.ReadDir(crdDir)
	if err != nil {
		t.Fatalf("read config/crd/bases: %v", err)
	}

	validators := make(map[string]*compiledV1Beta1CRDValidator, 7)
	for _, entry := range entries {
		if entry.IsDir() || (!strings.HasSuffix(entry.Name(), ".yaml") && !strings.HasSuffix(entry.Name(), ".yml")) {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(crdDir, entry.Name()))
		if err != nil {
			t.Fatalf("read CRD %s: %v", entry.Name(), err)
		}
		var v1CRD apiextensionsv1.CustomResourceDefinition
		if err := sigsyaml.Unmarshal(raw, &v1CRD); err != nil {
			t.Fatalf("unmarshal CRD %s: %v", entry.Name(), err)
		}
		apiextensionsv1.SetObjectDefaults_CustomResourceDefinition(&v1CRD)

		var internalCRD apiextensionsinternal.CustomResourceDefinition
		if err := apiextensionsv1.Convert_v1_CustomResourceDefinition_To_apiextensions_CustomResourceDefinition(&v1CRD, &internalCRD, nil); err != nil {
			t.Fatalf("convert CRD %s: %v", entry.Name(), err)
		}

		var v1beta1Schema *apiextensionsinternal.JSONSchemaProps
		hasV1Beta1 := false
		for i := range internalCRD.Spec.Versions {
			if internalCRD.Spec.Versions[i].Name == GroupVersion.Version {
				hasV1Beta1 = true
				if internalCRD.Spec.Versions[i].Schema != nil {
					v1beta1Schema = internalCRD.Spec.Versions[i].Schema.OpenAPIV3Schema
				}
				break
			}
		}
		if !hasV1Beta1 {
			continue
		}
		if v1beta1Schema == nil && internalCRD.Spec.Validation != nil {
			v1beta1Schema = internalCRD.Spec.Validation.OpenAPIV3Schema
		}
		if v1beta1Schema == nil {
			t.Fatalf("CRD %s missing v1beta1 OpenAPI schema", entry.Name())
		}

		if crdErrs := crdvalidation.ValidateCustomResourceDefinition(context.Background(), &internalCRD); len(crdErrs) > 0 {
			t.Fatalf("CRD %s failed API server admission/CEL cost validation: %v", entry.Name(), crdErrs.ToAggregate())
		}

		sv, _, err := apiservervalidation.NewSchemaValidator(v1beta1Schema)
		if err != nil {
			t.Fatalf("build OpenAPI validator for %s: %v", entry.Name(), err)
		}
		structural, err := structuralschema.NewStructural(v1beta1Schema)
		if err != nil {
			t.Fatalf("build structural schema for %s: %v", entry.Name(), err)
		}
		cv := celvalidator.NewValidator(structural, true, celconfig.PerCallLimit)
		validators[v1CRD.Spec.Names.Kind] = &compiledV1Beta1CRDValidator{
			crd:             v1CRD,
			schemaValidator: sv,
			structural:      structural,
			celValidator:    cv,
		}
	}
	return validators
}

func TestV1Beta1SevenCRDsAdmissionMetadataAndScheme(t *testing.T) {
	t.Parallel()

	scheme := runtime.NewScheme()
	if err := AddToScheme(scheme); err != nil {
		t.Fatalf("AddToScheme failed: %v", err)
	}

	validators := loadV1Beta1CRDValidators(t)
	expected := map[string]string{
		"Connector":     "fconn",
		"Repository":    "frepo",
		"Playbook":      "fpb",
		"Automation":    "fauto",
		"AutomationRun": "frun",
		"TrustPolicy":   "ftp",
		"TargetCluster": "ftc",
	}

	if len(validators) != len(expected) {
		t.Fatalf("expected %d v1beta1 CRDs, got %d", len(expected), len(validators))
	}

	for kind, wantShort := range expected {
		v, ok := validators[kind]
		if !ok {
			t.Fatalf("missing v1beta1 CRD for kind %s", kind)
		}
		if v.crd.Spec.Group != GroupVersion.Group {
			t.Errorf("%s group = %q, want %q", kind, v.crd.Spec.Group, GroupVersion.Group)
		}
		if v.crd.Spec.Scope != apiextensionsv1.NamespaceScoped {
			t.Errorf("%s scope = %q, want Namespaced", kind, v.crd.Spec.Scope)
		}
		foundShort := false
		for _, sn := range v.crd.Spec.Names.ShortNames {
			if sn == wantShort {
				foundShort = true
				break
			}
		}
		if !foundShort {
			t.Errorf("%s shortNames %v missing %q", kind, v.crd.Spec.Names.ShortNames, wantShort)
		}
		foundCategory := false
		for _, cat := range v.crd.Spec.Names.Categories {
			if cat == "faber" {
				foundCategory = true
				break
			}
		}
		if !foundCategory {
			t.Errorf("%s categories %v missing faber", kind, v.crd.Spec.Names.Categories)
		}
		if _, err := scheme.New(GroupVersion.WithKind(kind)); err != nil {
			t.Errorf("scheme missing %s: %v", kind, err)
		}
	}
}

func TestConnectorCRDValidation(t *testing.T) {
	t.Parallel()

	v := loadV1Beta1CRDValidators(t)["Connector"]
	ctx := context.Background()

	allTypes := []ConnectorType{
		ConnectorTypeLLM,
		ConnectorTypePrometheus,
		ConnectorTypeLoki,
		ConnectorTypeVictoriaLogs,
		ConnectorTypeAlertmanager,
		ConnectorTypeGrafana,
		ConnectorTypePagerDuty,
		ConnectorTypeSlack,
		ConnectorTypeMatrix,
		ConnectorTypeWebhook,
		ConnectorTypeMCP,
		ConnectorTypeHubble,
		ConnectorTypeTetragon,
		ConnectorTypeOCI,
		ConnectorTypeDatasource,
	}

	for _, ct := range allTypes {
		if !ct.IsValid() {
			t.Fatalf("ConnectorType %q should be valid", ct)
		}
		url := "https://example.internal/api"
		if ct == ConnectorTypeHubble || ct == ConnectorTypeTetragon {
			url = "grpc://hubble-relay.kube-system.svc.cluster.local:80"
		}
		if ct == ConnectorTypeOCI {
			url = "oci://ghcr.io/faberops/catalog"
		}
		obj := map[string]any{
			"apiVersion": GroupVersion.String(),
			"kind":       "Connector",
			"metadata":   map[string]any{"name": "conn-" + string(ct), "namespace": "faber"},
			"spec": map[string]any{
				"type":         string(ct),
				"url":          url,
				"capabilities": []any{"read"},
				"default":      true,
				"config":       map[string]any{"protocol": "openai"},
			},
		}
		if errs := v.validate(ctx, obj, nil); len(errs) > 0 {
			t.Errorf("Connector type %q rejected unexpectedly: %v", ct, errs)
		}
	}

	badScheme := map[string]any{
		"apiVersion": GroupVersion.String(),
		"kind":       "Connector",
		"metadata":   map[string]any{"name": "bad-url", "namespace": "faber"},
		"spec": map[string]any{
			"type": "webhook",
			"url":  "ftp://invalid.example.com",
		},
	}
	if errs := v.validate(ctx, badScheme, nil); len(errs) == 0 {
		t.Fatal("expected Connector with ftp:// url to fail CEL validation")
	}

	badType := map[string]any{
		"apiVersion": GroupVersion.String(),
		"kind":       "Connector",
		"metadata":   map[string]any{"name": "bad-type", "namespace": "faber"},
		"spec": map[string]any{
			"type": "unsupported",
			"url":  "https://example.com",
		},
	}
	if errs := v.validate(ctx, badType, nil); len(errs) == 0 {
		t.Fatal("expected Connector with unsupported type to fail enum validation")
	}

	if caps := (ConnectorSpec{Type: ConnectorTypeMatrix}).EffectiveCapabilities(); len(caps) != 1 || caps[0] != ConnectorCapabilityNotify {
		t.Fatalf("EffectiveCapabilities(matrix) = %v, want [notify]", caps)
	}
	if caps := (ConnectorSpec{Type: ConnectorTypeDatasource}).EffectiveCapabilities(); len(caps) != 1 || caps[0] != ConnectorCapabilityRead {
		t.Fatalf("EffectiveCapabilities(datasource) = %v, want [read]", caps)
	}
}

func TestRepositoryCRDValidation(t *testing.T) {
	t.Parallel()

	v := loadV1Beta1CRDValidators(t)["Repository"]
	ctx := context.Background()

	validGitOps := map[string]any{
		"apiVersion": GroupVersion.String(),
		"kind":       "Repository",
		"metadata":   map[string]any{"name": "home-ops", "namespace": "faber"},
		"spec": map[string]any{
			"kind": "gitops",
			"url":  "https://github.com/janpuc/home-ops",
			"forge": map[string]any{
				"provider": "github",
				"owner":    "janpuc",
				"repo":     "home-ops",
				"githubApp": map[string]any{
					"appId":          int64(12345),
					"installationId": int64(67890),
					"secretRef":      map[string]any{"name": "faber-gh-app", "key": "private-key.pem"},
				},
			},
			"validator": map[string]any{
				"mode":    "image",
				"image":   "ghcr.io/faberops/faber-sandbox:v2.0.0",
				"command": []any{"kubeconform -strict kubernetes/apps"},
			},
			"learning": map[string]any{
				"rulesFile": ".faber/rules.md",
			},
			"ownershipOverrides": []any{
				map[string]any{
					"workloadKind": "Deployment",
					"workloadName": "api",
					"namespace":    "prod",
					"deployPath":   "kubernetes/apps/prod/api",
				},
			},
		},
	}
	if errs := v.validate(ctx, validGitOps, nil); len(errs) > 0 {
		t.Fatalf("valid gitops Repository failed validation: %v", errs)
	}

	validMirror := map[string]any{
		"apiVersion": GroupVersion.String(),
		"kind":       "Repository",
		"metadata":   map[string]any{"name": "billing-app", "namespace": "faber"},
		"spec": map[string]any{
			"kind": "app",
			"forge": map[string]any{
				"provider":       "gitea",
				"baseUrl":        "https://git.internal",
				"owner":          "platform",
				"repo":           "billing",
				"tokenSecretRef": map[string]any{"name": "gitea-token", "key": "token"},
			},
			"validator": map[string]any{
				"mode":               "mirror",
				"mirrorConnectorRef": map[string]any{"name": "athens-mirror"},
				"command":            []any{"go test ./..."},
			},
		},
	}
	if errs := v.validate(ctx, validMirror, nil); len(errs) > 0 {
		t.Fatalf("valid mirror Repository failed validation: %v", errs)
	}

	invalidCases := []struct {
		name string
		spec map[string]any
	}{
		{
			name: "mutually exclusive tokenSecretRef and githubApp",
			spec: map[string]any{
				"forge": map[string]any{
					"provider":       "github",
					"owner":          "org",
					"repo":           "repo",
					"tokenSecretRef": map[string]any{"name": "tok", "key": "token"},
					"githubApp": map[string]any{
						"secretRef": map[string]any{"name": "app", "key": "key"},
					},
				},
			},
		},
		{
			name: "githubApp with gitlab provider",
			spec: map[string]any{
				"forge": map[string]any{
					"provider": "gitlab",
					"owner":    "org",
					"repo":     "repo",
					"githubApp": map[string]any{
						"secretRef": map[string]any{"name": "app", "key": "key"},
					},
				},
			},
		},
		{
			name: "gitea missing baseUrl",
			spec: map[string]any{
				"forge": map[string]any{
					"provider": "gitea",
					"owner":    "org",
					"repo":     "repo",
				},
			},
		},
		{
			name: "mirror validator missing mirrorConnectorRef",
			spec: map[string]any{
				"forge": map[string]any{"provider": "github", "owner": "org", "repo": "repo"},
				"validator": map[string]any{
					"mode": "mirror",
				},
			},
		},
		{
			name: "image validator with mirrorConnectorRef",
			spec: map[string]any{
				"forge": map[string]any{"provider": "github", "owner": "org", "repo": "repo"},
				"validator": map[string]any{
					"mode":               "image",
					"mirrorConnectorRef": map[string]any{"name": "athens"},
				},
			},
		},
		{
			name: "learning rulesFile traversal",
			spec: map[string]any{
				"forge":    map[string]any{"provider": "github", "owner": "org", "repo": "repo"},
				"learning": map[string]any{"rulesFile": "../etc/passwd"},
			},
		},
		{
			name: "ownership override absolute deployPath",
			spec: map[string]any{
				"forge": map[string]any{"provider": "github", "owner": "org", "repo": "repo"},
				"ownershipOverrides": []any{
					map[string]any{"workloadName": "api", "deployPath": "/abs/path"},
				},
			},
		},
	}

	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			obj := map[string]any{
				"apiVersion": GroupVersion.String(),
				"kind":       "Repository",
				"metadata":   map[string]any{"name": "bad-repo", "namespace": "faber"},
				"spec":       tc.spec,
			}
			if errs := v.validate(ctx, obj, nil); len(errs) == 0 {
				t.Fatalf("expected invalid Repository (%s) to fail validation", tc.name)
			}
		})
	}

	// Ensure no legacy github field exists on RepositorySpec.
	specProps := v.crd.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"].Properties
	if _, hasLegacyGitHub := specProps["github"]; hasLegacyGitHub {
		t.Fatal("v1beta1 RepositorySpec must not contain legacy spec.github field")
	}

	deny := (RepositoryGuardrails{DenyPaths: []string{"secrets/**"}}).EffectiveDenyPaths()
	if len(deny) != 4 {
		t.Fatalf("EffectiveDenyPaths() = %v, want 4 entries", deny)
	}
}

func TestPlaybookCRDValidation(t *testing.T) {
	t.Parallel()

	v := loadV1Beta1CRDValidators(t)["Playbook"]
	ctx := context.Background()

	valid := map[string]any{
		"apiVersion": GroupVersion.String(),
		"kind":       "Playbook",
		"metadata":   map[string]any{"name": "oomkill-rightsizer", "namespace": "faber"},
		"spec": map[string]any{
			"version":        "2.0.0",
			"prompt":         "Investigate OOMKilled pods and propose a safe memory limit increase.",
			"fixturesDigest": "sha256:" + strings.Repeat("a", 64),
			"triggers": []any{
				map[string]any{
					"name": "oom-watch",
					"kubernetes": map[string]any{
						"apiVersion": "v1",
						"kind":       "Pod",
						"match":      "object.status.phase == 'Running'",
					},
				},
			},
			"preChecks": []any{
				map[string]any{
					"name": "pod-healthy",
					"kubernetes": map[string]any{
						"apiVersion": "v1",
						"kind":       "Pod",
						"passWhen":   "size(items) == 0",
					},
				},
			},
			"actions": []any{
				map[string]any{
					"name":    "open-pr",
					"kind":    "open_pr",
					"ceiling": "AITL",
					"blastRadius": map[string]any{
						"paths":    []any{"kubernetes/apps/**"},
						"maxFiles": int64(3),
						"maxLines": int64(80),
					},
				},
				map[string]any{
					"name":          "restart-deploy",
					"kind":          "k8s_action",
					"ceiling":       "AITL",
					"k8sOperations": []any{"rollout-restart"},
					"blastRadius": map[string]any{
						"kinds":      []any{"Deployment"},
						"namespaces": []any{"apps"},
						"maxObjects": int64(1),
					},
					"rollback": map[string]any{
						"onFailure": "rollback_and_demote",
					},
				},
			},
			"routes": []any{
				map[string]any{
					"name":   "pr-route",
					"when":   "output.needs_fix == true",
					"action": "open-pr",
				},
			},
			"requires": map[string]any{
				"connectors": []any{"llm", "prometheus"},
				"k8sReadScopes": []any{
					map[string]any{
						"apiGroups": []any{""},
						"resources": []any{"pods", "events"},
						"verbs":     []any{"get", "list"},
					},
				},
			},
		},
	}
	if errs := v.validate(ctx, valid, nil); len(errs) > 0 {
		t.Fatalf("valid Playbook failed validation: %v", errs)
	}

	invalidCases := []struct {
		name string
		spec map[string]any
	}{
		{
			name: "kubernetes trigger watching Secret",
			spec: map[string]any{
				"prompt": "test",
				"triggers": []any{
					map[string]any{"kubernetes": map[string]any{"apiVersion": "v1", "kind": "Secret"}},
				},
			},
		},
		{
			name: "preCheck inspecting Secret",
			spec: map[string]any{
				"prompt": "test",
				"preChecks": []any{
					map[string]any{
						"name":       "bad",
						"kubernetes": map[string]any{"apiVersion": "v1", "kind": "Secret", "passWhen": "true"},
					},
				},
			},
		},
		{
			name: "k8s_action missing rollback contract",
			spec: map[string]any{
				"prompt": "test",
				"actions": []any{
					map[string]any{"name": "bad-k8s", "kind": "k8s_action", "ceiling": "HITL"},
				},
			},
		},
		{
			name: "destructive k8s_action with Auto ceiling",
			spec: map[string]any{
				"prompt": "test",
				"actions": []any{
					map[string]any{
						"name":          "bad-auto",
						"kind":          "k8s_action",
						"ceiling":       "Auto",
						"k8sOperations": []any{"delete-pod"},
						"rollback":      map[string]any{"onFailure": "rollback_and_demote"},
					},
				},
			},
		},
		{
			name: "blastRadius targeting Secret",
			spec: map[string]any{
				"prompt": "test",
				"actions": []any{
					map[string]any{
						"name":        "bad-br",
						"kind":        "k8s_action",
						"ceiling":     "HITL",
						"blastRadius": map[string]any{"kinds": []any{"Secret"}},
						"rollback":    map[string]any{"onFailure": "rollback"},
					},
				},
			},
		},
		{
			name: "k8sReadScopes requesting secrets",
			spec: map[string]any{
				"prompt": "test",
				"requires": map[string]any{
					"k8sReadScopes": []any{
						map[string]any{"resources": []any{"secrets"}, "verbs": []any{"get"}},
					},
				},
			},
		},
		{
			name: "k8sReadScopes requesting write verb",
			spec: map[string]any{
				"prompt": "test",
				"requires": map[string]any{
					"k8sReadScopes": []any{
						map[string]any{"resources": []any{"pods"}, "verbs": []any{"delete"}},
					},
				},
			},
		},
	}

	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			obj := map[string]any{
				"apiVersion": GroupVersion.String(),
				"kind":       "Playbook",
				"metadata":   map[string]any{"name": "bad-pb", "namespace": "faber"},
				"spec":       tc.spec,
			}
			if errs := v.validate(ctx, obj, nil); len(errs) == 0 {
				t.Fatalf("expected invalid Playbook (%s) to fail validation", tc.name)
			}
		})
	}
}

func TestPlaybookReviewPRAndEvidenceValidation(t *testing.T) {
	t.Parallel()

	v := loadV1Beta1CRDValidators(t)["Playbook"]
	ctx := context.Background()

	valid := map[string]any{
		"apiVersion": GroupVersion.String(),
		"kind":       "Playbook",
		"metadata":   map[string]any{"name": "pr-change-reviewer", "namespace": "faber"},
		"spec": map[string]any{
			"prompt": "Review the pull request diff.",
			"triggers": []any{
				map[string]any{
					"name": "pr-events",
					"webhook": map[string]any{
						"path": "/hooks/pr",
						"pullRequest": map[string]any{
							"settle":              "15m",
							"maxRunsPerPR":        int64(3),
							"commentCommands":     []any{"@faberops-bot review", "@faberops-bot fix"},
							"postSkippedStatus":   true,
							"commitStatusContext": "faber/review",
						},
					},
				},
			},
			"actions": []any{
				map[string]any{
					"name":    "review",
					"kind":    "review_pr",
					"ceiling": "HITL",
					"reviewPR": map[string]any{
						"commitStatusContext":    "faber/review",
						"postSkippedStatus":      true,
						"maxRiskScoreForApprove": int64(1),
						"allowRequestChanges":    true,
						"allowApprove":           false,
						"onNoFindings":           "comment",
					},
				},
			},
			"evidence": map[string]any{
				"fetchReleaseNotes": true,
				"allowedHosts":      []any{"api.github.com"},
				"maxBytes":          int64(65536),
				"timeout":           "10s",
			},
		},
	}
	if errs := v.validate(ctx, valid, nil); len(errs) > 0 {
		t.Fatalf("valid review_pr Playbook failed validation: %v", errs)
	}

	invalidCases := []struct {
		name string
		spec map[string]any
	}{
		{
			name: "reviewPR on a non review_pr action",
			spec: map[string]any{
				"prompt": "test",
				"actions": []any{
					map[string]any{
						"name":     "bad",
						"kind":     "open_pr",
						"ceiling":  "HITL",
						"reviewPR": map[string]any{"commitStatusContext": "faber/review"},
					},
				},
			},
		},
		{
			name: "maxRiskScoreForApprove above the risk range",
			spec: map[string]any{
				"prompt": "test",
				"actions": []any{
					map[string]any{
						"name":     "bad",
						"kind":     "review_pr",
						"ceiling":  "HITL",
						"reviewPR": map[string]any{"maxRiskScoreForApprove": int64(6)},
					},
				},
			},
		},
		{
			name: "onNoFindings outside allowed enum values",
			spec: map[string]any{
				"prompt": "test",
				"actions": []any{
					map[string]any{
						"name":     "bad",
						"kind":     "review_pr",
						"ceiling":  "HITL",
						"reviewPR": map[string]any{"onNoFindings": "invalid"},
					},
				},
			},
		},
		{
			name: "comment command with an invalid pattern",
			spec: map[string]any{
				"prompt": "test",
				"triggers": []any{
					map[string]any{
						"webhook": map[string]any{
							"path": "/hooks/pr",
							"pullRequest": map[string]any{
								"commentCommands": []any{"review please"},
							},
						},
					},
				},
			},
		},
		{
			name: "maxRunsPerPR above the cap",
			spec: map[string]any{
				"prompt": "test",
				"triggers": []any{
					map[string]any{
						"webhook": map[string]any{
							"path": "/hooks/pr",
							"pullRequest": map[string]any{
								"maxRunsPerPR": int64(51),
							},
						},
					},
				},
			},
		},
		{
			name: "evidence timeout above 30s",
			spec: map[string]any{
				"prompt": "test",
				"evidence": map[string]any{
					"fetchReleaseNotes": true,
					"timeout":           "45s",
				},
			},
		},
		{
			name: "evidence maxBytes above the cap",
			spec: map[string]any{
				"prompt": "test",
				"evidence": map[string]any{
					"fetchReleaseNotes": true,
					"maxBytes":          int64(524288),
				},
			},
		},
		{
			name: "evidence allowedHosts above the cap",
			spec: map[string]any{
				"prompt": "test",
				"evidence": map[string]any{
					"fetchReleaseNotes": true,
					"allowedHosts": []any{
						"a.example.com", "b.example.com", "c.example.com", "d.example.com",
						"e.example.com", "f.example.com", "g.example.com", "h.example.com",
						"i.example.com",
					},
				},
			},
		},
	}

	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			obj := map[string]any{
				"apiVersion": GroupVersion.String(),
				"kind":       "Playbook",
				"metadata":   map[string]any{"name": "bad-review-pb", "namespace": "faber"},
				"spec":       tc.spec,
			}
			if errs := v.validate(ctx, obj, nil); len(errs) == 0 {
				t.Fatalf("expected invalid Playbook (%s) to fail validation", tc.name)
			}
		})
	}
}

func TestPlaybookReviewDefaultsAreApplied(t *testing.T) {
	t.Parallel()

	v := loadV1Beta1CRDValidators(t)["Playbook"]

	obj := map[string]any{
		"apiVersion": GroupVersion.String(),
		"kind":       "Playbook",
		"metadata":   map[string]any{"name": "review-defaults", "namespace": "faber"},
		"spec": map[string]any{
			"prompt": "Review the pull request diff.",
			"triggers": []any{
				map[string]any{
					"webhook": map[string]any{
						"path":        "/hooks/pr",
						"pullRequest": map[string]any{},
					},
				},
			},
			"actions": []any{
				map[string]any{
					"name":     "review",
					"kind":     "review_pr",
					"ceiling":  "HITL",
					"reviewPR": map[string]any{},
				},
			},
			"evidence": map[string]any{},
		},
	}

	defaulted := runtime.DeepCopyJSON(obj)
	schemadefaulting.Default(defaulted, v.structural)

	spec, ok := defaulted["spec"].(map[string]any)
	if !ok {
		t.Fatal("defaulted Playbook spec is not a map")
	}
	actions, ok := spec["actions"].([]any)
	if !ok || len(actions) != 1 {
		t.Fatalf("defaulted Playbook actions missing: %+v", spec["actions"])
	}
	action, ok := actions[0].(map[string]any)
	if !ok {
		t.Fatal("defaulted Playbook action is not a map")
	}
	reviewPR, ok := action["reviewPR"].(map[string]any)
	if !ok {
		t.Fatalf("defaulted reviewPR config missing: %+v", action)
	}
	if reviewPR["commitStatusContext"] != "faber/review" {
		t.Fatalf("reviewPR.commitStatusContext default = %v, want faber/review", reviewPR["commitStatusContext"])
	}
	if reviewPR["maxRiskScoreForApprove"] != int64(1) {
		t.Fatalf("reviewPR.maxRiskScoreForApprove default = %v, want 1", reviewPR["maxRiskScoreForApprove"])
	}
	if reviewPR["postSkippedStatus"] != true {
		t.Fatalf("reviewPR.postSkippedStatus default = %v, want true", reviewPR["postSkippedStatus"])
	}
	if reviewPR["allowApprove"] != false || reviewPR["allowRequestChanges"] != false {
		t.Fatalf("reviewPR approval defaults = %v / %v, want false / false", reviewPR["allowApprove"], reviewPR["allowRequestChanges"])
	}

	triggers, ok := spec["triggers"].([]any)
	if !ok || len(triggers) != 1 {
		t.Fatalf("defaulted Playbook triggers missing: %+v", spec["triggers"])
	}
	trigger, ok := triggers[0].(map[string]any)
	if !ok {
		t.Fatal("defaulted Playbook trigger is not a map")
	}
	webhook, ok := trigger["webhook"].(map[string]any)
	if !ok {
		t.Fatal("defaulted Playbook webhook trigger is not a map")
	}
	controls, ok := webhook["pullRequest"].(map[string]any)
	if !ok {
		t.Fatalf("defaulted pullRequest controls missing: %+v", webhook)
	}
	if controls["settle"] != "15m" {
		t.Fatalf("pullRequest.settle default = %v, want 15m", controls["settle"])
	}
	if controls["maxRunsPerPR"] != int64(3) {
		t.Fatalf("pullRequest.maxRunsPerPR default = %v, want 3", controls["maxRunsPerPR"])
	}
	if controls["commitStatusContext"] != "faber/review" {
		t.Fatalf("pullRequest.commitStatusContext default = %v, want faber/review", controls["commitStatusContext"])
	}

	evidence, ok := spec["evidence"].(map[string]any)
	if !ok {
		t.Fatalf("defaulted evidence config missing: %+v", spec["evidence"])
	}
	if evidence["maxBytes"] != int64(65536) {
		t.Fatalf("evidence.maxBytes default = %v, want 65536", evidence["maxBytes"])
	}
	if evidence["timeout"] != "10s" {
		t.Fatalf("evidence.timeout default = %v, want 10s", evidence["timeout"])
	}
	hosts, ok := evidence["allowedHosts"].([]any)
	if !ok || len(hosts) != 1 || hosts[0] != "api.github.com" {
		t.Fatalf("evidence.allowedHosts default = %v, want [api.github.com]", evidence["allowedHosts"])
	}
}

func TestActionKindReviewPRIsValid(t *testing.T) {
	t.Parallel()

	if !ActionKindReviewPR.IsValid() {
		t.Fatal("ActionKindReviewPR must be a valid ActionKind")
	}
	if ActionKindReviewPR != "review_pr" {
		t.Fatalf("ActionKindReviewPR = %q, want review_pr", ActionKindReviewPR)
	}
}

func TestAutomationCRDValidation(t *testing.T) {
	t.Parallel()

	v := loadV1Beta1CRDValidators(t)["Automation"]
	ctx := context.Background()

	dayOneOCI := map[string]any{
		"apiVersion": GroupVersion.String(),
		"kind":       "Automation",
		"metadata":   map[string]any{"name": "cert-expiry", "namespace": "faber"},
		"spec": map[string]any{
			"playbook": map[string]any{
				"oci": "ghcr.io/faberops/catalog/playbooks/cert-secret-expiry:2",
			},
			"trust": "Observe",
		},
	}
	if errs := v.validate(ctx, dayOneOCI, nil); len(errs) > 0 {
		t.Fatalf("Day-1 OCI Automation failed validation: %v", errs)
	}

	localRef := map[string]any{
		"apiVersion": GroupVersion.String(),
		"kind":       "Automation",
		"metadata":   map[string]any{"name": "oomkill", "namespace": "faber"},
		"spec": map[string]any{
			"playbookRef":    map[string]any{"name": "oomkill-rightsizer"},
			"parameters":     map[string]any{"headroomPercent": "25"},
			"targetClusters": []any{map[string]any{"name": "prod-eu"}},
			"repositoryRefs": []any{map[string]any{"name": "home-ops"}},
			"trust":          "AITL",
			"notify":         []any{map[string]any{"name": "matrix-ops"}},
			"memory":         true,
		},
	}
	if errs := v.validate(ctx, localRef, nil); len(errs) > 0 {
		t.Fatalf("local PlaybookRef Automation failed validation: %v", errs)
	}

	bothSet := map[string]any{
		"apiVersion": GroupVersion.String(),
		"kind":       "Automation",
		"metadata":   map[string]any{"name": "bad-both", "namespace": "faber"},
		"spec": map[string]any{
			"playbookRef": map[string]any{"name": "oomkill-rightsizer"},
			"playbook":    map[string]any{"oci": "ghcr.io/faberops/catalog/playbooks/oomkill:2"},
		},
	}
	if errs := v.validate(ctx, bothSet, nil); len(errs) == 0 {
		t.Fatal("expected Automation with both playbookRef and playbook.oci to fail CEL validation")
	}

	neitherSet := map[string]any{
		"apiVersion": GroupVersion.String(),
		"kind":       "Automation",
		"metadata":   map[string]any{"name": "bad-none", "namespace": "faber"},
		"spec": map[string]any{
			"trust": "Observe",
		},
	}
	if errs := v.validate(ctx, neitherSet, nil); len(errs) == 0 {
		t.Fatal("expected Automation with neither playbookRef nor playbook.oci to fail CEL validation")
	}
}

func TestAutomationRunCRDValidationAndStatusCap(t *testing.T) {
	t.Parallel()

	v := loadV1Beta1CRDValidators(t)["AutomationRun"]
	ctx := context.Background()

	runObj := map[string]any{
		"apiVersion": GroupVersion.String(),
		"kind":       "AutomationRun",
		"metadata":   map[string]any{"name": "run-1", "namespace": "faber"},
		"spec": map[string]any{
			"automationRef": map[string]any{"name": "oomkill"},
			"triggerSource": "kubernetes",
			"triggerOrigin": "trigger",
			"dedupeKey":     "media/jellyfin",
		},
		"status": map[string]any{
			"phase": "Succeeded",
			"evidence": map[string]any{
				"verdictDigest":     "sha256:" + strings.Repeat("b", 64),
				"sandboxClaimName":  "faber-run-1",
				"sandboxClass":      "gvisor",
				"egressHosts":       []any{},
				"validatorCommand":  "kubeconform -strict kubernetes/apps",
				"validatorExitCode": int64(0),
				"dryRunPassed":      true,
				"diffFiles":         int64(1),
				"diffLines":         int64(4),
				"secretScanPassed":  true,
				"recordedAt":        time.Now().UTC().Format(time.RFC3339),
			},
			"verification": map[string]any{
				"state":     "Verified",
				"checkedAt": time.Now().UTC().Format(time.RFC3339),
				"message":   "preCheck passed over 24h window",
				"commitSha": "abc1234",
			},
		},
	}
	if errs := v.validate(ctx, runObj, nil); len(errs) > 0 {
		t.Fatalf("valid AutomationRun failed validation: %v", errs)
	}

	// Immutability transition rule must reject spec modification on update.
	mutated := runtime.DeepCopyJSON(runObj)
	mutSpec, ok := mutated["spec"].(map[string]any)
	if !ok {
		t.Fatal("mutated spec is not a map")
	}
	mutSpec["triggerSource"] = "manual"
	if errs := v.validate(ctx, mutated, runObj); len(errs) == 0 {
		t.Fatal("expected AutomationRun spec mutation on update to be rejected by immutability CEL rule")
	}

	// Verify 64 KiB etcd status size budget check.
	okStatus := &AutomationRunStatus{
		Phase: RunPhaseSucceeded,
		Verification: &VerificationStatus{
			State:   VerificationStateVerified,
			Message: "ok",
		},
	}
	if err := ValidateAutomationRunStatusSize(okStatus); err != nil {
		t.Fatalf("ValidateAutomationRunStatusSize(small) unexpected error: %v", err)
	}
	oversized := &AutomationRunStatus{
		Phase:  RunPhaseSucceeded,
		Output: &apiextensionsv1.JSON{Raw: []byte(`{"blob":"` + strings.Repeat("x", MaxAutomationRunStatusBytes+1024) + `"}`)},
	}
	if err := ValidateAutomationRunStatusSize(oversized); err == nil {
		t.Fatal("expected oversized AutomationRunStatus to fail 64 KiB budget check")
	}
}

func TestTrustPolicyAndTargetClusterCRDValidation(t *testing.T) {
	t.Parallel()

	validators := loadV1Beta1CRDValidators(t)
	ctx := context.Background()

	tp := map[string]any{
		"apiVersion": GroupVersion.String(),
		"kind":       "TrustPolicy",
		"metadata":   map[string]any{"name": "prod-security", "namespace": "faber"},
		"spec": map[string]any{
			"selector": map[string]any{
				"matchLabels": map[string]any{"env": "prod"},
			},
			"actionCeilings": []any{
				map[string]any{"actionKind": "open_pr", "ceiling": "AITL"},
				map[string]any{"actionKind": "k8s_action", "ceiling": "HITL"},
				map[string]any{"actionKind": "review_pr", "ceiling": "HITL"},
			},
			"promotion": map[string]any{
				"minVerified":  int64(15),
				"maxReverted":  int64(0),
				"minPrecision": "0.95",
				"windowDays":   int64(30),
				"autoPromote":  false,
			},
			"demotion": map[string]any{
				"onPostCheckFailure": true,
				"onRevert":           true,
				"targetLevel":        "HITL",
			},
			"budgets": map[string]any{
				"maxActionsPerHour": int64(5),
				"maxActionsPerDay":  int64(20),
				"maxCostUsdPerDay":  "10.00",
			},
			"changeFreeze": []any{
				map[string]any{
					"name":       "weekend-freeze",
					"daysOfWeek": []any{"Sat", "Sun"},
					"startHour":  int64(0),
					"endHour":    int64(23),
					"timezone":   "Europe/Warsaw",
				},
			},
			"approvers": map[string]any{
				"minVotes":      int64(2),
				"allowedActors": []any{"jan@example.com"},
				"allowedGroups": []any{"sre-oncall"},
			},
			"killSwitch": false,
		},
	}
	if errs := validators["TrustPolicy"].validate(ctx, tp, nil); len(errs) > 0 {
		t.Fatalf("valid TrustPolicy failed validation: %v", errs)
	}

	// Verify TrustPolicy defaultCeiling defaults to HITL.
	defaultedTP := runtime.DeepCopyJSON(tp)
	schemadefaulting.Default(defaultedTP, validators["TrustPolicy"].structural)
	defSpec, ok := defaultedTP["spec"].(map[string]any)
	if !ok {
		t.Fatal("defaulted TrustPolicy spec is not a map")
	}
	if got := defSpec["defaultCeiling"]; got != string(TrustLevelHITL) {
		t.Fatalf("TrustPolicy defaultCeiling default = %v, want HITL", got)
	}

	badDemotion := runtime.DeepCopyJSON(tp)
	badSpec, ok := badDemotion["spec"].(map[string]any)
	if !ok {
		t.Fatal("badDemotion spec is not a map")
	}
	badDem, ok := badSpec["demotion"].(map[string]any)
	if !ok {
		t.Fatal("badDemotion.demotion is not a map")
	}
	badDem["targetLevel"] = "Auto"
	if errs := validators["TrustPolicy"].validate(ctx, badDemotion, nil); len(errs) == 0 {
		t.Fatal("expected TrustPolicy demotion.targetLevel=Auto to fail enum validation")
	}

	// TargetCluster validation.
	validKubeconfig := map[string]any{
		"apiVersion": GroupVersion.String(),
		"kind":       "TargetCluster",
		"metadata":   map[string]any{"name": "prod-eu", "namespace": "faber"},
		"spec": map[string]any{
			"kubeconfigSecretRef": map[string]any{"name": "prod-eu-kc", "key": "kubeconfig"},
			"labels":              map[string]any{"region": "eu-west"},
		},
	}
	if errs := validators["TargetCluster"].validate(ctx, validKubeconfig, nil); len(errs) > 0 {
		t.Fatalf("valid kubeconfig TargetCluster failed validation: %v", errs)
	}

	validAPIServer := map[string]any{
		"apiVersion": GroupVersion.String(),
		"kind":       "TargetCluster",
		"metadata":   map[string]any{"name": "staging", "namespace": "faber"},
		"spec": map[string]any{
			"apiServer": map[string]any{
				"url":                  "https://10.0.0.1:6443",
				"bearerTokenSecretRef": map[string]any{"name": "staging-token", "key": "token"},
			},
		},
	}
	if errs := validators["TargetCluster"].validate(ctx, validAPIServer, nil); len(errs) > 0 {
		t.Fatalf("valid apiServer TargetCluster failed validation: %v", errs)
	}

	badBoth := map[string]any{
		"apiVersion": GroupVersion.String(),
		"kind":       "TargetCluster",
		"metadata":   map[string]any{"name": "bad-both", "namespace": "faber"},
		"spec": map[string]any{
			"kubeconfigSecretRef": map[string]any{"name": "kc", "key": "kubeconfig"},
			"apiServer": map[string]any{
				"url":                  "https://10.0.0.1:6443",
				"bearerTokenSecretRef": map[string]any{"name": "tok", "key": "token"},
			},
		},
	}
	if errs := validators["TargetCluster"].validate(ctx, badBoth, nil); len(errs) == 0 {
		t.Fatal("expected TargetCluster with both kubeconfigSecretRef and apiServer to fail CEL validation")
	}

	// Verify helper methods and deepcopy.
	now := metav1.Now()
	auto := &Automation{
		ObjectMeta: metav1.ObjectMeta{Name: "a", Namespace: "faber"},
		Status: AutomationStatus{
			Trust: []ActionTrustStatus{{Action: "open-pr", Earned: TrustLevelAITL, LastTransitionAt: &now}},
		},
	}
	cp := auto.DeepCopy()
	if cp.Status.Trust[0].Earned != TrustLevelAITL {
		t.Fatal("DeepCopy lost status.trust")
	}
	if !(TargetClusterSpec{}).EffectiveReadOnly() {
		t.Fatal("TargetClusterSpec.EffectiveReadOnly() should default to true")
	}
	if got := (TargetClusterSpec{}).EffectiveKubeconfigKey(); got != DefaultKubeconfigSecretKey {
		t.Fatalf("EffectiveKubeconfigKey() = %q, want %q", got, DefaultKubeconfigSecretKey)
	}
}

func TestConfigSamplesValidAgainstCRDSchemas(t *testing.T) {
	t.Parallel()

	validators := loadV1Beta1CRDValidators(t)
	if len(validators) != 7 {
		t.Fatalf("expected 7 v1beta1 CRD validators, got %d", len(validators))
	}

	samplesDir := filepath.Join("..", "..", "config", "samples")
	entries, err := os.ReadDir(samplesDir)
	if err != nil {
		t.Fatalf("read config/samples: %v", err)
	}

	ctx := context.Background()
	validatedDocs := 0
	seenKinds := make(map[string]bool, 7)

	for _, entry := range entries {
		if entry.IsDir() || (!strings.HasSuffix(entry.Name(), ".yaml") && !strings.HasSuffix(entry.Name(), ".yml")) {
			continue
		}
		path := filepath.Join(samplesDir, entry.Name())
		raw, readErr := os.ReadFile(path)
		if readErr != nil {
			t.Fatalf("read %s: %v", path, readErr)
		}

		dec := yaml.NewDecoder(bytes.NewReader(raw))
		docIdx := 0
		for {
			var node yaml.Node
			decErr := dec.Decode(&node)
			if errors.Is(decErr, io.EOF) {
				break
			}
			if decErr != nil {
				t.Fatalf("decode %s doc[%d]: %v", entry.Name(), docIdx, decErr)
			}
			if node.Kind == 0 {
				continue
			}
			docBytes, mErr := yaml.Marshal(&node)
			if mErr != nil {
				t.Fatalf("marshal %s doc[%d]: %v", entry.Name(), docIdx, mErr)
			}
			var obj map[string]any
			if uErr := sigsyaml.Unmarshal(docBytes, &obj); uErr != nil {
				t.Fatalf("unmarshal %s doc[%d]: %v", entry.Name(), docIdx, uErr)
			}
			if len(obj) == 0 {
				continue
			}

			apiVersion, ok := obj["apiVersion"].(string)
			if !ok || apiVersion != GroupVersion.String() {
				t.Fatalf("%s doc[%d]: apiVersion = %q, want %q", entry.Name(), docIdx, apiVersion, GroupVersion.String())
			}
			kind, ok := obj["kind"].(string)
			if !ok {
				t.Fatalf("%s doc[%d]: missing string kind", entry.Name(), docIdx)
			}
			validator, ok := validators[kind]
			if !ok {
				t.Fatalf("%s doc[%d]: unknown CRD kind %q", entry.Name(), docIdx, kind)
			}
			if errs := validator.validate(ctx, obj, nil); len(errs) > 0 {
				t.Fatalf("%s doc[%d] (%s) failed CRD OpenAPI/CEL validation:\n  %s", entry.Name(), docIdx, kind, strings.Join(errs, "\n  "))
			}
			seenKinds[kind] = true
			validatedDocs++
			docIdx++
		}
	}

	if validatedDocs == 0 {
		t.Fatal("no YAML documents found in config/samples/")
	}
	for kind := range validators {
		if !seenKinds[kind] {
			t.Fatalf("config/samples/ is missing a sample manifest for v1beta1 CRD kind %q", kind)
		}
	}
}

func TestPRTriggerControlsAndReviewPRPointerDefaults(t *testing.T) {
	t.Parallel()

	validators := loadV1Beta1CRDValidators(t)
	ctx := context.Background()

	// 1. Explicit 0 on MaxRunsPerPR must survive JSON marshaling and CRD defaulting (0 = unlimited).
	zero := int32(0)
	pbZero := Playbook{
		TypeMeta:   metav1.TypeMeta{APIVersion: GroupVersion.String(), Kind: "Playbook"},
		ObjectMeta: metav1.ObjectMeta{Name: "pr-review-unlimited", Namespace: "faber"},
		Spec: PlaybookSpec{
			Prompt: "Review PR changes.",
			Triggers: []PlaybookTrigger{
				{
					Name: "pr-webhook",
					Webhook: &WebhookTrigger{
						Path: "/github/pr",
						PullRequest: &PRTriggerControls{
							MaxRunsPerPR: &zero,
						},
					},
				},
			},
			Actions: []PlaybookAction{
				{
					Name:    "review",
					Kind:    ActionKindReviewPR,
					Ceiling: TrustLevelHITL,
					ReviewPR: &ReviewPRConfig{
						MaxRiskScoreForApprove: &zero,
					},
				},
			},
			Requires: &PlaybookRequirements{
				Validator: &PlaybookValidatorRequirement{
					Variant: "gitops",
				},
			},
		},
	}

	rawZero, err := sigsyaml.Marshal(&pbZero)
	if err != nil {
		t.Fatalf("marshal pbZero: %v", err)
	}
	var objZero map[string]any
	if err := sigsyaml.Unmarshal(rawZero, &objZero); err != nil {
		t.Fatalf("unmarshal pbZero map: %v", err)
	}
	if errs := validators["Playbook"].validate(ctx, objZero, nil); len(errs) > 0 {
		t.Fatalf("pbZero failed CRD validation: %v", errs)
	}
	defaultedZero := runtime.DeepCopyJSON(objZero)
	schemadefaulting.Default(defaultedZero, validators["Playbook"].structural)
	specZero, ok := defaultedZero["spec"].(map[string]any)
	if !ok {
		t.Fatal("defaultedZero spec is not a map")
	}
	prCtrlZero := mustNestedMap(t, mustFirstSliceMap(t, specZero, "triggers"), "webhook", "pullRequest")
	if got := mustInt64Value(t, prCtrlZero["maxRunsPerPR"]); got != 0 {
		t.Fatalf("explicit maxRunsPerPR=0 was overwritten by defaulting: got %d, want 0", got)
	}
	revZero := mustNestedMap(t, mustFirstSliceMap(t, specZero, "actions"), "reviewPR")
	if got := mustInt64Value(t, revZero["maxRiskScoreForApprove"]); got != 0 {
		t.Fatalf("explicit maxRiskScoreForApprove=0 was overwritten by defaulting: got %d, want 0", got)
	}

	if got := pbZero.Spec.Triggers[0].Webhook.PullRequest.EffectiveMaxRunsPerPR(); got != 0 {
		t.Fatalf("EffectiveMaxRunsPerPR() with &0 = %d, want 0", got)
	}
	if got := pbZero.Spec.Actions[0].ReviewPR.EffectiveMaxRiskScoreForApprove(); got != 0 {
		t.Fatalf("EffectiveMaxRiskScoreForApprove() with &0 = %d, want 0", got)
	}

	// 2. Omitted (nil) MaxRunsPerPR defaults to 3 and MaxRiskScoreForApprove defaults to 1.
	pbDefault := Playbook{
		TypeMeta:   metav1.TypeMeta{APIVersion: GroupVersion.String(), Kind: "Playbook"},
		ObjectMeta: metav1.ObjectMeta{Name: "pr-review-default", Namespace: "faber"},
		Spec: PlaybookSpec{
			Prompt: "Review PR changes.",
			Triggers: []PlaybookTrigger{
				{
					Name: "pr-webhook",
					Webhook: &WebhookTrigger{
						Path:        "/github/pr",
						PullRequest: &PRTriggerControls{},
					},
				},
			},
			Actions: []PlaybookAction{
				{
					Name:     "review",
					Kind:     ActionKindReviewPR,
					Ceiling:  TrustLevelHITL,
					ReviewPR: &ReviewPRConfig{},
				},
			},
		},
	}
	rawDef, err := sigsyaml.Marshal(&pbDefault)
	if err != nil {
		t.Fatalf("marshal pbDefault: %v", err)
	}
	var objDef map[string]any
	if err := sigsyaml.Unmarshal(rawDef, &objDef); err != nil {
		t.Fatalf("unmarshal pbDefault map: %v", err)
	}
	if errs := validators["Playbook"].validate(ctx, objDef, nil); len(errs) > 0 {
		t.Fatalf("pbDefault failed CRD validation: %v", errs)
	}
	defaultedDef := runtime.DeepCopyJSON(objDef)
	schemadefaulting.Default(defaultedDef, validators["Playbook"].structural)
	specDef := mustNestedMap(t, defaultedDef, "spec")
	prCtrlDef := mustNestedMap(t, mustFirstSliceMap(t, specDef, "triggers"), "webhook", "pullRequest")
	if got := mustInt64Value(t, prCtrlDef["maxRunsPerPR"]); got != 3 {
		t.Fatalf("nil maxRunsPerPR defaulted to %d, want 3", got)
	}
	revDef := mustNestedMap(t, mustFirstSliceMap(t, specDef, "actions"), "reviewPR")
	if got := mustInt64Value(t, revDef["maxRiskScoreForApprove"]); got != 1 {
		t.Fatalf("nil maxRiskScoreForApprove defaulted to %d, want 1", got)
	}

	if got := pbDefault.Spec.Triggers[0].Webhook.PullRequest.EffectiveMaxRunsPerPR(); got != 3 {
		t.Fatalf("EffectiveMaxRunsPerPR() with nil = %d, want 3", got)
	}
	if got := pbDefault.Spec.Actions[0].ReviewPR.EffectiveMaxRiskScoreForApprove(); got != 1 {
		t.Fatalf("EffectiveMaxRiskScoreForApprove() with nil = %d, want 1", got)
	}
}

func mustNestedMap(t *testing.T, root map[string]any, keys ...string) map[string]any {
	t.Helper()
	cur := root
	for _, k := range keys {
		next, ok := cur[k].(map[string]any)
		if !ok {
			t.Fatalf("expected nested map at key %q, got %#v", k, cur[k])
		}
		cur = next
	}
	return cur
}

func mustFirstSliceMap(t *testing.T, root map[string]any, key string) map[string]any {
	t.Helper()
	list, ok := root[key].([]any)
	if !ok || len(list) == 0 {
		t.Fatalf("expected non-empty slice at key %q, got %#v", key, root[key])
	}
	first, ok := list[0].(map[string]any)
	if !ok {
		t.Fatalf("expected map element at %s[0], got %#v", key, list[0])
	}
	return first
}

func mustInt64Value(t *testing.T, raw any) int64 {
	t.Helper()
	switch v := raw.(type) {
	case int64:
		return v
	case float64:
		return int64(v)
	case int:
		return int64(v)
	default:
		t.Fatalf("expected numeric value, got %T (%#v)", raw, raw)
		return 0
	}
}

func TestPlaybookDependencyScanTriggerValidationAndZeroDefaults(t *testing.T) {
	t.Parallel()

	v := loadV1Beta1CRDValidators(t)["Playbook"]
	ctx := context.Background()

	// 1. Valid dependencyScan trigger with all fields and explicit zeros preserved.
	zero := int32(0)
	pbZero := Playbook{
		TypeMeta:   metav1.TypeMeta{APIVersion: GroupVersion.String(), Kind: "Playbook"},
		ObjectMeta: metav1.ObjectMeta{Name: "dep-scan-zero", Namespace: "faber"},
		Spec: PlaybookSpec{
			Prompt: "Plan and validate dependency upgrades.",
			Triggers: []PlaybookTrigger{
				{
					Name: "scan",
					DependencyScan: &DependencyScanTrigger{
						Interval: &metav1.Duration{Duration: 2 * time.Hour},
						Managers: AllDependencyManagers(),
						MinimumReleaseAge: &MinimumReleaseAgeConfig{
							Default: &metav1.Duration{Duration: 72 * time.Hour},
							Digest:  &metav1.Duration{Duration: 24 * time.Hour},
							Patch:   &metav1.Duration{Duration: 72 * time.Hour},
							Minor:   &metav1.Duration{Duration: 168 * time.Hour},
							Major:   &metav1.Duration{Duration: 336 * time.Hour},
						},
						Groups: []DependencyGroup{
							{
								Name:             "kubernetes",
								MatchPackages:    []string{"registry.k8s.io/kube-*"},
								Patterns:         []string{`^siderolabs/`},
								MinimumGroupSize: &zero,
							},
						},
						ProtectedPaths:   []string{"kubernetes/bootstrap/**"},
						IgnorePatterns:   []string{`^internal/`},
						MaxConcurrentPRs: &zero,
						FanOutThreshold:  &zero,
						CanaryCount:      &zero,
					},
				},
			},
		},
	}

	rawZero, err := sigsyaml.Marshal(&pbZero)
	if err != nil {
		t.Fatalf("marshal pbZero: %v", err)
	}
	var objZero map[string]any
	if err := sigsyaml.Unmarshal(rawZero, &objZero); err != nil {
		t.Fatalf("unmarshal pbZero: %v", err)
	}
	if errs := v.validate(ctx, objZero, nil); len(errs) > 0 {
		t.Fatalf("valid dependencyScan Playbook failed CRD validation: %v", errs)
	}

	defaultedZero := runtime.DeepCopyJSON(objZero)
	schemadefaulting.Default(defaultedZero, v.structural)
	specZero := mustNestedMap(t, defaultedZero, "spec")
	depScanZero := mustNestedMap(t, mustFirstSliceMap(t, specZero, "triggers"), "dependencyScan")
	if got := mustInt64Value(t, depScanZero["maxConcurrentPRs"]); got != 0 {
		t.Fatalf("explicit maxConcurrentPRs=0 overwritten: got %d, want 0", got)
	}
	if got := mustInt64Value(t, depScanZero["fanOutThreshold"]); got != 0 {
		t.Fatalf("explicit fanOutThreshold=0 overwritten: got %d, want 0", got)
	}
	if got := mustInt64Value(t, depScanZero["canaryCount"]); got != 0 {
		t.Fatalf("explicit canaryCount=0 overwritten: got %d, want 0", got)
	}
	groupZero := mustFirstSliceMap(t, depScanZero, "groups")
	if got := mustInt64Value(t, groupZero["minimumGroupSize"]); got != 0 {
		t.Fatalf("explicit minimumGroupSize=0 overwritten: got %d, want 0", got)
	}

	dsZero := pbZero.Spec.Triggers[0].DependencyScan
	if dsZero.EffectiveMaxConcurrentPRs() != 0 || dsZero.EffectiveFanOutThreshold() != 0 || dsZero.EffectiveCanaryCount() != 0 {
		t.Fatalf("Effective* helpers did not preserve explicit 0s")
	}
	if dsZero.Groups[0].EffectiveMinimumGroupSize() != 0 {
		t.Fatalf("EffectiveMinimumGroupSize did not preserve explicit 0")
	}
	if got := dsZero.MinimumReleaseAge.EffectiveForUpdateType("digest"); got != 24*time.Hour {
		t.Fatalf("EffectiveForUpdateType(digest) = %v, want 24h", got)
	}
	if got := dsZero.MinimumReleaseAge.EffectiveForUpdateType("unknown"); got != 72*time.Hour {
		t.Fatalf("EffectiveForUpdateType(unknown) = %v, want 72h default", got)
	}

	// 2. Omitted pointers receive kubebuilder defaults.
	pbDef := Playbook{
		TypeMeta:   metav1.TypeMeta{APIVersion: GroupVersion.String(), Kind: "Playbook"},
		ObjectMeta: metav1.ObjectMeta{Name: "dep-scan-def", Namespace: "faber"},
		Spec: PlaybookSpec{
			Prompt: "Plan dependency upgrades.",
			Triggers: []PlaybookTrigger{
				{
					Name: "scan",
					DependencyScan: &DependencyScanTrigger{
						Groups: []DependencyGroup{
							{Name: "flux", MatchPackages: []string{"ghcr.io/controlplaneio-fluxcd/*"}},
						},
					},
				},
			},
		},
	}
	rawDef, err := sigsyaml.Marshal(&pbDef)
	if err != nil {
		t.Fatalf("marshal pbDef: %v", err)
	}
	var objDef map[string]any
	if err := sigsyaml.Unmarshal(rawDef, &objDef); err != nil {
		t.Fatalf("unmarshal pbDef: %v", err)
	}
	if errs := v.validate(ctx, objDef, nil); len(errs) > 0 {
		t.Fatalf("pbDef failed CRD validation: %v", errs)
	}
	defaultedDef := runtime.DeepCopyJSON(objDef)
	schemadefaulting.Default(defaultedDef, v.structural)
	depScanDef := mustNestedMap(t, mustFirstSliceMap(t, mustNestedMap(t, defaultedDef, "spec"), "triggers"), "dependencyScan")
	if got := mustInt64Value(t, depScanDef["maxConcurrentPRs"]); got != int64(DefaultMaxConcurrentPRs) {
		t.Fatalf("default maxConcurrentPRs = %d, want %d", got, DefaultMaxConcurrentPRs)
	}
	if got := mustInt64Value(t, depScanDef["fanOutThreshold"]); got != int64(DefaultFanOutThreshold) {
		t.Fatalf("default fanOutThreshold = %d, want %d", got, DefaultFanOutThreshold)
	}
	if got := mustInt64Value(t, depScanDef["canaryCount"]); got != int64(DefaultCanaryCount) {
		t.Fatalf("default canaryCount = %d, want %d", got, DefaultCanaryCount)
	}
	if got := depScanDef["interval"]; got != "6h" {
		t.Fatalf("default interval = %v, want 6h", got)
	}
	dsDef := pbDef.Spec.Triggers[0].DependencyScan
	if dsDef.EffectiveInterval() != DefaultDependencyScanInterval ||
		dsDef.EffectiveMaxConcurrentPRs() != DefaultMaxConcurrentPRs ||
		dsDef.EffectiveFanOutThreshold() != DefaultFanOutThreshold ||
		dsDef.EffectiveCanaryCount() != DefaultCanaryCount ||
		dsDef.Groups[0].EffectiveMinimumGroupSize() != DefaultDependencyGroupMinimumSize {
		t.Fatalf("Effective* defaults mismatch")
	}

	// 3. Invalid cases: multiple trigger sources, empty trigger, unknown manager, empty group.
	invalidCases := []struct {
		name     string
		triggers []any
	}{
		{
			name:     "empty trigger",
			triggers: []any{map[string]any{"name": "empty"}},
		},
		{
			name: "two trigger sources set",
			triggers: []any{
				map[string]any{
					"name":           "both",
					"cron":           map[string]any{"schedule": "0 * * * *"},
					"dependencyScan": map[string]any{},
				},
			},
		},
		{
			name: "unknown dependency manager",
			triggers: []any{
				map[string]any{
					"dependencyScan": map[string]any{
						"managers": []any{"unknown-manager"},
					},
				},
			},
		},
		{
			name: "group without matchPackages or patterns",
			triggers: []any{
				map[string]any{
					"dependencyScan": map[string]any{
						"groups": []any{
							map[string]any{"name": "empty-group"},
						},
					},
				},
			},
		},
	}

	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			obj := map[string]any{
				"apiVersion": GroupVersion.String(),
				"kind":       "Playbook",
				"metadata":   map[string]any{"name": "bad-dep-pb", "namespace": "faber"},
				"spec": map[string]any{
					"prompt":   "test",
					"triggers": tc.triggers,
				},
			}
			if errs := v.validate(ctx, obj, nil); len(errs) == 0 {
				t.Fatalf("expected invalid Playbook (%s) to fail CRD validation", tc.name)
			}
		})
	}
}
