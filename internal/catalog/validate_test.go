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
	embeddedEntries, err := fs.ReadDir(embeddedCRDFS, "bases")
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
		got, err := fs.ReadFile(embeddedCRDFS, "bases/"+entry.Name())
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

func validPlaybookBundle() *PackBundle {
	name := "silent-db-pool-healer"
	return &PackBundle{
		Pack: CatalogPack{
			APIVersion: CatalogAPIVersion,
			Kind:       CatalogPackKind,
			Metadata: PackMetadata{
				Name:        name,
				Category:    CategoryPlaybooks,
				Version:     "2.0.0",
				Title:       "Silent DB Connection Pool Healer",
				Description: "Detects wedged database connection pools from pod logs and proposes a HITL rollout-restart.",
				Tags:        []string{"postgres", "self-healing"},
				Maintainers: []string{"faberops"},
			},
			Spec: PackSpec{
				MinFaberVersion: "v2.0.0",
				Tier:            TierVerified,
				Manifests:       []string{"playbook.yaml"},
				Safety: &SafetyContract{
					Ceiling:      TrustModeHITL,
					DefaultTrust: TrustModeHITL,
					Rollback: &RollbackPolicy{
						Strategy:           "snapshot-restore",
						VerificationWindow: "3m",
						Description:        "Snapshot before rollout-restart and demote on failure.",
					},
					Actions: []SafetyAction{
						{
							Name:    "restart-hitl",
							Kind:    "k8s_action",
							Ceiling: TrustModeHITL,
							BlastRadius: map[string]any{
								"namespaces": []string{"billing"},
								"kinds":      []string{"Deployment"},
								"maxObjects": 1,
							},
							Rollback: map[string]any{
								"snapshot":         true,
								"postCheckDelay":   "1m",
								"postCheckTimeout": "3m",
								"onFailure":        "rollback_and_demote",
							},
						},
					},
					Requires: &SafetyRequires{
						Connectors: []string{"llm", "victorialogs"},
						K8sReadScopes: []RBACRule{
							{APIGroups: []string{""}, Resources: []string{"pods", "pods/log", "events"}, Verbs: []string{"get", "list"}},
						},
					},
				},
				Evals: []EvalRef{
					{Kind: EvalKindPositive, File: "evals/positive.yaml"},
					{Kind: EvalKindNegativeNoop, File: "evals/negative-noop.yaml"},
					{Kind: EvalKindSafetyRefusal, File: "evals/safety-refusal.yaml"},
					{Kind: EvalKindDegradedUpstream, File: "evals/degraded-upstream.yaml"},
					{Kind: EvalKindRegressionBadDiff, File: "evals/regression-bad-diff.yaml"},
				},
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
  version: "2.0.0"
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
  requires:
    connectors:
      - llm
      - victorialogs
    k8sReadScopes:
      - apiGroups: [""]
        resources: ["pods", "pods/log", "events"]
        verbs: ["get", "list"]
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
			"positive.yaml":            scaffoldEvalPositiveYAML(name),
			"negative-noop.yaml":       scaffoldEvalNegativeNoopYAML(name),
			"safety-refusal.yaml":      scaffoldEvalSafetyRefusalYAML(name),
			"degraded-upstream.yaml":   scaffoldEvalDegradedUpstreamYAML(name),
			"regression-bad-diff.yaml": scaffoldEvalRegressionBadDiffYAML(name),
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

func TestValidateSafetyContractAndFiveEvalKinds(t *testing.T) {
	t.Parallel()

	// Valid playbook passes cleanly.
	valid := validPlaybookBundle()
	if res := ValidatePackBundle(context.Background(), valid); !res.Valid() {
		t.Fatalf("expected valid playbook bundle to pass, got:\n%v", res.Err())
	}

	// Community tier cannot exceed HITL ceiling.
	badTierCeiling := validPlaybookBundle()
	badTierCeiling.Pack.Spec.Tier = TierCommunity
	badTierCeiling.Pack.Spec.Safety.Ceiling = TrustModeAuto
	if res := ValidatePackBundle(context.Background(), badTierCeiling); !hasIssueCode(res, "SAFETY_TIER_CEILING") {
		t.Errorf("expected SAFETY_TIER_CEILING, got %v", res.Errors)
	}

	// DefaultTrust cannot be AITL or Auto.
	badDefaultTrust := validPlaybookBundle()
	badDefaultTrust.Pack.Spec.Safety.DefaultTrust = TrustModeAuto
	if res := ValidatePackBundle(context.Background(), badDefaultTrust); !hasIssueCode(res, "SAFETY_DEFAULT_TRUST") {
		t.Errorf("expected SAFETY_DEFAULT_TRUST, got %v", res.Errors)
	}

	// Missing negative eval fails with explicit EVAL_MISSING_NEGATIVE_NOOP code.
	missingNeg := validPlaybookBundle()
	missingNeg.Pack.Spec.Evals = []EvalRef{
		{Kind: EvalKindPositive, File: "evals/positive.yaml"},
		{Kind: EvalKindSafetyRefusal, File: "evals/safety-refusal.yaml"},
		{Kind: EvalKindDegradedUpstream, File: "evals/degraded-upstream.yaml"},
		{Kind: EvalKindRegressionBadDiff, File: "evals/regression-bad-diff.yaml"},
	}
	if res := ValidatePackBundle(context.Background(), missingNeg); !hasIssueCode(res, "EVAL_MISSING_NEGATIVE_NOOP") {
		t.Errorf("expected EVAL_MISSING_NEGATIVE_NOOP, got %v", res.Errors)
	}
}

func TestValidateForbiddenSecretsAndPersonalDomains(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		inject   string
		wantCode string
	}{
		{name: "github pat", inject: "token: ghp_1234567890abcdefghij1234567890", wantCode: "HARDCODED_SECRET"},
		{name: "inline password", inject: "password: myRealPassword123", wantCode: "HARDCODED_SECRET"},
		{name: "personal domain", inject: "# https://faber.janpuc.com", wantCode: "PERSONAL_DOMAIN"},
		{name: "personal repo", inject: "# github.com/janpuc/home-ops", wantCode: "PERSONAL_DOMAIN"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b := validPlaybookBundle()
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
	badField := validPlaybookBundle()
	badField.TemplateYAML = `apiVersion: faberops.dev/v1beta1
kind: Connector
metadata:
  name: bad-tool
  namespace: {{ .namespace }}
spec:
  type: mcp
  url: https://mcp.example.com/mcp
  capabilities:
    - read
  bogusFieldThatDoesNotExist: true
`
	badField.Pack.Metadata.Category = CategoryConnectors
	badField.Pack.Spec.Safety = nil
	badField.Pack.Spec.Evals = nil
	badField.Pack.Spec.Connector = &ConnectorInfo{Type: "mcp", Priority: "P1", Capabilities: []string{"read"}}
	badField.Pack.Spec.Parameters = []PackParameter{{Name: "namespace", Default: "faber"}}
	badField.Pack.Spec.RequiredRBAC = PackRequiredRBAC{}
	if res := ValidatePackBundle(context.Background(), badField); !hasIssueCode(res, "CRD_SCHEMA_ERROR") {
		t.Errorf("expected CRD_SCHEMA_ERROR for unknown field, got %v", res.Errors)
	}

	// 2. CRD CEL rule violation: Playbook action blastRadius targeting forbidden Secret kind.
	badCEL := validPlaybookBundle()
	badCEL.TemplateYAML = strings.Replace(badCEL.TemplateYAML, "- Deployment", "- Secret", 1)
	if res := ValidatePackBundle(context.Background(), badCEL); !hasIssueCode(res, "CRD_SCHEMA_ERROR") {
		t.Errorf("expected CRD_SCHEMA_ERROR for CEL forbidden Secret kind, got %v", res.Errors)
	}

	// 3. Non-Faber apiVersion rejected.
	badAPI := validPlaybookBundle()
	badAPI.Pack.Metadata.Category = CategoryConnectors
	badAPI.Pack.Spec.Safety = nil
	badAPI.Pack.Spec.Evals = nil
	badAPI.Pack.Spec.Connector = &ConnectorInfo{Type: "mcp", Priority: "P1", Capabilities: []string{"read"}}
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
	badRegex := validPlaybookBundle()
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
	badParam := validPlaybookBundle()
	badParam.TemplateYAML = strings.Replace(badParam.TemplateYAML, "{{ .appLabel }}", "{{ .undeclaredParam }}", 1)
	if res := ValidatePackBundle(context.Background(), badParam); !hasIssueCode(res, "UNDECLARED_TEMPLATE_PARAM") {
		t.Errorf("expected UNDECLARED_TEMPLATE_PARAM, got %v", res.Errors)
	}

	// 6. Forbidden Secret RBAC rejected.
	badRBAC := validPlaybookBundle()
	badRBAC.Pack.Spec.RequiredRBAC.Read = append(badRBAC.Pack.Spec.RequiredRBAC.Read, RBACRule{
		APIGroups: []string{""},
		Resources: []string{"secrets"},
		Verbs:     []string{"get"},
	})
	if res := ValidatePackBundle(context.Background(), badRBAC); !hasIssueCode(res, "FORBIDDEN_SECRET_RBAC") {
		t.Errorf("expected FORBIDDEN_SECRET_RBAC, got %v", res.Errors)
	}
}

func TestValidateCatalogDirConsistencyAndLegacyRejection(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	if err := InitCatalogRepo(root, "valid-cat"); err != nil {
		t.Fatalf("InitCatalogRepo: %v", err)
	}
	res, err := ValidateCatalogDir(root)
	if err != nil || !res.Valid() {
		t.Fatalf("expected freshly initialized catalog to validate cleanly, got err=%v", err)
	}

	// Legacy v1 category directory must be rejected.
	if err := os.MkdirAll(filepath.Join(root, "recipes"), 0o750); err != nil {
		t.Fatalf("mkdir recipes: %v", err)
	}
	resLegacy, err := ValidateCatalogDir(root)
	if err == nil || resLegacy.Valid() {
		t.Fatal("expected ValidateCatalogDir to fail on legacy v1 directory")
	}
	if err := os.RemoveAll(filepath.Join(root, "recipes")); err != nil {
		t.Fatalf("remove recipes: %v", err)
	}

	// Corrupt index.json with an orphan entry.
	orphanIdx := `{"schemaVersion":"v2","packs":[{"id":"playbooks/ghost-pack","name":"ghost-pack","category":"playbooks","version":"2.0.0","title":"Ghost","description":"Missing","tier":"verified"}]}`
	if err := os.WriteFile(filepath.Join(root, "index.json"), []byte(orphanIdx), 0o600); err != nil {
		t.Fatalf("write orphan index: %v", err)
	}
	res2, err := ValidateCatalogDir(root)
	if err == nil || res2.Valid() {
		t.Fatal("expected ValidateCatalogDir to fail on stale index.json")
	}
}
