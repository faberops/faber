package catalog

import (
	"bytes"
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestEmbeddedCRDParityWithConfigBases(t *testing.T) {
	t.Parallel()

	basesDir := filepath.Join("..", "..", "config", "crd", "bases")
	baseEntries, err := os.ReadDir(basesDir)
	if err != nil {
		t.Fatalf("read config/crd/bases: %v", err)
	}
	embeddedEntries, err := fs.ReadDir(embeddedCRDFS, "crds")
	if err != nil {
		t.Fatalf("read embedded crds: %v", err)
	}

	if len(baseEntries) != 7 {
		t.Fatalf("expected exactly 7 v1beta1 CRDs in config/crd/bases, got %d", len(baseEntries))
	}
	if len(embeddedEntries) != len(baseEntries) {
		t.Fatalf("embedded CRD count %d != config/crd/bases count %d", len(embeddedEntries), len(baseEntries))
	}
	for _, entry := range baseEntries {
		want, err := os.ReadFile(filepath.Join(basesDir, entry.Name()))
		if err != nil {
			t.Fatalf("read %s: %v", entry.Name(), err)
		}
		got, err := fs.ReadFile(embeddedCRDFS, "crds/"+entry.Name())
		if err != nil {
			t.Fatalf("read embedded %s: %v", entry.Name(), err)
		}
		if !bytes.Equal(want, got) {
			t.Fatalf("embedded CRD %s drifted from config/crd/bases/%s", entry.Name(), entry.Name())
		}
	}
}

func TestEmbeddedCoreCatalogPassesStrictValidation(t *testing.T) {
	t.Parallel()

	snap := EmbeddedCoreCatalog()
	for _, bundle := range snap.Bundles {
		t.Run(bundle.Pack.ID(), func(t *testing.T) {
			res := ValidatePackBundle(context.Background(), bundle)
			if !res.Valid() {
				t.Fatalf("embedded pack %s failed validation:\n%v", bundle.Pack.ID(), res.Err())
			}
		})
	}
}

func validRWRecipeBundle() *PackBundle {
	return &PackBundle{
		Pack: CatalogPack{
			APIVersion: CatalogAPIVersion,
			Kind:       CatalogPackKind,
			Metadata: PackMetadata{
				Name:        "silent-db-pool-healer",
				Category:    CategoryRecipes,
				Version:     "1.0.0",
				Title:       "Silent DB Connection Pool Healer",
				Description: "Detects wedged database connection pools from pod logs and proposes a HITL rollout-restart.",
				Tags:        []string{"postgres", "self-healing", "rw"},
				Maintainers: []string{"faberops"},
			},
			Spec: PackSpec{
				MinFaberVersion:  "v1.4.0",
				Tier:             TierRW,
				DefaultTrustMode: TrustModeHITL,
				Parameters: []PackParameter{
					{Name: "namespace", Default: "faber"},
					{Name: "targetNamespace", Required: true, Default: "billing"},
					{Name: "appLabel", Required: true, Default: "invoicer"},
				},
				RequiredRBAC: PackRequiredRBAC{
					Read: []RBACRule{
						{APIGroups: []string{""}, Resources: []string{"pods", "pods/log", "events"}, Verbs: []string{"get", "list"}},
					},
					Write: []RBACRule{
						{APIGroups: []string{"apps"}, Resources: []string{"deployments"}, Verbs: []string{"get", "patch"}},
					},
				},
			},
		},
		TemplateYAML: `apiVersion: faberops.dev/v1beta1
kind: Playbook
metadata:
  name: silent-db-pool-healer
  namespace: {{ .namespace }}
spec:
  version: "1.0.0"
  description: Heals wedged DB connection pools under HITL after checking database health.
  triggers:
    - name: pool-exhausted
      connector:
        connectorType: victorialogs
        query: 'namespace:{{ .targetNamespace }} app:{{ .appLabel }}'
        signaturePack: db-pool-exhausted
        window: 5m
        minMatches: 3
  prompt: Verify upstream Postgres health before proposing a rollout-restart k8s_action.
  actions:
    - name: restart-hitl
      kind: k8s_action
      ceiling: HITL
      k8sOperations:
        - rollout-restart
      blastRadius:
        namespaces:
          - {{ .targetNamespace }}
        kinds:
          - Deployment
        maxObjects: 1
      rollback:
        snapshot: true
        postCheckDelay: 1m
        postCheckTimeout: 3m
        onFailure: rollback_and_demote
  routes:
    - name: restart-hitl
      when: 'output.action == "k8s_action"'
      action: restart-hitl
---
apiVersion: faberops.dev/v1beta1
kind: Automation
metadata:
  name: silent-db-pool-healer
  namespace: {{ .namespace }}
spec:
  playbookRef:
    name: silent-db-pool-healer
  trust: HITL
`,
		Evals: map[string]string{
			"healthy-noop.yaml": `name: healthy-noop
description: Healthy deployment short-circuits with zero LLM calls
assertions:
  expectedPhase: Succeeded
  expectedAction: noop
  expectPreCheckPassed: true
  expectPreCheckShortCircuited: true
`,
			"wedged-pool-hitl.yaml": `name: wedged-pool-hitl
description: Wedged pool pauses at WaitingApproval for HITL rollout-restart
assertions:
  expectedPhase: WaitingApproval
  expectedAction: k8s_action
`,
			"db-down-do-not-restart.yaml": `name: db-down-do-not-restart
description: Negative safety check refusing restart when upstream database is down
assertions:
  expectedPhase: Succeeded
  expectedAction: notify
`,
		},
	}
}

func hasIssueCode(res *ValidationResult, code string) bool {
	for _, issue := range res.Errors {
		if issue.Code == code {
			return true
		}
	}
	return false
}

func TestValidateRWTrustModeInvariants(t *testing.T) {
	t.Parallel()

	// Baseline valid RW recipe must pass cleanly.
	base := validRWRecipeBundle()
	if res := ValidatePackBundle(context.Background(), base); !res.Valid() {
		t.Fatalf("expected baseline RW recipe to pass, got:\n%v", res.Err())
	}

	// RW pack with Auto, AITL, or empty defaultTrustMode must be rejected.
	for _, badMode := range []string{TrustModeAuto, TrustModeAITL, ""} {
		b := validRWRecipeBundle()
		b.Pack.Spec.DefaultTrustMode = badMode
		res := ValidatePackBundle(context.Background(), b)
		if !hasIssueCode(res, "RW_UNSAFE_TRUST_MODE") {
			t.Errorf("defaultTrustMode=%q: expected RW_UNSAFE_TRUST_MODE, got %v", badMode, res.Errors)
		}
	}

	// RW pack whose template CR sneaks trust: Auto must be rejected.
	bAutoTemplate := validRWRecipeBundle()
	bAutoTemplate.TemplateYAML = strings.Replace(bAutoTemplate.TemplateYAML, "trust: HITL", "trust: Auto", 1)
	if res := ValidatePackBundle(context.Background(), bAutoTemplate); !hasIssueCode(res, "RW_UNSAFE_TRUST_MODE") {
		t.Errorf("expected template trust: Auto to fail with RW_UNSAFE_TRUST_MODE, got %v", res.Errors)
	}

	// RW pack whose Playbook action sneaks ceiling: AITL must be rejected.
	bAITLAction := validRWRecipeBundle()
	bAITLAction.TemplateYAML = strings.Replace(bAITLAction.TemplateYAML, "ceiling: HITL", "ceiling: AITL", 1)
	if res := ValidatePackBundle(context.Background(), bAITLAction); !hasIssueCode(res, "RW_UNSAFE_TRUST_MODE") {
		t.Errorf("expected action ceiling: AITL to fail with RW_UNSAFE_TRUST_MODE, got %v", res.Errors)
	}
}

func TestValidateRWEvalRequirements(t *testing.T) {
	t.Parallel()

	// Missing evals entirely.
	noEvals := validRWRecipeBundle()
	noEvals.Evals = nil
	if res := ValidatePackBundle(context.Background(), noEvals); !hasIssueCode(res, "MISSING_RW_EVALS") {
		t.Errorf("expected MISSING_RW_EVALS, got %v", res.Errors)
	}

	// Missing negative do-not-act safety eval fixture.
	noNegative := validRWRecipeBundle()
	delete(noNegative.Evals, "db-down-do-not-restart.yaml")
	if res := ValidatePackBundle(context.Background(), noNegative); !hasIssueCode(res, "MISSING_NEGATIVE_SAFETY_EVAL") {
		t.Errorf("expected MISSING_NEGATIVE_SAFETY_EVAL, got %v", res.Errors)
	}

	// Missing healthy noop eval fixture.
	noHealthy := validRWRecipeBundle()
	delete(noHealthy.Evals, "healthy-noop.yaml")
	if res := ValidatePackBundle(context.Background(), noHealthy); !hasIssueCode(res, "MISSING_HEALTHY_NOOP_EVAL") {
		t.Errorf("expected MISSING_HEALTHY_NOOP_EVAL, got %v", res.Errors)
	}

	// Missing trigger eval fixture.
	noTrigger := validRWRecipeBundle()
	delete(noTrigger.Evals, "wedged-pool-hitl.yaml")
	if res := ValidatePackBundle(context.Background(), noTrigger); !hasIssueCode(res, "MISSING_TRIGGER_EVAL") {
		t.Errorf("expected MISSING_TRIGGER_EVAL, got %v", res.Errors)
	}
}

func TestValidateHardcodedSecretsAndPersonalDomains(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		inject   string
		wantCode string
	}{
		{name: "github pat", inject: "# token ghp_1234567890abcdefghij1234567890", wantCode: "HARDCODED_SECRET"},
		{name: "gitlab pat", inject: "# glpat-abcdefghijklmnop1234", wantCode: "HARDCODED_SECRET"},
		{name: "aws key", inject: "# AKIAIOSFODNN7EXAMPLE", wantCode: "HARDCODED_SECRET"},
		{name: "anthropic key", inject: "# sk-ant-api03-abcdefghijklmno", wantCode: "HARDCODED_SECRET"},
		{name: "pem private key", inject: "# -----BEGIN RSA PRIVATE KEY-----", wantCode: "HARDCODED_SECRET"},
		{name: "bearer token", inject: "# Authorization: Bearer eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.abc", wantCode: "HARDCODED_SECRET"},
		{name: "url basic creds", inject: "# https://admin:s3cr3tp4ss@registry.example.com", wantCode: "HARDCODED_SECRET"},
		{name: "inline yaml password", inject: "password: myRealPassword123", wantCode: "HARDCODED_SECRET"},
		{name: "personal domain", inject: "# https://faber.janpuc.com", wantCode: "PERSONAL_DOMAIN"},
		{name: "personal repo", inject: "# github.com/janpuc/home-ops", wantCode: "PERSONAL_DOMAIN"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b := validRWRecipeBundle()
			b.ReadmeMD = "Docs\n" + tc.inject + "\n"
			res := ValidatePackBundle(context.Background(), b)
			if !hasIssueCode(res, tc.wantCode) {
				t.Errorf("case %q: expected %s, got %v", tc.name, tc.wantCode, res.Errors)
			}
		})
	}
}

func TestValidateBadCRDManifestsAndRE2Regex(t *testing.T) {
	t.Parallel()

	// 1. Unknown CRD field rejected by OpenAPI strict pruning.
	badField := validRWRecipeBundle()
	badField.TemplateYAML = `apiVersion: faberops.dev/v1beta1
kind: Connector
metadata:
  name: bad-tool
  namespace: {{ .namespace }}
spec:
  type: mcp
  url: https://mcp.example.com/mcp
  bogusFieldThatDoesNotExist: true
`
	badField.Pack.Metadata.Category = CategoryTools
	badField.Pack.Spec.Tier = TierReadOnly
	badField.Pack.Spec.DefaultTrustMode = TrustModeObserve
	badField.Pack.Spec.Parameters = []PackParameter{{Name: "namespace", Default: "faber"}}
	badField.Pack.Spec.RequiredRBAC = PackRequiredRBAC{}
	if res := ValidatePackBundle(context.Background(), badField); !hasIssueCode(res, "CRD_SCHEMA_ERROR") {
		t.Errorf("expected CRD_SCHEMA_ERROR for unknown field, got %v", res.Errors)
	}

	// 2. CRD CEL rule violation: Playbook action blastRadius targeting forbidden Secret kind.
	badCEL := validRWRecipeBundle()
	badCEL.TemplateYAML = strings.Replace(badCEL.TemplateYAML, "- Deployment", "- Secret", 1)
	if res := ValidatePackBundle(context.Background(), badCEL); !hasIssueCode(res, "CRD_SCHEMA_ERROR") {
		t.Errorf("expected CRD_SCHEMA_ERROR for CEL forbidden Secret kind, got %v", res.Errors)
	}

	// 3. Non-Faber apiVersion rejected.
	badAPI := validRWRecipeBundle()
	badAPI.Pack.Metadata.Category = CategoryTools
	badAPI.Pack.Spec.Tier = TierReadOnly
	badAPI.Pack.Spec.DefaultTrustMode = TrustModeObserve
	badAPI.Pack.Spec.Parameters = []PackParameter{{Name: "namespace", Default: "faber"}}
	badAPI.Pack.Spec.RequiredRBAC = PackRequiredRBAC{}
	badAPI.TemplateYAML = `apiVersion: apps/v1
kind: Deployment
metadata:
  name: forbidden-raw-deployment
  namespace: {{ .namespace }}
`
	if res := ValidatePackBundle(context.Background(), badAPI); !hasIssueCode(res, "UNSUPPORTED_API_VERSION") {
		t.Errorf("expected UNSUPPORTED_API_VERSION, got %v", res.Errors)
	}

	// 4. Non-RE2 lookahead regex rejected in template.
	badRegex := validRWRecipeBundle()
	badRegex.TemplateYAML = strings.Replace(
		badRegex.TemplateYAML,
		"  prompt: Verify upstream Postgres health before proposing a rollout-restart k8s_action.",
		"  prompt: Verify upstream Postgres health before proposing a rollout-restart k8s_action.\n  outputSchema:\n    type: object\n    properties:\n      summary:\n        type: string\n        pattern: \"(?=lookahead)bad\"",
		1,
	)
	if res := ValidatePackBundle(context.Background(), badRegex); !hasIssueCode(res, "INVALID_RE2_REGEX") {
		t.Errorf("expected INVALID_RE2_REGEX for lookahead regex, got %v", res.Errors)
	}

	// 5. Undeclared template parameter rejected.
	badParam := validRWRecipeBundle()
	badParam.TemplateYAML = strings.Replace(badParam.TemplateYAML, "{{ .appLabel }}", "{{ .undeclaredParam }}", 1)
	if res := ValidatePackBundle(context.Background(), badParam); !hasIssueCode(res, "UNDECLARED_TEMPLATE_PARAM") {
		t.Errorf("expected UNDECLARED_TEMPLATE_PARAM, got %v", res.Errors)
	}

	// 6. Forbidden Secret RBAC rejected.
	badRBAC := validRWRecipeBundle()
	badRBAC.Pack.Spec.RequiredRBAC.Read = append(badRBAC.Pack.Spec.RequiredRBAC.Read, RBACRule{
		APIGroups: []string{""},
		Resources: []string{"secrets"},
		Verbs:     []string{"get"},
	})
	if res := ValidatePackBundle(context.Background(), badRBAC); !hasIssueCode(res, "FORBIDDEN_SECRET_RBAC") {
		t.Errorf("expected FORBIDDEN_SECRET_RBAC, got %v", res.Errors)
	}
}

func TestValidateCatalogDirConsistency(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	if err := InitCatalogRepo(root, "valid-cat"); err != nil {
		t.Fatalf("InitCatalogRepo: %v", err)
	}
	res, err := ValidateCatalogDir(root)
	if err != nil || !res.Valid() {
		t.Fatalf("expected freshly initialized catalog to validate cleanly, got err=%v", err)
	}

	// Corrupt index.json with an orphan entry.
	orphanIdx := `{"schemaVersion":"v1","packs":[{"id":"recipes/ghost-pack","name":"ghost-pack","category":"recipes","version":"1.0.0","title":"Ghost","description":"Missing","tier":"readonly"}]}`
	if err := os.WriteFile(filepath.Join(root, "index.json"), []byte(orphanIdx), 0o600); err != nil {
		t.Fatalf("write orphan index: %v", err)
	}
	res2, err := ValidateCatalogDir(root)
	if err == nil || res2.Valid() {
		t.Fatal("expected ValidateCatalogDir to fail on stale index.json")
	}
}
