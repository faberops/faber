package standalone

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/store"
)

func TestLoadConfigDefaultsAndSecretResolution(t *testing.T) {
	dir := t.TempDir()
	secretFile := filepath.Join(dir, "github_token")
	if err := os.WriteFile(secretFile, []byte("ghp_file_secret_123\n"), 0o600); err != nil {
		t.Fatalf("write secret file: %v", err)
	}
	webhookFile := filepath.Join(dir, "webhook_secret")
	if err := os.WriteFile(webhookFile, []byte("whsec_from_file\r\n"), 0o600); err != nil {
		t.Fatalf("write webhook secret: %v", err)
	}

	cfgPath := filepath.Join(dir, "faber.yaml")
	yamlBody := `
secrets:
  shared-creds:
    data:
      staticKey: "literal-value"
    fromEnv:
      envKey: "TEST_ENV_SECRET"
    fromFile:
      fileKey: "./webhook_secret"

connectors:
  - name: default-llm
    type: llm
    default: true
    url: https://api.openai.com/v1
    apiKeyEnv: OPENAI_API_KEY
    config:
      protocol: openai
      defaultModel: gpt-5-mini
  - name: alerts-out
    type: webhook
    url: https://hooks.example.com/faber
    secretRef:
      name: shared-creds
      key: fileKey

repositories:
  - name: home-ops
    provider: github
    owner: faberops
    repo: home-ops
    tokenFile: "./github_token"
    guardrails:
      maxChangedFiles: 10

trustPolicies:
  - name: default-guard
    defaultTrust: HITL
    budget:
      maxActionsPerDay: 20
      maxCostUsdPerDay: "5.00"
    changeWindows:
      - name: weekend-freeze
        daysOfWeek: ["Sat", "Sun"]
        startHour: 0
        endHour: 23
        timezone: "UTC"
    approvers:
      minVotes: 1
      allowedActors: ["alice@example.com"]

playbooks:
  - name: health-check
    spec:
      prompt: "Investigate service health."
      actions:
        - name: notify-ops
          kind: notify
          ceiling: Observe
      routes:
        - name: brief
          when: "true"
          action: notify-ops

automations:
  - name: hourly-check
    playbook: health-check
    connectors: ["alerts-out"]
    repositories: ["home-ops"]
    trust: Observe
    triggers:
      - name: hourly
        cron:
          schedule: "0 * * * *"
`
	if err := os.WriteFile(cfgPath, []byte(yamlBody), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	env := map[string]string{
		"TEST_ENV_SECRET": "env-secret-value",
		"OPENAI_API_KEY":  "sk-openai-test",
	}
	bundle, err := LoadConfig(cfgPath, LoadOptions{
		LookupEnv: func(k string) (string, bool) {
			v, ok := env[k]
			return v, ok
		},
	})
	if err != nil {
		t.Fatalf("LoadConfig failed: %v", err)
	}

	if bundle.Config.Namespace != DefaultNamespace {
		t.Fatalf("expected default namespace %q, got %q", DefaultNamespace, bundle.Config.Namespace)
	}
	if bundle.Config.Server.APIAddr != DefaultAPIAddr {
		t.Fatalf("expected default apiAddr %q, got %q", DefaultAPIAddr, bundle.Config.Server.APIAddr)
	}
	if bundle.Config.Store.Driver != store.DriverSQLite || bundle.Config.Store.SQLitePath != DefaultSQLitePath {
		t.Fatalf("unexpected store defaults: %+v", bundle.Config.Store)
	}
	if !bundle.MemoryEnabled || !bundle.LearningEnabled || !bundle.UIEnabled {
		t.Fatalf("expected memory, learning, and UI enabled by default")
	}
	if bundle.CatalogRefreshInterval != 15*time.Minute {
		t.Fatalf("expected 15m catalog refresh, got %v", bundle.CatalogRefreshInterval)
	}

	// Verify synthesized secrets (shared-creds, faber-conn-default-llm, faber-repo-home-ops).
	secByName := make(map[string]map[string]string)
	for _, s := range bundle.Secrets {
		m := make(map[string]string, len(s.Data))
		for k, v := range s.Data {
			m[k] = string(v)
		}
		secByName[s.Name] = m
	}
	if got := secByName["shared-creds"]["staticKey"]; got != "literal-value" {
		t.Fatalf("unexpected staticKey: %q", got)
	}
	if got := secByName["shared-creds"]["envKey"]; got != "env-secret-value" {
		t.Fatalf("unexpected envKey: %q", got)
	}
	if got := secByName["shared-creds"]["fileKey"]; got != "whsec_from_file" {
		t.Fatalf("unexpected fileKey (expected newline trimmed): %q", got)
	}
	if got := secByName["faber-conn-default-llm"]["apiKey"]; got != "sk-openai-test" {
		t.Fatalf("unexpected connector shorthand secret: %q", got)
	}
	if got := secByName["faber-repo-home-ops"]["token"]; got != "ghp_file_secret_123" {
		t.Fatalf("unexpected repo shorthand secret: %q", got)
	}

	// Verify LLM model key mirroring (defaultModel -> model).
	if bundle.Connectors[0].Spec.Config["model"] != "gpt-5-mini" {
		t.Fatalf("expected connector config.model mirrored to gpt-5-mini, got %+v", bundle.Connectors[0].Spec.Config)
	}

	// Verify TrustPolicy aliases.
	if len(bundle.TrustPolicies) != 1 {
		t.Fatalf("expected 1 trustPolicy, got %d", len(bundle.TrustPolicies))
	}
	tp := bundle.TrustPolicies[0]
	if tp.Spec.DefaultCeiling != faberv1beta1.TrustLevelHITL {
		t.Fatalf("expected HITL ceiling, got %s", tp.Spec.DefaultCeiling)
	}
	if tp.Spec.Budgets == nil || tp.Spec.Budgets.MaxActionsPerDay != 20 {
		t.Fatalf("expected budget alias mapped, got %+v", tp.Spec.Budgets)
	}
	if len(tp.Spec.ChangeFreeze) != 1 || tp.Spec.ChangeFreeze[0].Name != "weekend-freeze" {
		t.Fatalf("expected changeWindows alias mapped, got %+v", tp.Spec.ChangeFreeze)
	}

	// Verify Automation inline trigger cloned the playbook without mutating the base playbook.
	if len(bundle.Playbooks) != 2 {
		t.Fatalf("expected 2 playbooks (base + automation-scoped trigger clone), got %d", len(bundle.Playbooks))
	}
	if len(bundle.Playbooks[0].Spec.Triggers) != 0 {
		t.Fatalf("expected base playbook untouched, got %d triggers", len(bundle.Playbooks[0].Spec.Triggers))
	}
	if bundle.Automations[0].Spec.PlaybookRef.Name != "health-check--hourly-check" {
		t.Fatalf("expected automation referencing cloned playbook, got %s", bundle.Automations[0].Spec.PlaybookRef.Name)
	}
}

func TestLoadConfigDropInRawCatalogYAML(t *testing.T) {
	dir := t.TempDir()
	dropInDir := filepath.Join(dir, "faber.d")
	if err := os.MkdirAll(dropInDir, 0o750); err != nil {
		t.Fatalf("mkdir faber.d: %v", err)
	}

	// Main faber.yaml omits include -> should auto-discover faber.d/*.yaml.
	mainYAML := `
namespace: team-a
connectors:
  - name: default-llm
    type: llm
    default: true
    url: https://api.openai.com/v1
    apiKeyEnv: OPENAI_API_KEY
    config:
      model: gpt-5-mini
`
	if err := os.WriteFile(filepath.Join(dir, "faber.yaml"), []byte(mainYAML), 0o600); err != nil {
		t.Fatalf("write faber.yaml: %v", err)
	}

	// Drop a multi-document Kubernetes CRD YAML straight from faberops/catalog.
	catalogPack := `---
apiVersion: faberops.dev/v1beta1
kind: Playbook
metadata:
  name: catalog-cert-watch
spec:
  version: "1.0.0"
  description: "Audit certificate expiry"
  prompt: "Check certificates and summarize findings."
  triggers:
    - name: webhook-ingest
      webhook:
        path: /webhooks/cert-alerts
  actions:
    - name: notify-team
      kind: notify
      ceiling: Observe
  routes:
    - name: alert
      when: "true"
      action: notify-team
---
apiVersion: faberops.dev/v1beta1
kind: Automation
metadata:
  name: cert-watch-auto
spec:
  playbookRef:
    name: catalog-cert-watch
  trust: Observe
---
apiVersion: faberops.dev/v1beta1
kind: TrustPolicy
metadata:
  name: catalog-ceiling
spec:
  defaultCeiling: Observe
`
	if err := os.WriteFile(filepath.Join(dropInDir, "cert-watch.yaml"), []byte(catalogPack), 0o600); err != nil {
		t.Fatalf("write drop-in: %v", err)
	}

	bundle, err := LoadConfig(filepath.Join(dir, "faber.yaml"), LoadOptions{
		LookupEnv: func(k string) (string, bool) {
			if k == "OPENAI_API_KEY" {
				return "sk-catalog-test", true
			}
			return "", false
		},
	})
	if err != nil {
		t.Fatalf("LoadConfig with faber.d drop-in failed: %v", err)
	}
	if len(bundle.IncludedFiles) != 1 {
		t.Fatalf("expected 1 included file, got %v", bundle.IncludedFiles)
	}
	if len(bundle.Playbooks) != 1 || bundle.Playbooks[0].Name != "catalog-cert-watch" || bundle.Playbooks[0].Namespace != "team-a" {
		t.Fatalf("expected dropped-in Playbook defaulted to namespace team-a, got %+v", bundle.Playbooks)
	}
	if len(bundle.Automations) != 1 || bundle.Automations[0].Name != "cert-watch-auto" || bundle.Automations[0].Namespace != "team-a" {
		t.Fatalf("expected dropped-in Automation defaulted to namespace team-a, got %+v", bundle.Automations)
	}
	if len(bundle.TrustPolicies) != 1 || bundle.TrustPolicies[0].Name != "catalog-ceiling" {
		t.Fatalf("expected dropped-in TrustPolicy, got %+v", bundle.TrustPolicies)
	}
}

func TestLoadConfigValidationErrors(t *testing.T) {
	tests := []struct {
		name    string
		yaml    string
		env     map[string]string
		wantErr string
	}{
		{
			name: "missing playbook reference",
			yaml: `
connectors:
  - name: default-llm
    type: llm
    default: true
    url: https://api.openai.com/v1
    apiKeyEnv: KEY
    config:
      model: gpt-5-mini
automations:
  - name: broken-auto
    playbook: does-not-exist
    trust: Observe
`,
			env:     map[string]string{"KEY": "sk-1"},
			wantErr: "missing playbook",
		},
		{
			name: "missing env var for connector shorthand",
			yaml: `
connectors:
  - name: default-llm
    type: llm
    default: true
    url: https://api.openai.com/v1
    apiKeyEnv: UNSET_VAR
    config:
      model: gpt-5-mini
`,
			wantErr: "UNSET_VAR",
		},
		{
			name: "missing env var for named secret",
			yaml: `
secrets:
  llm:
    fromEnv:
      apiKey: MISSING_SECRET_ENV
`,
			wantErr: "MISSING_SECRET_ENV",
		},
		{
			name: "missing llm connector for automation",
			yaml: `
playbooks:
  - name: p1
    spec:
      prompt: "Check."
automations:
  - name: a1
    playbook: p1
`,
			wantErr: "no llm connector configured",
		},
		{
			name: "invalid cron expression",
			yaml: `
connectors:
  - name: default-llm
    type: llm
    default: true
    url: https://api.openai.com/v1
    apiKeyEnv: KEY
    config:
      model: gpt-5-mini
playbooks:
  - name: p1
    spec:
      prompt: "Check."
      triggers:
        - name: bad-cron
          cron:
            schedule: "not a cron"
`,
			env:     map[string]string{"KEY": "sk-1"},
			wantErr: "parse cron schedule",
		},
		{
			name: "unsupported k8s auth mode in standalone",
			yaml: `
server:
  auth:
    mode: k8s
`,
			wantErr: "server.auth.mode=k8s is not supported",
		},
		{
			name: "postgres missing DSN",
			yaml: `
store:
  driver: postgres
`,
			wantErr: "postgresDsnEnv or store.postgresDsnFile",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfgPath := filepath.Join(t.TempDir(), "faber.yaml")
			if err := os.WriteFile(cfgPath, []byte(tc.yaml), 0o600); err != nil {
				t.Fatalf("write yaml: %v", err)
			}
			_, err := LoadConfig(cfgPath, LoadOptions{
				LookupEnv: func(k string) (string, bool) {
					v, ok := tc.env[k]
					return v, ok
				},
			})
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q, got: %v", tc.wantErr, err)
			}
		})
	}
}
