package catalog

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

var catalogRepoNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)

// InitCatalogRepo scaffolds a private or community FaberOps catalog repository
// at targetDir with inputs/, tools/, outputs/, recipes/, a valid sample recipe
// pack, index.json, README.md, and .github/workflows/validate.yaml.
func InitCatalogRepo(targetDir, name string) error {
	cleanName := strings.TrimSpace(name)
	if !catalogRepoNameRe.MatchString(cleanName) {
		return fmt.Errorf("catalog: invalid catalog name %q (must match ^[a-z0-9][a-z0-9._-]{0,63}$)", name)
	}
	cleanDir := filepath.Clean(strings.TrimSpace(targetDir))
	if cleanDir == "" || cleanDir == "." && strings.TrimSpace(targetDir) == "" {
		return errors.New("catalog: targetDir is required")
	}

	// Refuse to clobber an already-initialized catalog directory.
	if _, err := os.Stat(filepath.Join(cleanDir, "index.json")); err == nil {
		return fmt.Errorf("catalog: target directory %s already contains index.json", cleanDir)
	}

	dirs := []string{
		filepath.Join(cleanDir, string(CategoryInputs)),
		filepath.Join(cleanDir, string(CategoryTools)),
		filepath.Join(cleanDir, string(CategoryOutputs)),
		filepath.Join(cleanDir, string(CategoryRecipes), "sample-health-watch", "evals"),
		filepath.Join(cleanDir, ".github", "workflows"),
	}
	for _, d := range dirs {
		if err := os.MkdirAll(d, 0o750); err != nil {
			return fmt.Errorf("catalog: create directory %s: %w", d, err)
		}
	}

	files := map[string]string{
		filepath.Join(string(CategoryInputs), ".gitkeep"):                                           "",
		filepath.Join(string(CategoryTools), ".gitkeep"):                                            "",
		filepath.Join(string(CategoryOutputs), ".gitkeep"):                                          "",
		filepath.Join(string(CategoryRecipes), "sample-health-watch", "pack.yaml"):                  scaffoldSamplePackYAML(cleanName),
		filepath.Join(string(CategoryRecipes), "sample-health-watch", "template.yaml"):              scaffoldSampleTemplateYAML(),
		filepath.Join(string(CategoryRecipes), "sample-health-watch", "README.md"):                  scaffoldSampleReadmeMD(),
		filepath.Join(string(CategoryRecipes), "sample-health-watch", "evals", "healthy-noop.yaml"): scaffoldSampleEvalYAML(),
		"README.md": scaffoldCatalogReadmeMD(cleanName),
		filepath.Join(".github", "workflows", "validate.yaml"): scaffoldValidateWorkflowYAML(),
	}

	for rel, content := range files {
		full := filepath.Join(cleanDir, rel)
		if err := writeFileAtomic(full, []byte(content), 0o600); err != nil {
			return fmt.Errorf("catalog: write %s: %w", full, err)
		}
	}

	if _, err := WriteIndexFile(cleanDir, cleanName, "0.1.0"); err != nil {
		return fmt.Errorf("catalog: generate index.json: %w", err)
	}
	return nil
}

func scaffoldSamplePackYAML(catalogName string) string {
	return fmt.Sprintf(`apiVersion: catalog.faberops.dev/v1alpha1
kind: CatalogPack
metadata:
  name: sample-health-watch
  category: recipes
  version: 0.1.0
  title: Sample Workload Health Watch
  description: Starter read-only recipe watching Deployment readiness with a zero-cost Kubernetes preCheck.
  tags:
    - starter
    - readonly
    - health
  maintainers:
    - %s
spec:
  minFaberVersion: "v2.0.0"
  tier: readonly
  defaultTrustMode: Observe
  parameters:
    - name: namespace
      description: Namespace where the Playbook is installed
      default: faber
    - name: targetNamespace
      description: Namespace of the workload Deployment to watch
      required: true
      default: default
    - name: appLabel
      description: Value of the app label selector on target Deployments
      required: true
      default: sample-app
  requiredRBAC:
    read:
      - apiGroups: [""]
        resources: ["pods", "events"]
        verbs: ["get", "list"]
      - apiGroups: ["apps"]
        resources: ["deployments"]
        verbs: ["get", "list"]
  requiredSecrets: []
`, catalogName)
}

func scaffoldSampleTemplateYAML() string {
	return `apiVersion: faberops.dev/v1beta1
kind: Playbook
metadata:
  name: sample-health-watch
  namespace: {{ .namespace }}
spec:
  version: "0.1.0"
  description: Read-only workload health watch checking Deployment readiness before waking the LLM.
  triggers:
    - name: periodic-health-check
      cron:
        schedule: "*/15 * * * *"
        concurrencyPolicy: Forbid
  preChecks:
    - name: deployment-ready
      kubernetes:
        apiVersion: apps/v1
        kind: Deployment
        namespace: {{ .targetNamespace }}
        labelSelector:
          matchLabels:
            app: {{ .appLabel }}
        passWhen: 'count > 0 && items.all(d, has(d.status.availableReplicas) && d.status.availableReplicas == d.spec.replicas)'
  prompt: |
    Investigate degraded Deployment replicas in the target namespace using read-only Kubernetes tools.
    Return a concise root cause summary and choose action "notify" if operator intervention is required or "noop" if healthy.
  outputSchema:
    type: object
    additionalProperties: false
    required:
      - action
      - summary
    properties:
      action:
        type: string
        enum:
          - notify
          - noop
      summary:
        type: string
  actions:
    - name: notify-degraded
      kind: notify
      ceiling: Observe
  routes:
    - name: notify-degraded
      when: 'output.action == "notify"'
      action: notify-degraded
`
}

func scaffoldSampleReadmeMD() string {
	return `# Sample Workload Health Watch

Starter read-only recipe pack demonstrating ` + "`pack.yaml`" + `, parameterized ` + "`template.yaml`" + `, and offline ` + "`evals/`" + ` fixtures.

## Parameters

- ` + "`namespace`" + `: namespace where the ` + "`Playbook`" + ` is installed (default ` + "`faber`" + `)
- ` + "`targetNamespace`" + `: namespace containing the target Deployment (default ` + "`default`" + `)
- ` + "`appLabel`" + `: ` + "`app`" + ` label value selecting the target Deployment (default ` + "`sample-app`" + `)
`
}

func scaffoldSampleEvalYAML() string {
	return `name: sample-health-watch-healthy-noop
description: Deterministic preCheck short-circuits healthy Deployments with zero LLM steps and zero cost.
triggerSource: cron
playbook:
  apiVersion: faberops.dev/v1beta1
  kind: Playbook
  metadata:
    name: sample-health-watch
    namespace: faber
  spec:
    prompt: Investigate degraded Deployment replicas.
    preChecks:
      - name: deployment-ready
        kubernetes:
          apiVersion: apps/v1
          kind: Deployment
          namespace: default
          labelSelector:
            matchLabels:
              app: sample-app
          passWhen: 'count > 0 && items.all(d, has(d.status.availableReplicas) && d.status.availableReplicas == d.spec.replicas)'
automation:
  apiVersion: faberops.dev/v1beta1
  kind: Automation
  metadata:
    name: sample-health-watch
    namespace: faber
  spec:
    playbookRef:
      name: sample-health-watch
    trust: Observe
    overrides:
      model: opencode-go/deepseek-v4.1-flash
mockK8s:
  objects:
    - apiVersion: apps/v1
      kind: Deployment
      metadata:
        name: sample-app
        namespace: default
        labels:
          app: sample-app
      spec:
        replicas: 2
      status:
        replicas: 2
        readyReplicas: 2
        availableReplicas: 2
assertions:
  expectedPhase: Succeeded
  expectedAction: noop
  expectedSteps: 0
  expectZeroCost: true
  expectPreCheckPassed: true
  expectPreCheckShortCircuited: true
`
}

func scaffoldCatalogReadmeMD(catalogName string) string {
	return fmt.Sprintf(`# %s

FaberOps catalog repository containing reusable Inputs, Tools, Outputs, and Recipes for Faber.

## Layout

- `+"`inputs/`"+`: reusable triggers, deterministic pre-checks, and failure signature packs
- `+"`tools/`"+`: reusable `+"`ToolProfile`"+` bundles (MCP servers, K8s read-only scopes, sandbox validators)
- `+"`outputs/`"+`: reusable `+"`ActionProfile`"+` and `+"`NotificationProfile`"+` bundles
- `+"`recipes/`"+`: end-to-end `+"`PolicyTemplate`"+` and `+"`MaintenancePolicy`"+` blueprints
- `+"`index.json`"+`: generated catalog index manifest

## Local Workflow

Validate all packs against Faber CRD schemas, CEL rules, RE2 regexes, secret scans, and RW safety gates:

`+"```bash"+`
faberctl catalog validate .
`+"```"+`

Run offline eval fixtures:

`+"```bash"+`
faberctl catalog test .
`+"```"+`

Publish the catalog bundle as a versioned OCI artifact:

`+"```bash"+`
faberctl catalog publish . oci://registry.example.com/%s:0.1.0
`+"```"+`
`, catalogName, catalogName)
}

func scaffoldValidateWorkflowYAML() string {
	return `name: Validate Catalog

on:
  pull_request:
  push:
    branches:
      - main

permissions:
  contents: read

jobs:
  validate:
    runs-on: ubuntu-latest
    steps:
      - name: Checkout repository
        uses: actions/checkout@v4

      - name: Install faberctl
        run: |
          echo "Install faberctl from your release mirror or GitHub Releases before running validation."
          command -v faberctl

      - name: Validate catalog packs
        run: faberctl catalog validate .

      - name: Run catalog eval fixtures
        run: faberctl catalog test .
`
}
