#!/usr/bin/env bash
# End-to-end release verification suite for Faber running against a kind cluster.
# Executes seven sequential scenarios with zero external LLM spend:
#   1. Zero-Git Tier 0 quickstart, namespace default LLM Connector, and RBAC pre-flight
#   2. Multi-tenant isolation with rbac.namespaced=true and --watch-namespace
#   3. One-command Tier 1 agent-sandbox subchart and real Forgejo pull request
#   4. v1.4.0 Full Loop: dedicated webhook listener, $0 preCheck short-circuit,
#      log trigger + RW K8sAction HITL + postCheck rollback/demotion, Global Kill Switch,
#      and Observe Shadow Mode Scorecard
#   5. v1.5.0 Active Learning & Cross-Service Correlation: chart default --learning
#      omission compatibility, HITL rejection signal -> .faber/rules.md PR on real
#      Forgejo (agent/learning/rules-update), and 4-service CloudEvent burst collapsing
#      into one correlated AutomationRun
#   6. v1.6.0 TargetCluster, Trusted-Proxy Ownership ACL Quorum, and Hub/Spoke Fleet:
#      TargetCluster + GET /api/v1/clusters redaction, trusted-proxy 2-of-2
#      distinct owner quorum enforcement (401/403/409/200), and real Hub/Spoke Fleet
#      ingest + remote approve pull/execute/ack flow
#   7. v1.7.0 Composable Catalog Ecosystem: GET /api/v1/catalog across all 4 categories,
#      pack detail with rbacDelta, POST /api/v1/catalog/render provenance YAML applied
#      into kind (Playbook + Automation admission and reconciliation),
#      /metrics faber_catalog_packs_loaded exposure, and SPA /catalog route HTML check

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/../../.." && pwd)"

FABER_IMAGE_REPO="${FABER_IMAGE_REPO:-faber}"
FABER_IMAGE_TAG="${FABER_IMAGE_TAG:-e2e}"
SANDBOX_IMAGE_REPO="${SANDBOX_IMAGE_REPO:-faber-sandbox}"
SANDBOX_IMAGE_TAG="${SANDBOX_IMAGE_TAG:-e2e}"
MOCKLLM_IMAGE="${MOCKLLM_IMAGE:-faber-mockllm:e2e}"
FORGEJO_IMAGE="${FORGEJO_IMAGE:-codeberg.org/forgejo/forgejo:15.0.12-rootless@sha256:b670d7724274e1d5c7801b76017b7267e6e5432aa4fe8bed49f781d09476b9dd}"

PF_PID=""
FAILED=0
FORGEJO_TOKEN=""

log() {
  printf '[e2e %s] %s\n' "$(date -u +%H:%M:%SZ)" "$*"
}

fail() {
  log "ERROR: $*"
  FAILED=1
  exit 1
}

require_cmd() {
  local cmd="$1"
  if ! command -v "$cmd" >/dev/null 2>&1; then
    fail "Required command not found in PATH: ${cmd}"
  fi
}

stop_port_forward() {
  if [ -n "${PF_PID}" ]; then
    kill "${PF_PID}" >/dev/null 2>&1 || true
    wait "${PF_PID}" >/dev/null 2>&1 || true
    PF_PID=""
  fi
}

start_port_forward() {
  local ns="$1"
  local target="$2"
  local local_port="$3"
  local remote_port="$4"
  local health_url="$5"

  stop_port_forward
  kubectl -n "${ns}" port-forward "${target}" "${local_port}:${remote_port}" >/tmp/faber-e2e-pf.log 2>&1 &
  PF_PID=$!

  local attempt
  for attempt in $(seq 1 30); do
    if ! kill -0 "${PF_PID}" >/dev/null 2>&1; then
      cat /tmp/faber-e2e-pf.log || true
      fail "port-forward to ${ns}/${target} exited unexpectedly"
    fi
    if curl -fsS --max-time 2 "${health_url}" >/dev/null 2>&1; then
      return 0
    fi
    sleep 1
  done

  cat /tmp/faber-e2e-pf.log || true
  fail "Timed out waiting for port-forward ${ns}/${target} (${health_url}) after ${attempt}s"
}

dump_diagnostics() {
  set +e
  log "Collecting cluster diagnostics after failure"
  kubectl get nodes -o wide || true
  kubectl get pods -A -o wide || true
  kubectl get events -A --sort-by=.lastTimestamp | tail -n 40 || true
  kubectl get connectors,repositories,playbooks,automations,automationruns,trustpolicies,targetclusters -A -o yaml || true
  kubectl get sandboxtemplates,sandboxwarmpools,sandboxclaims,sandboxes -A -o yaml 2>/dev/null || true

  local ns
  for ns in faber faber-spoke team-b faber-e2e-infra agent-sandbox-system forgejo e2e-v140; do
    if kubectl get namespace "${ns}" >/dev/null 2>&1; then
      log "--- Pod logs in namespace ${ns} ---"
      local pod
      for pod in $(kubectl -n "${ns}" get pods -o jsonpath='{.items[*].metadata.name}' 2>/dev/null); do
        log "Logs for ${ns}/${pod}:"
        kubectl -n "${ns}" logs "${pod}" --all-containers --tail=200 || true
      done
    fi
  done
}

cleanup() {
  local status=$?
  stop_port_forward
  if [ "${status}" -ne 0 ] || [ "${FAILED}" -ne 0 ]; then
    dump_diagnostics
  fi
}
trap cleanup EXIT

wait_for_json_condition() {
  local description="$1"
  local timeout_sec="$2"
  local cmd_ns="$3"
  local resource="$4"
  local jq_expr="$5"

  local start_ts now_ts raw
  start_ts="$(date +%s)"
  while true; do
    raw="$(kubectl -n "${cmd_ns}" get "${resource}" -o json 2>/dev/null || true)"
    if [ -n "${raw}" ] && printf '%s' "${raw}" | jq -e "${jq_expr}" >/dev/null 2>&1; then
      log "Verified: ${description}"
      return 0
    fi
    now_ts="$(date +%s)"
    if [ $((now_ts - start_ts)) -ge "${timeout_sec}" ]; then
      log "Last observed object for ${cmd_ns}/${resource}:"
      printf '%s\n' "${raw}" | jq '{metadata: {name: .metadata.name, namespace: .metadata.namespace}, status: .status}' 2>/dev/null || printf '%s\n' "${raw}"
      fail "Timed out after ${timeout_sec}s waiting for: ${description}"
    fi
    sleep 2
  done
}

wait_for_run_succeeded() {
  local ns="$1"
  local run_name="$2"
  local timeout_sec="$3"

  local start_ts now_ts raw phase
  start_ts="$(date +%s)"
  while true; do
    raw="$(kubectl -n "${ns}" get automationrun "${run_name}" -o json 2>/dev/null || true)"
    phase="$(printf '%s' "${raw}" | jq -r '.status.phase // ""' 2>/dev/null || true)"
    case "${phase}" in
      Succeeded)
        log "AutomationRun ${ns}/${run_name} reached phase Succeeded"
        return 0
        ;;
      Failed|Cancelled|Skipped)
        log "AutomationRun ${ns}/${run_name} ended in unexpected phase ${phase}:"
        printf '%s\n' "${raw}" | jq '.status' 2>/dev/null || printf '%s\n' "${raw}"
        fail "AutomationRun ${ns}/${run_name} entered terminal phase ${phase}"
        ;;
    esac
    now_ts="$(date +%s)"
    if [ $((now_ts - start_ts)) -ge "${timeout_sec}" ]; then
      log "Last AutomationRun status for ${ns}/${run_name} (phase=${phase}):"
      printf '%s\n' "${raw}" | jq '.status' 2>/dev/null || printf '%s\n' "${raw}"
      fail "Timed out after ${timeout_sec}s waiting for AutomationRun ${ns}/${run_name} to succeed"
    fi
    sleep 3
  done
}

ensure_namespace() {
  local ns="$1"
  kubectl create namespace "${ns}" --dry-run=client -o yaml | kubectl apply -f - >/dev/null
}

deploy_mockllm() {
  log "Deploying deterministic mockllm server in namespace faber-e2e-infra"
  ensure_namespace faber-e2e-infra

  cat <<EOF | kubectl apply -f -
apiVersion: apps/v1
kind: Deployment
metadata:
  name: mockllm
  namespace: faber-e2e-infra
  labels:
    app.kubernetes.io/name: mockllm
spec:
  replicas: 1
  selector:
    matchLabels:
      app.kubernetes.io/name: mockllm
  template:
    metadata:
      labels:
        app.kubernetes.io/name: mockllm
    spec:
      automountServiceAccountToken: false
      securityContext:
        runAsNonRoot: true
        runAsUser: 65532
        runAsGroup: 65532
        seccompProfile:
          type: RuntimeDefault
      containers:
        - name: mockllm
          image: "${MOCKLLM_IMAGE}"
          imagePullPolicy: IfNotPresent
          ports:
            - name: http
              containerPort: 8080
              protocol: TCP
          readinessProbe:
            httpGet:
              path: /healthz
              port: http
            initialDelaySeconds: 1
            periodSeconds: 2
          livenessProbe:
            httpGet:
              path: /healthz
              port: http
            initialDelaySeconds: 3
            periodSeconds: 5
          securityContext:
            runAsNonRoot: true
            runAsUser: 65532
            allowPrivilegeEscalation: false
            readOnlyRootFilesystem: true
            capabilities:
              drop:
                - ALL
---
apiVersion: v1
kind: Service
metadata:
  name: mockllm
  namespace: faber-e2e-infra
  labels:
    app.kubernetes.io/name: mockllm
spec:
  selector:
    app.kubernetes.io/name: mockllm
  ports:
    - name: http
      port: 8080
      targetPort: http
      protocol: TCP
EOF

  kubectl -n faber-e2e-infra rollout status deployment/mockllm --timeout=120s
}

create_mockllm_secret_and_profile() {
  local ns="$1"
  local profile_name="$2"

  kubectl -n "${ns}" create secret generic mockllm-api-key \
    --from-literal=api-key=e2e-mock-key \
    --dry-run=client -o yaml | kubectl apply -f - >/dev/null

  cat <<EOF | kubectl apply -f -
apiVersion: faberops.dev/v1beta1
kind: Connector
metadata:
  name: ${profile_name}
  namespace: ${ns}
spec:
  type: llm
  url: http://mockllm.faber-e2e-infra.svc.cluster.local:8080
  default: true
  capabilities:
    - read
  secretRef:
    name: mockllm-api-key
    key: api-key
  config:
    protocol: openai
    model: mock-primary
    verifierModel: mock-verifier
EOF

  wait_for_json_condition \
    "Connector ${ns}/${profile_name} ready" \
    60 "${ns}" "connector/${profile_name}" \
    '.status.ready == true'
}

run_scenario_1() {
  log "=== Scenario 1: Zero-Git Tier 0 Quickstart, Default LLM Connector, and RBAC Pre-Flight ==="
  ensure_namespace faber

  helm upgrade --install faber "${REPO_ROOT}/charts/faber" \
    --namespace faber \
    --create-namespace \
    --set image.repository="${FABER_IMAGE_REPO}" \
    --set image.tag="${FABER_IMAGE_TAG}" \
    --set image.pullPolicy=IfNotPresent \
    --set networkPolicy.enabled=true \
    --set-json 'networkPolicy.llmNamespaces=["faber-e2e-infra"]' \
    --wait --timeout 180s

  create_mockllm_secret_and_profile faber default-mockllm

  cat <<'EOF' | kubectl apply -f -
apiVersion: faberops.dev/v1beta1
kind: Playbook
metadata:
  name: e2e-cert-watch
  namespace: faber
spec:
  version: "2.0.0"
  description: E2E cert and secret audit playbook
  prompt: Audit ExternalSecret and Certificate status conditions without reading Secret values.
  requires:
    connectors:
      - llm
    k8sReadScopes:
      - apiGroups: ["external-secrets.io"]
        resources: ["externalsecrets"]
        verbs: ["get", "list"]
      - apiGroups: ["cert-manager.io"]
        resources: ["certificates"]
        verbs: ["get", "list"]
---
apiVersion: faberops.dev/v1beta1
kind: Automation
metadata:
  name: e2e-cert-watch
  namespace: faber
spec:
  playbookRef:
    name: e2e-cert-watch
  trust: Observe
EOF

  wait_for_json_condition \
    "Automation faber/e2e-cert-watch reports Ready=False with Reason=MissingRBAC" \
    60 faber "automation/e2e-cert-watch" \
    '(.status.ready // false) == false and ([.status.conditions[]? | select(.type == "Ready" and .status == "False" and .reason == "MissingRBAC")] | length > 0)'

  log "Upgrading Faber release with rbac.extraClusterRules for external-secrets.io and cert-manager.io"
  helm upgrade --install faber "${REPO_ROOT}/charts/faber" \
    --namespace faber \
    --set image.repository="${FABER_IMAGE_REPO}" \
    --set image.tag="${FABER_IMAGE_TAG}" \
    --set image.pullPolicy=IfNotPresent \
    --set networkPolicy.enabled=true \
    --set-json 'networkPolicy.llmNamespaces=["faber-e2e-infra"]' \
    --set-json 'rbac.extraClusterRules=[{"apiGroups":["external-secrets.io"],"resources":["externalsecrets"],"verbs":["get","list"]},{"apiGroups":["cert-manager.io"],"resources":["certificates"],"verbs":["get","list"]}]' \
    --wait --timeout 180s

  # Trigger immediate automation re-reconciliation so SelfSubjectAccessReview runs against the updated ClusterRole.
  kubectl -n faber annotate automation e2e-cert-watch faberops.dev/rbac-recheck=granted --overwrite >/dev/null

  wait_for_json_condition \
    "Automation faber/e2e-cert-watch transitions to Ready=True" \
    60 faber "automation/e2e-cert-watch" \
    '.status.ready == true'

  start_port_forward faber svc/faber 18080 8080 "http://127.0.0.1:18080/api/v1/whoami"

  local trigger_resp run_name
  trigger_resp="$(curl -fsS -X POST "http://127.0.0.1:18080/api/v1/policies/e2e-cert-watch/runs" \
    -H "Content-Type: application/json" \
    -d '{"namespace":"faber"}')"
  stop_port_forward

  run_name="$(printf '%s' "${trigger_resp}" | jq -r '.name // ""')"
  if [ -z "${run_name}" ]; then
    fail "Scenario 1 trigger did not return an AutomationRun name: ${trigger_resp}"
  fi
  log "Triggered Scenario 1 AutomationRun faber/${run_name}"

  wait_for_run_succeeded faber "${run_name}" 120

  # Clean up the cluster-wide faber release before Scenario 2 so only faber-team-b reconciles team-b,
  # and so Scenario 3 exercises a clean one-command install with agentSandbox.enabled=true.
  kubectl -n faber delete automation e2e-cert-watch --ignore-not-found >/dev/null
  kubectl -n faber delete playbook e2e-cert-watch --ignore-not-found >/dev/null
  kubectl -n faber delete automationrun "${run_name}" --ignore-not-found >/dev/null
  helm uninstall faber --namespace faber >/dev/null
  kubectl -n faber wait --for=delete pod -l app.kubernetes.io/instance=faber --timeout=90s >/dev/null 2>&1 || true

  log "Scenario 1 PASSED"
}

run_scenario_2() {
  log "=== Scenario 2: Multi-Tenant Isolation with rbac.namespaced=true and --watch-namespace ==="
  ensure_namespace team-b

  helm upgrade --install faber-team-b "${REPO_ROOT}/charts/faber" \
    --namespace team-b \
    --skip-crds \
    --set rbac.namespaced=true \
    --set image.repository="${FABER_IMAGE_REPO}" \
    --set image.tag="${FABER_IMAGE_TAG}" \
    --set image.pullPolicy=IfNotPresent \
    --set networkPolicy.enabled=true \
    --set-json 'networkPolicy.llmNamespaces=["faber-e2e-infra"]' \
    --wait --timeout 180s

  local cr_count crb_count named_cr named_crb
  cr_count="$(kubectl get clusterroles -l app.kubernetes.io/instance=faber-team-b -o json | jq '.items | length')"
  crb_count="$(kubectl get clusterrolebindings -l app.kubernetes.io/instance=faber-team-b -o json | jq '.items | length')"
  named_cr="$(kubectl get clusterroles -o json | jq '[.items[] | select(.metadata.name | contains("faber-team-b"))] | length')"
  named_crb="$(kubectl get clusterrolebindings -o json | jq '[.items[] | select(.metadata.name | contains("faber-team-b"))] | length')"
  if [ "${cr_count}" -ne 0 ] || [ "${crb_count}" -ne 0 ] || [ "${named_cr}" -ne 0 ] || [ "${named_crb}" -ne 0 ]; then
    fail "Expected zero ClusterRoles/ClusterRoleBindings for faber-team-b, got label=(${cr_count},${crb_count}) name=(${named_cr},${named_crb})"
  fi
  log "Verified zero ClusterRole and zero ClusterRoleBinding resources for faber-team-b"

  start_port_forward team-b svc/faber-team-b 18081 8080 "http://127.0.0.1:18081/api/v1/whoami"
  local whoami_json
  whoami_json="$(curl -fsS "http://127.0.0.1:18081/api/v1/whoami")"
  stop_port_forward

  if ! printf '%s' "${whoami_json}" | jq -e '.watchNamespaces == ["team-b"]' >/dev/null 2>&1; then
    fail "Expected whoami watchNamespaces to equal [\"team-b\"], got: ${whoami_json}"
  fi
  log "Verified GET /api/v1/whoami reports watchNamespaces=[\"team-b\"]"

  create_mockllm_secret_and_profile team-b team-b-default

  cat <<'EOF' | kubectl apply -f -
apiVersion: faberops.dev/v1beta1
kind: Playbook
metadata:
  name: team-b-pod-watch
  namespace: team-b
spec:
  version: "2.0.0"
  description: Inspect crashing pods in team-b
  prompt: Inspect crashing pods in the team-b namespace.
  triggers:
    - name: watch-pods
      kubernetes:
        apiVersion: v1
        kind: Pod
        namespaces:
          - default
  requires:
    connectors:
      - llm
    k8sReadScopes:
      - apiGroups:
          - ""
        resources:
          - pods
        verbs:
          - get
          - list
---
apiVersion: faberops.dev/v1beta1
kind: Automation
metadata:
  name: team-b-pod-watch
  namespace: team-b
spec:
  playbookRef:
    name: team-b-pod-watch
  trust: Observe
EOF

  wait_for_json_condition \
    "Automation team-b/team-b-pod-watch fails closed with Reason=NamespaceNotWatched" \
    60 team-b "automation/team-b-pod-watch" \
    '(.status.ready // false) == false and ([.status.conditions[]? | select(.type == "Ready" and .status == "False" and .reason == "NamespaceNotWatched")] | length > 0)'

  log "Patching trigger namespace on team-b/team-b-pod-watch from default to team-b"
  kubectl -n team-b patch playbook team-b-pod-watch \
    --type=json \
    -p='[{"op":"replace","path":"/spec/triggers/0/kubernetes/namespaces","value":["team-b"]}]' >/dev/null

  wait_for_json_condition \
    "Automation team-b/team-b-pod-watch transitions to Ready=True" \
    60 team-b "automation/team-b-pod-watch" \
    '.status.ready == true'

  helm uninstall faber-team-b --namespace team-b >/dev/null
  kubectl -n team-b wait --for=delete pod -l app.kubernetes.io/instance=faber-team-b --timeout=90s >/dev/null 2>&1 || true

  log "Scenario 2 PASSED"
}

deploy_and_seed_forgejo() {
  log "Deploying ephemeral Forgejo instance in namespace forgejo"
  ensure_namespace forgejo

  cat <<EOF | kubectl apply -f -
apiVersion: apps/v1
kind: Deployment
metadata:
  name: forgejo
  namespace: forgejo
  labels:
    app.kubernetes.io/name: forgejo
spec:
  replicas: 1
  selector:
    matchLabels:
      app.kubernetes.io/name: forgejo
  template:
    metadata:
      labels:
        app.kubernetes.io/name: forgejo
    spec:
      automountServiceAccountToken: false
      securityContext:
        runAsNonRoot: true
        runAsUser: 1000
        runAsGroup: 1000
        fsGroup: 1000
        seccompProfile:
          type: RuntimeDefault
      containers:
        - name: forgejo
          image: "${FORGEJO_IMAGE}"
          imagePullPolicy: IfNotPresent
          env:
            - name: FORGEJO__database__DB_TYPE
              value: sqlite3
            - name: FORGEJO__security__INSTALL_LOCK
              value: "true"
            - name: FORGEJO__server__HTTP_PORT
              value: "3000"
            - name: FORGEJO__server__DOMAIN
              value: forgejo.forgejo.svc.cluster.local
            - name: FORGEJO__server__ROOT_URL
              value: http://forgejo.forgejo.svc.cluster.local:3000/
            - name: FORGEJO__repository__DEFAULT_BRANCH
              value: main
            - name: FORGEJO__service__DISABLE_REGISTRATION
              value: "true"
          ports:
            - name: http
              containerPort: 3000
              protocol: TCP
          readinessProbe:
            httpGet:
              path: /api/v1/version
              port: http
            initialDelaySeconds: 2
            periodSeconds: 3
          volumeMounts:
            - name: data
              mountPath: /var/lib/gitea
            - name: tmp
              mountPath: /tmp
      volumes:
        - name: data
          emptyDir: {}
        - name: tmp
          emptyDir: {}
---
apiVersion: v1
kind: Service
metadata:
  name: forgejo
  namespace: forgejo
  labels:
    app.kubernetes.io/name: forgejo
spec:
  selector:
    app.kubernetes.io/name: forgejo
  ports:
    - name: http
      port: 3000
      targetPort: http
      protocol: TCP
EOF

  kubectl -n forgejo rollout status deployment/forgejo --timeout=180s

  log "Initializing Forgejo user faber-e2e and minting API token"
  kubectl -n forgejo exec deployment/forgejo -- \
    forgejo admin user create \
      --username faber-e2e \
      --password faber-e2e-password \
      --email faber-e2e@example.com \
      --admin \
      --must-change-password=false >/dev/null

  FORGEJO_TOKEN="$(kubectl -n forgejo exec deployment/forgejo -- \
    forgejo admin user generate-access-token \
      --username faber-e2e \
      --token-name faber-e2e-token \
      --scopes all \
      --raw | tail -n 1 | tr -d '\r\n')"

  if [ -z "${FORGEJO_TOKEN}" ]; then
    fail "Failed to generate Forgejo API token"
  fi

  start_port_forward forgejo svc/forgejo 13000 3000 "http://127.0.0.1:13000/api/v1/version"

  log "Creating Forgejo repository faber-e2e/home-ops and seeding kubernetes/apps/demo/deployment.yaml"
  curl -fsS -X POST "http://127.0.0.1:13000/api/v1/user/repos" \
    -H "Authorization: token ${FORGEJO_TOKEN}" \
    -H "Content-Type: application/json" \
    -d '{"name":"home-ops","default_branch":"main","auto_init":true}' >/dev/null

  local seeded_manifest seeded_b64
  seeded_manifest="$(cat <<'EOF'
apiVersion: apps/v1
kind: Deployment
metadata:
  name: demo-web
  namespace: demo
  labels:
    app.kubernetes.io/name: demo-web
spec:
  replicas: 1
  selector:
    matchLabels:
      app.kubernetes.io/name: demo-web
  template:
    metadata:
      labels:
        app.kubernetes.io/name: demo-web
    spec:
      containers:
        - name: web
          image: nginx:1.27-alpine
          ports:
            - containerPort: 80
EOF
)"
  seeded_b64="$(printf '%s\n' "${seeded_manifest}" | base64 | tr -d '\r\n')"

  curl -fsS -X POST "http://127.0.0.1:13000/api/v1/repos/faber-e2e/home-ops/contents/kubernetes/apps/demo/deployment.yaml" \
    -H "Authorization: token ${FORGEJO_TOKEN}" \
    -H "Content-Type: application/json" \
    -d "{\"branch\":\"main\",\"message\":\"seed demo deployment with replicas mismatch\",\"content\":\"${seeded_b64}\"}" >/dev/null

  stop_port_forward
}

run_scenario_3() {
  log "=== Scenario 3: One-Command Tier 1 agent-sandbox Subchart and Real Forgejo PR ==="
  deploy_and_seed_forgejo

  ensure_namespace faber
  kubectl -n faber create secret generic forgejo-token \
    --from-literal=token="${FORGEJO_TOKEN}" \
    --dry-run=client -o yaml | kubectl apply -f - >/dev/null

  log "Installing Faber with vendored agent-sandbox subchart and default empty sandbox.runtimeClassName"
  helm upgrade --install faber "${REPO_ROOT}/charts/faber" \
    --namespace faber \
    --create-namespace \
    --set image.repository="${FABER_IMAGE_REPO}" \
    --set image.tag="${FABER_IMAGE_TAG}" \
    --set image.pullPolicy=IfNotPresent \
    --set networkPolicy.enabled=true \
    --set-json 'networkPolicy.llmNamespaces=["faber-e2e-infra"]' \
    --set-json 'networkPolicy.extraEgress=[{"to":[{"namespaceSelector":{"matchLabels":{"kubernetes.io/metadata.name":"forgejo"}}}],"ports":[{"protocol":"TCP","port":3000}]}]' \
    --set agentSandbox.enabled=true \
    --set sandbox.enabled=true \
    --set sandbox.image.repository="${SANDBOX_IMAGE_REPO}" \
    --set sandbox.image.tag="${SANDBOX_IMAGE_TAG}" \
    --set sandbox.image.pullPolicy=IfNotPresent \
    --wait --timeout 240s

  kubectl -n agent-sandbox-system rollout status deployment/agent-sandbox-controller --timeout=180s
  log "Verified agent-sandbox-controller is Ready in namespace agent-sandbox-system"

  kubectl -n faber get sandboxtemplate faber-validator >/dev/null
  kubectl -n faber get sandboxwarmpool faber-validator >/dev/null
  local runtime_class
  runtime_class="$(kubectl -n faber get sandboxtemplate faber-validator -o jsonpath='{.spec.podTemplate.spec.runtimeClassName}')"
  if [ -n "${runtime_class}" ]; then
    fail "Expected default empty sandbox.runtimeClassName, got: ${runtime_class}"
  fi
  log "Verified SandboxTemplate and SandboxWarmPool exist in faber with empty runtimeClassName"

  create_mockllm_secret_and_profile faber default-mockllm

  cat <<'EOF' | kubectl apply -f -
apiVersion: faberops.dev/v1beta1
kind: Repository
metadata:
  name: e2e-forgejo-repo
  namespace: faber
spec:
  kind: gitops
  url: http://forgejo.forgejo.svc.cluster.local:3000/faber-e2e/home-ops
  forge:
    provider: forgejo
    baseUrl: http://forgejo.forgejo.svc.cluster.local:3000
    owner: faber-e2e
    repo: home-ops
    defaultBranch: main
    branchPrefix: agent/
    tokenSecretRef:
      name: forgejo-token
      key: token
  validator:
    mode: image
    sandboxTemplateRef:
      name: faber-validator
      namespace: faber
    command:
      - kubeconform -strict kubernetes/apps/demo/deployment.yaml
  guardrails:
    allowPaths:
      - kubernetes/apps/**
    requireValidation: true
EOF

  wait_for_json_condition \
    "Repository faber/e2e-forgejo-repo ready" \
    60 faber "repository/e2e-forgejo-repo" \
    '.status.ready == true'

  cat <<'EOF' | kubectl apply -f -
apiVersion: faberops.dev/v1beta1
kind: Playbook
metadata:
  name: e2e-manifest-fix
  namespace: faber
spec:
  version: "2.0.0"
  description: Reconcile demo deployment replicas in Forgejo
  prompt: |
    E2E_SCENARIO_3_MANIFEST_FIX
    Reconcile kubernetes/apps/demo/deployment.yaml so spec.replicas is 2.
    Read the file in the sandbox, update spec.replicas to 2, validate with offline kubeconform, and open a PR.
  actions:
    - name: open-fix-pr
      kind: open_pr
      ceiling: AITL
  routes:
    - name: open-fix-pr
      when: 'output.action == "open_pr"'
      action: open-fix-pr
  requires:
    connectors:
      - llm
    validator:
      required: true
      variant: base
---
apiVersion: faberops.dev/v1beta1
kind: Automation
metadata:
  name: e2e-manifest-fix
  namespace: faber
spec:
  playbookRef:
    name: e2e-manifest-fix
  repositoryRefs:
    - name: e2e-forgejo-repo
  trust: AITL
EOF

  wait_for_json_condition \
    "Automation faber/e2e-manifest-fix ready" \
    60 faber "automation/e2e-manifest-fix" \
    '.status.ready == true'

  start_port_forward faber svc/faber 18080 8080 "http://127.0.0.1:18080/api/v1/whoami"
  local trigger_resp run_name
  trigger_resp="$(curl -fsS -X POST "http://127.0.0.1:18080/api/v1/policies/e2e-manifest-fix/runs" \
    -H "Content-Type: application/json" \
    -d '{"namespace":"faber","input":{"targetPath":"kubernetes/apps/demo/deployment.yaml"}}')"

  run_name="$(printf '%s' "${trigger_resp}" | jq -r '.name // ""')"
  if [ -z "${run_name}" ]; then
    stop_port_forward
    fail "Scenario 3 trigger did not return an AutomationRun name: ${trigger_resp}"
  fi
  log "Triggered Scenario 3 AutomationRun faber/${run_name}"

  # Day-1 earned trust defaults to HITL even when Automation requests AITL; approve the verified sandbox diff.
  wait_for_json_condition \
    "AutomationRun faber/${run_name} paused in WaitingApproval with verified diff" \
    180 faber "automationrun/${run_name}" \
    '(.status.phase // "") == "WaitingApproval" and (.status.transcriptRef // "") != ""'

  local s3_run_id s3_approve_resp
  s3_run_id="$(kubectl -n faber get automationrun "${run_name}" -o json | jq -r '.status.transcriptRef // ""')"
  s3_approve_resp="$(curl -fsS -X POST "http://127.0.0.1:18080/api/v1/runs/${s3_run_id}/approve" \
    -H "Content-Type: application/json" \
    -H "X-Faber-Origin: cli" \
    -d '{"actor":"e2e-cli","comment":"approve Scenario 3 sandbox-verified Forgejo PR"}')"
  stop_port_forward
  if ! printf '%s' "${s3_approve_resp}" | jq -e '.decision == "approved"' >/dev/null 2>&1; then
    fail "Scenario 3 approve endpoint returned unexpected payload: ${s3_approve_resp}"
  fi
  log "Approved Day-1 HITL AutomationRun faber/${run_name} (runId=${s3_run_id})"

  wait_for_run_succeeded faber "${run_name}" 240

  local run_json pr_number pr_url pr_branch
  run_json="$(kubectl -n faber get automationrun "${run_name}" -o json)"
  pr_number="$(printf '%s' "${run_json}" | jq -r '.status.pr.number // 0')"
  pr_url="$(printf '%s' "${run_json}" | jq -r '.status.pr.url // ""')"
  pr_branch="$(printf '%s' "${run_json}" | jq -r '.status.pr.branch // ""')"

  if [ "${pr_number}" -le 0 ] || [ -z "${pr_url}" ]; then
    printf '%s\n' "${run_json}" | jq '.status'
    fail "Expected AutomationRun ${run_name} to record an opened PR, got number=${pr_number} url=${pr_url}"
  fi
  log "AutomationRun opened Forgejo PR #${pr_number} (${pr_url}) on branch ${pr_branch}"

  start_port_forward forgejo svc/forgejo 13000 3000 "http://127.0.0.1:13000/api/v1/version"

  local pr_json commits_json pr_body commit_messages pr_file_json pr_file_content
  pr_json="$(curl -fsS -H "Authorization: token ${FORGEJO_TOKEN}" \
    "http://127.0.0.1:13000/api/v1/repos/faber-e2e/home-ops/pulls/${pr_number}")"
  commits_json="$(curl -fsS -H "Authorization: token ${FORGEJO_TOKEN}" \
    "http://127.0.0.1:13000/api/v1/repos/faber-e2e/home-ops/pulls/${pr_number}/commits")"
  pr_file_json="$(curl -fsS -H "Authorization: token ${FORGEJO_TOKEN}" \
    "http://127.0.0.1:13000/api/v1/repos/faber-e2e/home-ops/contents/kubernetes/apps/demo/deployment.yaml?ref=${pr_branch}")"
  stop_port_forward

  pr_body="$(printf '%s' "${pr_json}" | jq -r '.body // ""')"
  commit_messages="$(printf '%s' "${commits_json}" | jq -r '.[].commit.message // ""')"
  pr_file_content="$(printf '%s' "${pr_file_json}" | jq -r '.content // ""' | tr -d '\r\n' | base64 -d)"

  if ! printf '%s' "${pr_body}" | grep -Fq '*Automated by [FaberOps](https://faberops.dev)*'; then
    log "Observed PR body: ${pr_body}"
    fail "Forgejo PR #${pr_number} body missing required FaberOps attribution footer"
  fi
  log "Verified Forgejo PR #${pr_number} body contains FaberOps attribution footer"

  if ! printf '%s' "${commit_messages}" | grep -Fq 'Co-authored-by: FaberOps <noreply@faberops.dev>'; then
    log "Observed commit messages: ${commit_messages}"
    fail "Forgejo PR #${pr_number} commits missing required Co-authored-by trailer"
  fi
  log "Verified Forgejo PR #${pr_number} commit contains Co-authored-by: FaberOps <noreply@faberops.dev>"

  if ! printf '%s' "${pr_file_content}" | grep -Fq 'replicas: 2'; then
    log "Observed PR branch deployment.yaml: ${pr_file_content}"
    fail "Forgejo PR #${pr_number} branch missing updated replicas: 2 in kubernetes/apps/demo/deployment.yaml"
  fi
  log "Verified Forgejo PR #${pr_number} updated kubernetes/apps/demo/deployment.yaml to replicas: 2"

  log "Scenario 3 PASSED"
}

run_scenario_4() {
  log "=== Scenario 4: v1.4.0 Full Loop (Dedicated Webhook, PreCheck, PodLog/K8sAction Rollback, Kill Switch, Scorecard) ==="

  # Clean up Scenario 3 automation and runs so Scenario 4 starts with a clean automation set.
  kubectl -n faber delete automation e2e-manifest-fix --ignore-not-found >/dev/null
  kubectl -n faber delete playbook e2e-manifest-fix --ignore-not-found >/dev/null
  kubectl -n faber delete automationrun -l faberops.dev/automation=e2e-manifest-fix --ignore-not-found >/dev/null

  log "Upgrading Faber release with dedicated ingest-only webhook listener on :8082"
  helm upgrade --install faber "${REPO_ROOT}/charts/faber" \
    --namespace faber \
    --create-namespace \
    --set image.repository="${FABER_IMAGE_REPO}" \
    --set image.tag="${FABER_IMAGE_TAG}" \
    --set image.pullPolicy=IfNotPresent \
    --set networkPolicy.enabled=true \
    --set-json 'networkPolicy.llmNamespaces=["faber-e2e-infra"]' \
    --set-json 'networkPolicy.extraEgress=[{"to":[{"namespaceSelector":{"matchLabels":{"kubernetes.io/metadata.name":"forgejo"}}}],"ports":[{"protocol":"TCP","port":3000}]}]' \
    --set webhook.separatePort=true \
    --set webhook.port=8082 \
    --set webhook.service.port=8082 \
    --wait --timeout 180s

  create_mockllm_secret_and_profile faber default-mockllm

  # Verify dedicated webhook Service and --webhook-bind-address=:8082 arg.
  kubectl -n faber get service faber-webhooks >/dev/null
  local deploy_json
  deploy_json="$(kubectl -n faber get deployment faber -o json)"
  if ! printf '%s' "${deploy_json}" | jq -e '.spec.template.spec.containers[0].args | index("--webhook-bind-address=:8082") != null' >/dev/null 2>&1; then
    fail "Expected Deployment faber args to include --webhook-bind-address=:8082"
  fi
  log "Verified Deployment faber includes --webhook-bind-address=:8082 and Service faber-webhooks exists"

  # Apply test namespace e2e-v140 and narrowly scoped apps/deployments Role/RoleBinding.
  kubectl apply -f "${SCRIPT_DIR}/manifests/scenario4-rbac.yaml" >/dev/null

  log "Deploying healthy and erroring test workloads in namespace e2e-v140"
  cat <<EOF | kubectl apply -f -
apiVersion: apps/v1
kind: Deployment
metadata:
  name: e2e-healthy-app
  namespace: e2e-v140
  labels:
    app.kubernetes.io/name: e2e-healthy-app
spec:
  replicas: 1
  selector:
    matchLabels:
      app.kubernetes.io/name: e2e-healthy-app
  template:
    metadata:
      labels:
        app.kubernetes.io/name: e2e-healthy-app
    spec:
      automountServiceAccountToken: false
      securityContext:
        runAsNonRoot: true
        runAsUser: 65532
        runAsGroup: 65532
        seccompProfile:
          type: RuntimeDefault
      containers:
        - name: app
          image: "${MOCKLLM_IMAGE}"
          imagePullPolicy: IfNotPresent
          ports:
            - name: http
              containerPort: 8080
              protocol: TCP
          readinessProbe:
            httpGet:
              path: /healthz
              port: http
            initialDelaySeconds: 1
            periodSeconds: 2
          securityContext:
            runAsNonRoot: true
            runAsUser: 65532
            allowPrivilegeEscalation: false
            readOnlyRootFilesystem: true
            capabilities:
              drop:
                - ALL
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: e2e-error-app
  namespace: e2e-v140
  labels:
    app.kubernetes.io/name: e2e-error-app
spec:
  replicas: 1
  selector:
    matchLabels:
      app.kubernetes.io/name: e2e-error-app
  template:
    metadata:
      labels:
        app.kubernetes.io/name: e2e-error-app
    spec:
      automountServiceAccountToken: false
      securityContext:
        runAsNonRoot: true
        runAsUser: 1000
        runAsGroup: 1000
        seccompProfile:
          type: RuntimeDefault
      containers:
        - name: app
          image: "${SANDBOX_IMAGE_REPO}:${SANDBOX_IMAGE_TAG}"
          imagePullPolicy: IfNotPresent
          command:
            - /bin/sh
            - -c
            - "while true; do echo 'ERROR connection pool exhausted: SQLSTATE 53300'; sleep 5; done"
          readinessProbe:
            exec:
              command:
                - /bin/sh
                - -c
                - "exit 1"
            initialDelaySeconds: 1
            periodSeconds: 3
          securityContext:
            runAsNonRoot: true
            runAsUser: 1000
            allowPrivilegeEscalation: false
            readOnlyRootFilesystem: true
            capabilities:
              drop:
                - ALL
EOF

  kubectl -n e2e-v140 rollout status deployment/e2e-healthy-app --timeout=120s

  # e2e-error-app intentionally fails readinessProbe so preCheck and postCheck stay unhealthy.
  # Wait until its pod is Running and emitting the db-pool-exhausted log signature.
  local wait_start now_ts err_pod err_logs
  wait_start="$(date +%s)"
  while true; do
    err_pod="$(kubectl -n e2e-v140 get pods -l app.kubernetes.io/name=e2e-error-app -o json | jq -r '.items[] | select((.status.phase // "") == "Running") | .metadata.name' | head -n 1)"
    if [ -n "${err_pod}" ]; then
      err_logs="$(kubectl -n e2e-v140 logs "${err_pod}" --tail=20 2>/dev/null || true)"
      if printf '%s' "${err_logs}" | grep -Fq 'SQLSTATE 53300'; then
        log "Verified error pod e2e-v140/${err_pod} is Running and emitting db-pool-exhausted logs"
        break
      fi
    fi
    now_ts="$(date +%s)"
    if [ $((now_ts - wait_start)) -ge 120 ]; then
      fail "Timed out waiting for e2e-v140/e2e-error-app pod to emit SQLSTATE 53300 logs"
    fi
    sleep 2
  done

  kubectl apply -f "${SCRIPT_DIR}/manifests/scenario4-policies.yaml" >/dev/null

  wait_for_json_condition "Automation faber/e2e-v140-webhook ready" 60 faber "automation/e2e-v140-webhook" '(.status.ready // false) == true'
  wait_for_json_condition "Automation faber/e2e-v140-precheck-healthy ready" 60 faber "automation/e2e-v140-precheck-healthy" '(.status.ready // false) == true'
  wait_for_json_condition "Automation faber/e2e-v140-shadow-observe ready" 60 faber "automation/e2e-v140-shadow-observe" '(.status.ready // false) == true'

  # --- 4(a) Dedicated ingest-only webhook listener (:8082) ---
  log "Scenario 4(a): Verifying dedicated ingest-only webhook listener on :8082"
  start_port_forward faber svc/faber-webhooks 18082 8082 "http://127.0.0.1:18082/healthz"

  local wh_health_code wh_api_code wh_root_code wh_post_resp wh_run_name
  wh_health_code="$(curl -sS -o /dev/null -w '%{http_code}' "http://127.0.0.1:18082/healthz")"
  if [ "${wh_health_code}" != "200" ]; then
    fail "Expected GET :8082/healthz to return 200, got ${wh_health_code}"
  fi

  wh_api_code="$(curl -sS -o /dev/null -w '%{http_code}' "http://127.0.0.1:18082/api/v1/runs")"
  if [ "${wh_api_code}" != "404" ]; then
    fail "Expected GET :8082/api/v1/runs to return 404 (zero admin API exposure), got ${wh_api_code}"
  fi

  wh_root_code="$(curl -sS -o /dev/null -w '%{http_code}' "http://127.0.0.1:18082/")"
  if [ "${wh_root_code}" != "404" ]; then
    fail "Expected GET :8082/ to return 404 (zero UI exposure), got ${wh_root_code}"
  fi

  wh_post_resp="$(curl -fsS -X POST "http://127.0.0.1:18082/webhooks/e2e-v140-hook" \
    -H "Content-Type: application/cloudevents+json" \
    -d '{"specversion":"1.0","type":"dev.faberops.app.incident","source":"e2e/v140","id":"e2e-ce-001","datacontenttype":"application/json","data":{"service":"checkout","severity":"warning"}}')"
  stop_port_forward

  wh_run_name="$(printf '%s' "${wh_post_resp}" | jq -r '.runName // ""')"
  if [ -z "${wh_run_name}" ] || ! printf '%s' "${wh_post_resp}" | jq -e '.status == "accepted"' >/dev/null 2>&1; then
    fail "Dedicated webhook ingest did not accept CloudEvent cleanly: ${wh_post_resp}"
  fi
  log "Verified :8082/healthz=200, :8082/api/v1/runs=404, :8082/=404, POST :8082/webhooks/e2e-v140-hook accepted run ${wh_run_name}"
  wait_for_run_succeeded faber "${wh_run_name}" 120

  # Verify admin listener reports webhookDedicated=true and rejects /webhooks/*.
  start_port_forward faber svc/faber 18080 8080 "http://127.0.0.1:18080/api/v1/whoami"
  local whoami_s4 admin_wh_code
  whoami_s4="$(curl -fsS "http://127.0.0.1:18080/api/v1/whoami")"
  if ! printf '%s' "${whoami_s4}" | jq -e '(.webhookDedicated // false) == true' >/dev/null 2>&1; then
    fail "Expected admin /api/v1/whoami webhookDedicated=true, got: ${whoami_s4}"
  fi
  admin_wh_code="$(curl -sS -o /dev/null -w '%{http_code}' -X POST "http://127.0.0.1:18080/webhooks/e2e-v140-hook" -H "Content-Type: application/json" -d '{}')"
  if [ "${admin_wh_code}" != "404" ]; then
    fail "Expected POST :8080/webhooks/e2e-v140-hook to return 404 when dedicated webhook listener is active, got ${admin_wh_code}"
  fi
  log "Scenario 4(a) PASSED: dedicated webhook port isolated from admin API/UI"

  # --- 4(b) $0.00 preCheck healthy short-circuit ---
  log "Scenario 4(b): Verifying \$0.00 preCheck healthy short-circuit"
  local pc_resp pc_run_name pc_run_json
  pc_resp="$(curl -fsS -X POST "http://127.0.0.1:18080/api/v1/policies/e2e-v140-precheck-healthy/runs" \
    -H "Content-Type: application/json" \
    -H "X-Faber-Origin: cli" \
    -d '{"namespace":"faber"}')"
  pc_run_name="$(printf '%s' "${pc_resp}" | jq -r '.name // ""')"
  if [ -z "${pc_run_name}" ]; then
    fail "Scenario 4(b) trigger did not return an AutomationRun name: ${pc_resp}"
  fi

  wait_for_run_succeeded faber "${pc_run_name}" 120
  pc_run_json="$(kubectl -n faber get automationrun "${pc_run_name}" -o json)"
  if ! printf '%s' "${pc_run_json}" | jq -e '
    ([.status.conditions[]? | select(.type == "Ready" and .reason == "PreCheckHealthy")] | length) >= 1 and
    (.status.output.preCheckPassed // false) == true and
    (.status.output.action // "") == "noop" and
    (.status.steps // 0) == 0 and
    ((.status.usage.costUsd // "0") | tonumber) == 0
  ' >/dev/null 2>&1; then
    printf '%s\n' "${pc_run_json}" | jq '.status'
    fail "Scenario 4(b) preCheck healthy short-circuit assertions failed"
  fi
  log "Scenario 4(b) PASSED: preCheck short-circuited faber/${pc_run_name} with 0 steps and \$0.00 cost"

  # --- 4(c) failing preCheck -> K8sAction HITL -> approve -> postCheck rollback + demotion ---
  log "Scenario 4(c): Verifying failing preCheck, HITL approval, K8sAction rollout-restart, postCheck rollback and AITL->HITL demotion"
  kubectl apply -f "${SCRIPT_DIR}/manifests/scenario4-podlog-policy.yaml" >/dev/null
  wait_for_json_condition "Automation faber/e2e-v140-k8s-action-rollback ready" 60 faber "automation/e2e-v140-k8s-action-rollback" '(.status.ready // false) == true'

  local podlog_trigger_resp podlog_run_name="" podlog_run_json="" podlog_run_id=""
  podlog_trigger_resp="$(curl -fsS -X POST "http://127.0.0.1:18080/api/v1/policies/e2e-v140-k8s-action-rollback/runs" \
    -H "Content-Type: application/json" \
    -H "X-Faber-Origin: cli" \
    -d '{"namespace":"faber","input":{"signature":"db-pool-exhausted","namespace":"e2e-v140","deployment":"e2e-error-app"}}')"
  podlog_run_name="$(printf '%s' "${podlog_trigger_resp}" | jq -r '.name // ""')"
  if [ -z "${podlog_run_name}" ]; then
    fail "Scenario 4(c) trigger did not return an AutomationRun name: ${podlog_trigger_resp}"
  fi
  log "Triggered Scenario 4(c) AutomationRun faber/${podlog_run_name}"

  wait_start="$(date +%s)"
  while true; do
    podlog_run_json="$(kubectl -n faber get automationrun "${podlog_run_name}" -o json 2>/dev/null || true)"
    if [ -n "${podlog_run_json}" ] && printf '%s' "${podlog_run_json}" | jq -e '(.status.phase // "") == "WaitingApproval"' >/dev/null 2>&1; then
      log "Verified AutomationRun faber/${podlog_run_name} paused in WaitingApproval"
      break
    fi
    now_ts="$(date +%s)"
    if [ $((now_ts - wait_start)) -ge 120 ]; then
      kubectl -n faber get automationrun "${podlog_run_name}" -o yaml || true
      fail "Timed out waiting for Scenario 4(c) AutomationRun faber/${podlog_run_name} to reach WaitingApproval"
    fi
    sleep 3
  done

  if ! printf '%s' "${podlog_run_json}" | jq -e '
    ([.status.conditions[]? | select(.type == "Ready" and .reason == "PreCheckHealthy")] | length) == 0 and
    (.status.steps // 0) >= 1 and
    (.status.approval.state // "") == "Pending"
  ' >/dev/null 2>&1; then
    printf '%s\n' "${podlog_run_json}" | jq '.status'
    fail "Scenario 4(c) paused run missing expected non-short-circuited steps or Pending approval state"
  fi

  podlog_run_id="$(printf '%s' "${podlog_run_json}" | jq -r '.status.transcriptRef // ""')"
  if [ -z "${podlog_run_id}" ]; then
    fail "Scenario 4(c) WaitingApproval run missing status.transcriptRef run ID"
  fi

  local approve_resp
  approve_resp="$(curl -fsS -X POST "http://127.0.0.1:18080/api/v1/runs/${podlog_run_id}/approve" \
    -H "Content-Type: application/json" \
    -H "X-Faber-Origin: cli" \
    -d '{"actor":"e2e-cli","comment":"approve rollout-restart for postCheck rollback verification"}')"
  if ! printf '%s' "${approve_resp}" | jq -e '.decision == "approved"' >/dev/null 2>&1; then
    fail "Scenario 4(c) approve endpoint returned unexpected payload: ${approve_resp}"
  fi
  log "Approved AutomationRun faber/${podlog_run_name} (runId=${podlog_run_id}) with X-Faber-Origin: cli"

  wait_for_json_condition \
    "AutomationRun faber/${podlog_run_name} fails postCheck, rolls back, and demotes earned trust" \
    90 faber "automationrun/${podlog_run_name}" \
    '(.status.phase // "") == "Failed" and (.status.approval.state // "") == "Approved" and (.status.verification.state // "") == "Reverted"'

  wait_for_json_condition \
    "Automation faber/e2e-v140-k8s-action-rollback records demoted earned trust" \
    60 faber "automation/e2e-v140-k8s-action-rollback" \
    '([.status.trust[]? | select(.earned == "HITL")] | length) >= 1'

  local error_deploy_json
  error_deploy_json="$(kubectl -n e2e-v140 get deployment e2e-error-app -o json)"
  if ! printf '%s' "${error_deploy_json}" | jq -e '(.spec.template.metadata.annotations["kubectl.kubernetes.io/restartedAt"] // "") == ""' >/dev/null 2>&1; then
    printf '%s\n' "${error_deploy_json}" | jq '.spec.template.metadata.annotations'
    fail "Expected rollout-restart annotation to be rolled back on e2e-v140/e2e-error-app"
  fi
  log "Scenario 4(c) PASSED: log trigger -> failing preCheck -> HITL approve -> rollout-restart -> postCheck rollback and AITL->HITL demotion"

  # --- 4(d) Global Kill Switch ---
  log "Scenario 4(d): Verifying Global Kill Switch pause and resume"
  local pause_resp paused_trigger_resp paused_run_name resume_resp
  pause_resp="$(curl -fsS -X POST "http://127.0.0.1:18080/api/v1/system/pause" \
    -H "Content-Type: application/json" \
    -H "X-Faber-Origin: cli" \
    -d '{"paused":true,"reason":"e2e-v140-kill-switch"}')"
  if ! printf '%s' "${pause_resp}" | jq -e '(.paused // false) == true' >/dev/null 2>&1; then
    fail "Expected POST /api/v1/system/pause to set paused=true, got: ${pause_resp}"
  fi

  paused_trigger_resp="$(curl -fsS -X POST "http://127.0.0.1:18080/api/v1/policies/e2e-v140-webhook/runs" \
    -H "Content-Type: application/json" \
    -H "X-Faber-Origin: cli" \
    -d '{"namespace":"faber"}')"
  paused_run_name="$(printf '%s' "${paused_trigger_resp}" | jq -r '.name // ""')"
  if [ -z "${paused_run_name}" ]; then
    fail "Scenario 4(d) trigger while paused did not return an AutomationRun name: ${paused_trigger_resp}"
  fi

  wait_for_json_condition \
    "AutomationRun faber/${paused_run_name} is Skipped with Reason=SystemPaused" \
    60 faber "automationrun/${paused_run_name}" \
    '(.status.phase // "") == "Skipped" and ([.status.conditions[]? | select(.type == "Ready" and .reason == "SystemPaused")] | length > 0)'

  resume_resp="$(curl -fsS -X POST "http://127.0.0.1:18080/api/v1/system/pause" \
    -H "Content-Type: application/json" \
    -H "X-Faber-Origin: cli" \
    -d '{"paused":false,"reason":"e2e-v140-resumed"}')"
  if ! printf '%s' "${resume_resp}" | jq -e '(.paused // false) == false' >/dev/null 2>&1; then
    fail "Expected POST /api/v1/system/pause resume to set paused=false, got: ${resume_resp}"
  fi
  log "Scenario 4(d) PASSED: Global Kill Switch skipped run with SystemPaused and resumed cleanly"

  # --- 4(e) Shadow Mode Scorecard (Observe trustMode) ---
  log "Scenario 4(e): Verifying Observe trustMode shadowPlan and GET /api/v1/scorecard?days=7"
  local obs_trigger_resp obs_run_name obs_run_json healthy_deploy_json scorecard_json
  obs_trigger_resp="$(curl -fsS -X POST "http://127.0.0.1:18080/api/v1/policies/e2e-v140-shadow-observe/runs" \
    -H "Content-Type: application/json" \
    -H "X-Faber-Origin: cli" \
    -d '{"namespace":"faber"}')"
  obs_run_name="$(printf '%s' "${obs_trigger_resp}" | jq -r '.name // ""')"
  if [ -z "${obs_run_name}" ]; then
    fail "Scenario 4(e) trigger did not return an AutomationRun name: ${obs_trigger_resp}"
  fi

  wait_for_run_succeeded faber "${obs_run_name}" 120
  obs_run_json="$(kubectl -n faber get automationrun "${obs_run_name}" -o json)"
  if ! printf '%s' "${obs_run_json}" | jq -e '
    (.status.trustDecision.effective // "") == "Observe" and
    ([.status.actionResults[]? | select(.kind == "k8s_action" and .status == "observe")] | length) >= 1
  ' >/dev/null 2>&1; then
    printf '%s\n' "${obs_run_json}" | jq '.status'
    fail "Scenario 4(e) Observe run missing expected trustDecision.effective=Observe or observe actionResult"
  fi

  healthy_deploy_json="$(kubectl -n e2e-v140 get deployment e2e-healthy-app -o json)"
  if ! printf '%s' "${healthy_deploy_json}" | jq -e '(.spec.template.metadata.annotations["kubectl.kubernetes.io/restartedAt"] // "") == ""' >/dev/null 2>&1; then
    fail "Scenario 4(e) Observe mode unexpectedly mutated e2e-v140/e2e-healthy-app"
  fi

  scorecard_json="$(curl -fsS "http://127.0.0.1:18080/api/v1/scorecard?days=7")"
  stop_port_forward

  if ! printf '%s' "${scorecard_json}" | jq -e '
    (.windowDays // 0) == 7 and
    (.shadowRuns // 0) >= 1 and
    (.proposedActions // 0) >= 1 and
    ([.byPolicy[]? | select(.policyName == "e2e-v140-shadow-observe" and .namespace == "faber" and (.runs // 0) >= 1 and (.proposedActions // 0) >= 1)] | length) == 1
  ' >/dev/null 2>&1; then
    log "Observed scorecard payload: ${scorecard_json}"
    fail "Scenario 4(e) GET /api/v1/scorecard?days=7 missing expected shadow run metrics"
  fi
  log "Scenario 4(e) PASSED: Observe trustMode recorded shadowPlan with zero mutations and appeared in /api/v1/scorecard?days=7"

  log "Scenario 4 PASSED"
}

run_scenario_5() {
  log "=== Scenario 5: v1.5.0 Active Learning & Cross-Service Correlation ==="

  # Clean up Scenario 4 automations so Scenario 5 runs cleanly alongside Forgejo and e2e-v140 workloads.
  kubectl -n faber delete automation e2e-v140-k8s-action-rollback --ignore-not-found >/dev/null
  kubectl -n faber delete playbook e2e-v140-k8s-action-rollback --ignore-not-found >/dev/null

  # --- 5(c) Chart Backwards-Compatibility Check ---
  log "Scenario 5(c): Verifying Deployment omits default --learning flag while GET /api/v1/whoami reports learningEnabled=true"
  local deploy_s5_json whoami_s5
  deploy_s5_json="$(kubectl -n faber get deployment faber -o json)"
  if ! printf '%s' "${deploy_s5_json}" | jq -e '[.spec.template.spec.containers[0].args[]? | select(startswith("--learning"))] | length == 0' >/dev/null 2>&1; then
    printf '%s\n' "${deploy_s5_json}" | jq '.spec.template.spec.containers[0].args'
    fail "Expected Deployment faber to omit --learning flag at default for chart backwards compatibility"
  fi

  start_port_forward faber svc/faber 18080 8080 "http://127.0.0.1:18080/api/v1/whoami"
  whoami_s5="$(curl -fsS "http://127.0.0.1:18080/api/v1/whoami")"
  if ! printf '%s' "${whoami_s5}" | jq -e '(.learningEnabled // false) == true' >/dev/null 2>&1; then
    fail "Expected GET /api/v1/whoami to report learningEnabled=true by default, got: ${whoami_s5}"
  fi
  log "Scenario 5(c) PASSED: Deployment omits default --learning flag and /api/v1/whoami reports learningEnabled=true"

  kubectl apply -f "${SCRIPT_DIR}/manifests/scenario5-policies.yaml" >/dev/null
  wait_for_json_condition "Repository faber/e2e-forgejo-repo ready" 60 faber "repository/e2e-forgejo-repo" '(.status.ready // false) == true'
  wait_for_json_condition "Automation faber/e2e-v150-learning-hitl ready" 60 faber "automation/e2e-v150-learning-hitl" '(.status.ready // false) == true'
  wait_for_json_condition "Automation faber/e2e-v150-correlated-burst ready" 60 faber "automation/e2e-v150-correlated-burst" '(.status.ready // false) == true'

  # --- 5(a) Active Learning .faber/rules.md PR on real Forgejo ---
  log "Scenario 5(a): Triggering HITL rejection learning signal and proposing .faber/rules.md PR on real Forgejo"
  local rule_text="Never restart Deployment e2e-healthy-app during database pool incidents, inspect connection poolers first."
  local hitl_trigger_resp hitl_run_name hitl_run_json hitl_run_id reject_resp
  hitl_trigger_resp="$(curl -fsS -X POST "http://127.0.0.1:18080/api/v1/policies/e2e-v150-learning-hitl/runs" \
    -H "Content-Type: application/json" \
    -H "X-Faber-Origin: cli" \
    -d '{"namespace":"faber"}')"
  hitl_run_name="$(printf '%s' "${hitl_trigger_resp}" | jq -r '.name // ""')"
  if [ -z "${hitl_run_name}" ]; then
    fail "Scenario 5(a) trigger did not return an AutomationRun name: ${hitl_trigger_resp}"
  fi
  log "Triggered Scenario 5(a) HITL AutomationRun faber/${hitl_run_name}"

  wait_for_json_condition \
    "AutomationRun faber/${hitl_run_name} pauses in WaitingApproval" \
    90 faber "automationrun/${hitl_run_name}" \
    '(.status.phase // "") == "WaitingApproval" and (.status.approval.state // "") == "Pending"'

  hitl_run_json="$(kubectl -n faber get automationrun "${hitl_run_name}" -o json)"
  hitl_run_id="$(printf '%s' "${hitl_run_json}" | jq -r '.status.transcriptRef // ""')"
  if [ -z "${hitl_run_id}" ]; then
    fail "Scenario 5(a) WaitingApproval run missing status.transcriptRef run ID"
  fi

  reject_resp="$(curl -fsS -X POST "http://127.0.0.1:18080/api/v1/runs/${hitl_run_id}/reject" \
    -H "Content-Type: application/json" \
    -H "X-Faber-Origin: cli" \
    -d "{\"actor\":\"e2e-operator\",\"comment\":\"${rule_text}\"}")"
  if ! printf '%s' "${reject_resp}" | jq -e '(.decision // "") == "rejected"' >/dev/null 2>&1; then
    fail "Scenario 5(a) reject endpoint returned unexpected payload: ${reject_resp}"
  fi
  log "Rejected AutomationRun faber/${hitl_run_name} (runId=${hitl_run_id}) with learning rule comment"

  wait_for_json_condition \
    "AutomationRun faber/${hitl_run_name} reaches Cancelled after HITL rejection" \
    60 faber "automationrun/${hitl_run_name}" \
    '(.status.phase // "") == "Cancelled" and (.status.approval.state // "") == "Rejected"'

  local learn_before_json="" wait_start now_ts
  wait_start="$(date +%s)"
  while true; do
    learn_before_json="$(curl -fsS "http://127.0.0.1:18080/api/v1/learning?namespace=faber&repo=e2e-forgejo-repo" 2>/dev/null || true)"
    if [ -n "${learn_before_json}" ] && printf '%s' "${learn_before_json}" | jq -e '
      (.enabled // false) == true and
      ([.signals[]? | select((.source // "") == "hitl_rejection" and ((.ruleCandidate // "") | contains("e2e-healthy-app")))] | length) >= 1
    ' >/dev/null 2>&1; then
      log "Verified GET /api/v1/learning captured hitl_rejection learning signal for faber/e2e-forgejo-repo"
      break
    fi
    now_ts="$(date +%s)"
    if [ $((now_ts - wait_start)) -ge 30 ]; then
      log "Last GET /api/v1/learning payload: ${learn_before_json}"
      fail "Timed out waiting for hitl_rejection learning signal in GET /api/v1/learning"
    fi
    sleep 2
  done

  local propose_resp learn_after_json learning_pr_number
  propose_resp="$(curl -fsS -X POST "http://127.0.0.1:18080/api/v1/learning/propose" \
    -H "Content-Type: application/json" \
    -H "X-Faber-Origin: cli" \
    -d '{"namespace":"faber","repo":"e2e-forgejo-repo","force":true}')"
  if ! printf '%s' "${propose_resp}" | jq -e '
    (.status // "") == "pr_opened" and
    (.rulesFile // "") == ".faber/rules.md" and
    (.prNumber // 0) > 0
  ' >/dev/null 2>&1; then
    fail "Scenario 5(a) POST /api/v1/learning/propose returned unexpected payload: ${propose_resp}"
  fi
  learning_pr_number="$(printf '%s' "${propose_resp}" | jq -r '.prNumber // 0')"
  log "POST /api/v1/learning/propose opened Forgejo PR #${learning_pr_number}"

  learn_after_json="$(curl -fsS "http://127.0.0.1:18080/api/v1/learning?namespace=faber&repo=e2e-forgejo-repo")"
  stop_port_forward

  if ! printf '%s' "${learn_after_json}" | jq -e '
    (.enabled // false) == true and
    ([.signals[]? | select((.source // "") == "hitl_rejection" and (.consumedByProposalId // "") != "")] | length) >= 1 and
    ([.proposals[]? | select((.status // "") == "pr_opened" and (.rulesFile // "") == ".faber/rules.md" and (.prNumber // 0) > 0)] | length) >= 1
  ' >/dev/null 2>&1; then
    log "Observed GET /api/v1/learning after propose: ${learn_after_json}"
    fail "Scenario 5(a) GET /api/v1/learning missing consumed signal or pr_opened proposal"
  fi

  start_port_forward forgejo svc/forgejo 13000 3000 "http://127.0.0.1:13000/api/v1/version"
  local open_prs_json rules_file_json rules_file_content
  open_prs_json="$(curl -fsS -H "Authorization: token ${FORGEJO_TOKEN}" \
    "http://127.0.0.1:13000/api/v1/repos/faber-e2e/home-ops/pulls?state=open")"
  if ! printf '%s' "${open_prs_json}" | jq -e '
    [.[] | select((.head.ref // "") == "agent/learning/rules-update")] | length >= 1
  ' >/dev/null 2>&1; then
    log "Observed open Forgejo PRs: ${open_prs_json}"
    fail "Scenario 5(a) Forgejo repo faber-e2e/home-ops missing open PR on branch agent/learning/rules-update"
  fi

  rules_file_json="$(curl -fsS -H "Authorization: token ${FORGEJO_TOKEN}" \
    "http://127.0.0.1:13000/api/v1/repos/faber-e2e/home-ops/contents/.faber/rules.md?ref=agent/learning/rules-update")"
  stop_port_forward

  rules_file_content="$(printf '%s' "${rules_file_json}" | jq -r '.content // ""' | tr -d '\r\n' | base64 -d)"
  if ! printf '%s' "${rules_file_content}" | grep -Fq 'Never restart Deployment e2e-healthy-app during database pool incidents'; then
    log "Observed .faber/rules.md content: ${rules_file_content}"
    fail "Scenario 5(a) Forgejo branch agent/learning/rules-update .faber/rules.md missing distilled HITL rule"
  fi
  if ! printf '%s' "${rules_file_content}" | grep -Fq 'source: hitl_rejection'; then
    log "Observed .faber/rules.md content: ${rules_file_content}"
    fail "Scenario 5(a) Forgejo branch agent/learning/rules-update .faber/rules.md missing hitl_rejection provenance"
  fi
  log "Scenario 5(a) PASSED: Real Forgejo PR #${learning_pr_number} on agent/learning/rules-update contains distilled .faber/rules.md rule"

  # --- 5(b) Cross-Service Incident Correlation ---
  log "Scenario 5(b): Firing 4 distinct service CloudEvents sharing signature db-pool-exhausted within 1s"
  start_port_forward faber svc/faber-webhooks 18082 8082 "http://127.0.0.1:18082/healthz"

  local svc ce_resp
  for svc in billing-api checkout-api orders-api payments-api; do
    ce_resp="$(curl -fsS -X POST "http://127.0.0.1:18082/webhooks/e2e-v150-correlated" \
      -H "Content-Type: application/cloudevents+json" \
      -d "{\"specversion\":\"1.0\",\"type\":\"dev.faberops.app.incident\",\"source\":\"svc/${svc}\",\"id\":\"e2e-v150-corr-${svc}\",\"datacontenttype\":\"application/json\",\"data\":{\"signature\":\"db-pool-exhausted\",\"namespace\":\"e2e-v140\",\"service\":\"${svc}\",\"summary\":\"${svc} failed with db-pool-exhausted\"}}")"
    if ! printf '%s' "${ce_resp}" | jq -e '(.status // "") == "correlated"' >/dev/null 2>&1; then
      fail "Scenario 5(b) webhook CloudEvent for ${svc} did not return status=correlated: ${ce_resp}"
    fi
  done
  stop_port_forward
  log "All 4 service CloudEvents accepted into 5s correlation window"

  local corr_runs_json="" corr_run_count=0 corr_run_name="" corr_run_json=""
  wait_start="$(date +%s)"
  while true; do
    corr_runs_json="$(kubectl -n faber get automationruns -l faberops.dev/automation=e2e-v150-correlated-burst -o json 2>/dev/null || true)"
    corr_run_count="$(printf '%s' "${corr_runs_json}" | jq -r '.items | length' 2>/dev/null || echo 0)"
    if [ "${corr_run_count}" -ge 1 ]; then
      break
    fi
    now_ts="$(date +%s)"
    if [ $((now_ts - wait_start)) -ge 45 ]; then
      fail "Timed out waiting for correlated AutomationRun for automation e2e-v150-correlated-burst after 5s window"
    fi
    sleep 2
  done

  # Wait briefly after flush to ensure no duplicate runs were emitted for the other 3 services.
  sleep 2
  corr_runs_json="$(kubectl -n faber get automationruns -l faberops.dev/automation=e2e-v150-correlated-burst -o json)"
  corr_run_count="$(printf '%s' "${corr_runs_json}" | jq -r '.items | length')"
  if [ "${corr_run_count}" -ne 1 ]; then
    printf '%s\n' "${corr_runs_json}" | jq '[.items[] | {name: .metadata.name, status: .status}]'
    fail "Scenario 5(b) expected EXACTLY 1 correlated AutomationRun, got ${corr_run_count}"
  fi

  corr_run_name="$(printf '%s' "${corr_runs_json}" | jq -r '.items[0].metadata.name // ""')"
  log "Verified 4-service CloudEvent burst collapsed into single AutomationRun faber/${corr_run_name}"

  wait_for_run_succeeded faber "${corr_run_name}" 120

  corr_runs_json="$(kubectl -n faber get automationruns -l faberops.dev/automation=e2e-v150-correlated-burst -o json)"
  corr_run_count="$(printf '%s' "${corr_runs_json}" | jq -r '.items | length')"
  if [ "${corr_run_count}" -ne 1 ]; then
    fail "Scenario 5(b) expected EXACTLY 1 correlated AutomationRun after completion, got ${corr_run_count}"
  fi

  corr_run_json="$(kubectl -n faber get automationrun "${corr_run_name}" -o json)"
  if ! printf '%s' "${corr_run_json}" | jq -e '
    (.status.phase // "") == "Succeeded" and
    (.metadata.annotations["faberops.dev/correlation-group-by"] // "") == "signature" and
    (.metadata.annotations["faberops.dev/correlation-absorbed-count"] // "") == "3" and
    (.spec.input.correlation.groupBy // "") == "signature" and
    (.spec.input.correlation.absorbedCount // 0) == 3 and
    ((.spec.input.correlation.affectedWorkloads // []) | length) == 4 and
    ([.spec.input.correlation.affectedWorkloads[]? | select(contains("billing-api"))] | length) == 1 and
    ([.spec.input.correlation.affectedWorkloads[]? | select(contains("checkout-api"))] | length) == 1 and
    ([.spec.input.correlation.affectedWorkloads[]? | select(contains("orders-api"))] | length) == 1 and
    ([.spec.input.correlation.affectedWorkloads[]? | select(contains("payments-api"))] | length) == 1
  ' >/dev/null 2>&1; then
    printf '%s\n' "${corr_run_json}" | jq '{annotations: .metadata.annotations, input: .spec.input, status: .status}'
    fail "Scenario 5(b) correlated AutomationRun missing expected absorbedCount=3 or 4 affectedWorkloads"
  fi
  log "Scenario 5(b) PASSED: 4 distinct service CloudEvents collapsed into 1 Succeeded AutomationRun (absorbedCount=3, affectedWorkloads=4)"

  log "Scenario 5 PASSED"
}

run_scenario_6() {
  log "=== Scenario 6: v1.6.0 TargetCluster, Trusted-Proxy Ownership ACL Quorum, and Hub/Spoke Fleet ==="

  # Clean up Scenario 5 automations so Scenario 6 starts with a clean automation set.
  kubectl -n faber delete automation e2e-v150-learning-hitl e2e-v150-correlated-burst --ignore-not-found >/dev/null
  kubectl -n faber delete playbook e2e-v150-learning-hitl e2e-v150-correlated-burst --ignore-not-found >/dev/null

  # --- 6(a) TargetCluster installation, chart default flag check, and GET /api/v1/clusters ---
  log "Scenario 6(a): Verifying TargetCluster installation, default flag omission, and GET /api/v1/clusters"
  kubectl get crd targetclusters.faberops.dev >/dev/null
  local crd_count
  crd_count="$(kubectl get crds -o json | jq '[.items[] | select(.metadata.name | endswith(".faberops.dev"))] | length')"
  if [ "${crd_count}" -ne 7 ]; then
    fail "Expected 7 faberops.dev v1beta1 CRDs installed (including TargetCluster), got ${crd_count}"
  fi
  log "Verified ${crd_count} faberops.dev CRDs installed including targetclusters.faberops.dev"

  local deploy_s6_default
  deploy_s6_default="$(kubectl -n faber get deployment faber -o json)"
  if ! printf '%s' "${deploy_s6_default}" | jq -e '[.spec.template.spec.containers[0].args[]? | select(startswith("--trusted-proxy") or startswith("--fleet-"))] | length == 0' >/dev/null 2>&1; then
    printf '%s\n' "${deploy_s6_default}" | jq '.spec.template.spec.containers[0].args'
    fail "Expected default Deployment faber to omit --trusted-proxy-* and --fleet-* flags"
  fi

  kubectl -n faber create serviceaccount e2e-remote-reader --dry-run=client -o yaml | kubectl apply -f - >/dev/null
  local remote_token remote_ca_file
  remote_token="$(kubectl -n faber create token e2e-remote-reader --duration=1h)"
  remote_ca_file="$(mktemp /tmp/faber-e2e-ca.XXXXXX)"
  kubectl -n faber get configmap kube-root-ca.crt -o jsonpath='{.data.ca\.crt}' > "${remote_ca_file}"
  kubectl -n faber create secret generic e2e-target-cluster-creds \
    --from-literal=token="${remote_token}" \
    --from-file=ca.crt="${remote_ca_file}" \
    --dry-run=client -o yaml | kubectl apply -f - >/dev/null
  rm -f "${remote_ca_file}"

  cat <<'EOF' | kubectl apply -f - >/dev/null
apiVersion: faberops.dev/v1beta1
kind: TargetCluster
metadata:
  name: e2e-remote-cluster
  namespace: faber
spec:
  apiServer:
    url: https://kubernetes.default.svc:443
    bearerTokenSecretRef:
      name: e2e-target-cluster-creds
      key: token
    caSecretRef:
      name: e2e-target-cluster-creds
      key: ca.crt
  allowedNamespaces:
    - e2e-v140
  defaultNamespace: e2e-v140
  labels:
    env: e2e
    tier: workload
EOF

  wait_for_json_condition \
    "TargetCluster faber/e2e-remote-cluster reaches Ready=True with Kubernetes server version" \
    60 faber "targetcluster/e2e-remote-cluster" \
    '(.status.ready // false) == true and (.status.kubernetesVersion // "") != ""'

  start_port_forward faber svc/faber 18080 8080 "http://127.0.0.1:18080/api/v1/whoami"
  local clusters_json
  clusters_json="$(curl -fsS "http://127.0.0.1:18080/api/v1/clusters")"
  stop_port_forward

  if printf '%s' "${clusters_json}" | grep -q "e2e-target-cluster-creds"; then
    fail "GET /api/v1/clusters leaked credential Secret name: ${clusters_json}"
  fi
  if ! printf '%s' "${clusters_json}" | jq -e '
    [.[] | select(
      .name == "e2e-remote-cluster" and
      .namespace == "faber" and
      .ready == true and
      .readOnly == true and
      (.kubernetesVersion // "") != "" and
      (.allowedNamespaces == ["e2e-v140"])
    )] | length == 1
  ' >/dev/null 2>&1; then
    fail "GET /api/v1/clusters missing expected TargetCluster view: ${clusters_json}"
  fi
  log "Scenario 6(a) PASSED: TargetCluster ready and GET /api/v1/clusters returned redacted cluster view"

  # --- 6(b) Trusted-Proxy Identity & Ownership ACL 2-of-2 Distinct Owner Quorum ---
  log "Scenario 6(b): Upgrading faber to Fleet Hub with trusted-proxy headers and verifying 2-of-2 ownership ACL quorum"
  local fleet_shared_token="e2e-v160-fleet-shared-token"
  kubectl -n faber create secret generic e2e-fleet-token \
    --from-literal=token="${fleet_shared_token}" \
    --dry-run=client -o yaml | kubectl apply -f - >/dev/null

  helm upgrade --install faber "${REPO_ROOT}/charts/faber" \
    --namespace faber \
    --create-namespace \
    --set image.repository="${FABER_IMAGE_REPO}" \
    --set image.tag="${FABER_IMAGE_TAG}" \
    --set image.pullPolicy=IfNotPresent \
    --set auth.trustedProxy.userHeader=X-Remote-User \
    --set auth.trustedProxy.groupsHeader=X-Remote-Groups \
    --set fleet.role=hub \
    --set fleet.tokenExistingSecret=e2e-fleet-token \
    --set-json 'controller.watchNamespaces=["faber","e2e-v140"]' \
    --set networkPolicy.enabled=true \
    --set-json 'networkPolicy.llmNamespaces=["faber-e2e-infra"]' \
    --wait --timeout 180s

  kubectl apply -f "${SCRIPT_DIR}/manifests/scenario6-policies.yaml" >/dev/null
  wait_for_json_condition "TrustPolicy faber/e2e-v160-acl-trust ready" 60 faber "trustpolicy/e2e-v160-acl-trust" '([.status.conditions[]? | select(.type == "Ready" and .status == "True")] | length) >= 1'
  wait_for_json_condition "Automation faber/e2e-v160-acl-quorum ready" 60 faber "automation/e2e-v160-acl-quorum" '(.status.ready // false) == true'

  start_port_forward faber svc/faber 18080 8080 "http://127.0.0.1:18080/api/v1/whoami"

  local whoami_s6
  whoami_s6="$(curl -fsS "http://127.0.0.1:18080/api/v1/whoami" \
    -H "X-Remote-User: alice@example.com" \
    -H "X-Remote-Groups: payments-team")"
  if ! printf '%s' "${whoami_s6}" | jq -e '
    .authenticated == true and
    .trustedProxy == true and
    .authMode == "trusted-proxy" and
    .fleetRole == "hub" and
    .subject == "alice@example.com"
  ' >/dev/null 2>&1; then
    fail "Scenario 6(b) GET /api/v1/whoami returned unexpected payload: ${whoami_s6}"
  fi

  local http_code body_file
  body_file="$(mktemp /tmp/faber-e2e-s6.XXXXXX)"

  # Unauthenticated trigger fails closed with HTTP 401.
  http_code="$(curl -sS -o "${body_file}" -w '%{http_code}' -X POST \
    "http://127.0.0.1:18080/api/v1/policies/faber/e2e-v160-acl-quorum/run" \
    -H "Content-Type: application/json" \
    -d '{}')"
  if [ "${http_code}" -ne 401 ]; then
    fail "Scenario 6(b) expected HTTP 401 on missing trusted-proxy header, got ${http_code}: $(cat "${body_file}")"
  fi

  # Non-owner trigger fails closed with HTTP 403.
  http_code="$(curl -sS -o "${body_file}" -w '%{http_code}' -X POST \
    "http://127.0.0.1:18080/api/v1/policies/faber/e2e-v160-acl-quorum/run" \
    -H "Content-Type: application/json" \
    -H "X-Remote-User: mallory@example.com" \
    -H "X-Remote-Groups: other-team" \
    -d '{}')"
  if [ "${http_code}" -ne 403 ]; then
    fail "Scenario 6(b) expected HTTP 403 on non-owner trigger, got ${http_code}: $(cat "${body_file}")"
  fi

  # Authorized owner alice@example.com triggers the run.
  local acl_trigger_resp acl_run_name acl_run_json acl_run_id
  acl_trigger_resp="$(curl -fsS -X POST \
    "http://127.0.0.1:18080/api/v1/policies/faber/e2e-v160-acl-quorum/run" \
    -H "Content-Type: application/json" \
    -H "X-Faber-Origin: cli" \
    -H "X-Remote-User: alice@example.com" \
    -H "X-Remote-Groups: payments-team" \
    -d '{}')"
  acl_run_name="$(printf '%s' "${acl_trigger_resp}" | jq -r '.name // ""')"
  if [ -z "${acl_run_name}" ]; then
    fail "Scenario 6(b) authorized owner trigger did not return AutomationRun name: ${acl_trigger_resp}"
  fi
  log "Triggered Scenario 6(b) ACL quorum run faber/${acl_run_name} as alice@example.com"

  wait_for_json_condition \
    "AutomationRun faber/${acl_run_name} enters WaitingApproval requiring 2 approvals" \
    120 faber "automationrun/${acl_run_name}" \
    '(.status.phase // "") == "WaitingApproval" and (.status.approval.state // "") == "Pending" and (.status.approval.requiredApprovals // 0) == 2'

  acl_run_json="$(kubectl -n faber get automationrun "${acl_run_name}" -o json)"
  acl_run_id="$(printf '%s' "${acl_run_json}" | jq -r '.status.transcriptRef // ""')"
  if [ -z "${acl_run_id}" ]; then
    fail "Scenario 6(b) WaitingApproval run missing status.transcriptRef run ID"
  fi

  # Non-owner approve rejected with HTTP 403.
  http_code="$(curl -sS -o "${body_file}" -w '%{http_code}' -X POST \
    "http://127.0.0.1:18080/api/v1/runs/${acl_run_id}/approve" \
    -H "Content-Type: application/json" \
    -H "X-Faber-Origin: cli" \
    -H "X-Remote-User: mallory@example.com" \
    -H "X-Remote-Groups: other-team" \
    -d '{"comment":"non-owner attempt"}')"
  if [ "${http_code}" -ne 403 ]; then
    fail "Scenario 6(b) expected HTTP 403 on non-owner approve, got ${http_code}: $(cat "${body_file}")"
  fi

  # Self-approval by triggering owner alice@example.com rejected with HTTP 403.
  http_code="$(curl -sS -o "${body_file}" -w '%{http_code}' -X POST \
    "http://127.0.0.1:18080/api/v1/runs/${acl_run_id}/approve" \
    -H "Content-Type: application/json" \
    -H "X-Faber-Origin: cli" \
    -H "X-Remote-User: alice@example.com" \
    -H "X-Remote-Groups: payments-team" \
    -d '{"comment":"self-approval must fail"}')"
  if [ "${http_code}" -ne 403 ]; then
    fail "Scenario 6(b) expected HTTP 403 on self-approval, got ${http_code}: $(cat "${body_file}")"
  fi

  # First distinct owner vote by bob@example.com -> HTTP 200 PendingQuorum=true (ignoring spoofed actor).
  local vote1_resp vote2_resp
  vote1_resp="$(curl -fsS -X POST \
    "http://127.0.0.1:18080/api/v1/runs/${acl_run_id}/approve" \
    -H "Content-Type: application/json" \
    -H "X-Faber-Origin: cli" \
    -H "X-Remote-User: bob@example.com" \
    -H "X-Remote-Groups: payments-team" \
    -d '{"actor":"spoofed-actor","comment":"first distinct owner approval"}')"
  if ! printf '%s' "${vote1_resp}" | jq -e '
    .pendingQuorum == true and
    .requiredApprovals == 2 and
    (.approvals | length) == 1 and
    .approvals[0].actor == "bob@example.com"
  ' >/dev/null 2>&1; then
    fail "Scenario 6(b) unexpected vote 1 response: ${vote1_resp}"
  fi

  # Duplicate vote by bob@example.com -> HTTP 409 Conflict.
  http_code="$(curl -sS -o "${body_file}" -w '%{http_code}' -X POST \
    "http://127.0.0.1:18080/api/v1/runs/${acl_run_id}/approve" \
    -H "Content-Type: application/json" \
    -H "X-Faber-Origin: cli" \
    -H "X-Remote-User: bob@example.com" \
    -H "X-Remote-Groups: payments-team" \
    -d '{"comment":"duplicate vote must fail"}')"
  if [ "${http_code}" -ne 409 ]; then
    fail "Scenario 6(b) expected HTTP 409 on duplicate vote, got ${http_code}: $(cat "${body_file}")"
  fi

  # Second distinct owner vote by carol@example.com -> HTTP 200 quorum reached!
  vote2_resp="$(curl -fsS -X POST \
    "http://127.0.0.1:18080/api/v1/runs/${acl_run_id}/approve" \
    -H "Content-Type: application/json" \
    -H "X-Faber-Origin: cli" \
    -H "X-Remote-User: carol@example.com" \
    -H "X-Remote-Groups: payments-team" \
    -d '{"comment":"second distinct owner completes quorum"}')"
  if ! printf '%s' "${vote2_resp}" | jq -e '
    (.pendingQuorum // false) == false and
    .decision == "approved" and
    (.approvals | length) == 2 and
    .decidedBy == "carol@example.com"
  ' >/dev/null 2>&1; then
    fail "Scenario 6(b) unexpected vote 2 response: ${vote2_resp}"
  fi
  rm -f "${body_file}"

  wait_for_run_succeeded faber "${acl_run_name}" 120
  log "Scenario 6(b) PASSED: trusted-proxy ACL enforced 401/403/409 and completed 2-of-2 distinct owner quorum"

  # --- 6(c) Hub/Spoke Fleet Sync + Remote Approval Command Flow ---
  log "Scenario 6(c): Installing namespaced faber-spoke and verifying Hub/Spoke sync and remote approval execution"
  ensure_namespace faber-spoke
  kubectl -n faber-spoke create secret generic e2e-fleet-token \
    --from-literal=token="${fleet_shared_token}" \
    --dry-run=client -o yaml | kubectl apply -f - >/dev/null

  helm upgrade --install faber-spoke "${REPO_ROOT}/charts/faber" \
    --namespace faber-spoke \
    --skip-crds \
    --set rbac.namespaced=true \
    --set image.repository="${FABER_IMAGE_REPO}" \
    --set image.tag="${FABER_IMAGE_TAG}" \
    --set image.pullPolicy=IfNotPresent \
    --set fleet.role=spoke \
    --set fleet.hubUrl=http://faber.faber.svc.cluster.local:8080 \
    --set fleet.clusterId=kind-spoke-eu \
    --set "fleet.displayName=Kind Spoke EU" \
    --set fleet.region=eu-central-1 \
    --set fleet.syncInterval=3s \
    --set fleet.tokenExistingSecret=e2e-fleet-token \
    --set networkPolicy.enabled=true \
    --set-json 'networkPolicy.llmNamespaces=["faber-e2e-infra"]' \
    --set-json 'networkPolicy.extraEgress=[{"to":[{"namespaceSelector":{"matchLabels":{"kubernetes.io/metadata.name":"faber"}}}],"ports":[{"protocol":"TCP","port":8080}]}]' \
    --wait --timeout 180s

  create_mockllm_secret_and_profile faber-spoke spoke-mockllm
  cat <<EOF | kubectl apply -f - >/dev/null
apiVersion: apps/v1
kind: Deployment
metadata:
  name: e2e-spoke-app
  namespace: faber-spoke
spec:
  replicas: 0
  selector:
    matchLabels:
      app.kubernetes.io/name: e2e-spoke-app
  template:
    metadata:
      labels:
        app.kubernetes.io/name: e2e-spoke-app
    spec:
      containers:
        - name: app
          image: ${SANDBOX_IMAGE_REPO}:${SANDBOX_IMAGE_TAG}
          command: ["sh", "-c", "sleep 3600"]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: faber-spoke-workload-patch
  namespace: faber-spoke
rules:
  - apiGroups:
      - apps
    resources:
      - deployments
    verbs:
      - get
      - list
      - patch
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: faber-spoke-workload-patch
  namespace: faber-spoke
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: Role
  name: faber-spoke-workload-patch
subjects:
  - kind: ServiceAccount
    name: faber-spoke
    namespace: faber-spoke
EOF
  kubectl apply -f "${SCRIPT_DIR}/manifests/scenario6-spoke-policies.yaml" >/dev/null
  wait_for_json_condition "Automation faber-spoke/e2e-v160-spoke-hitl ready" 60 faber-spoke "automation/e2e-v160-spoke-hitl" '(.status.ready // false) == true'

  local spoke_run_name="e2e-v160-spoke-run-1"
  kubectl -n faber-spoke delete automationrun "${spoke_run_name}" --ignore-not-found >/dev/null
  cat <<EOF | kubectl apply -f - >/dev/null
apiVersion: faberops.dev/v1beta1
kind: AutomationRun
metadata:
  name: ${spoke_run_name}
  namespace: faber-spoke
spec:
  automationRef:
    name: e2e-v160-spoke-hitl
  triggerSource: manual
  triggerOrigin: crd
  actor: spoke-requester@example.com
EOF

  wait_for_json_condition \
    "AutomationRun faber-spoke/${spoke_run_name} enters WaitingApproval" \
    120 faber-spoke "automationrun/${spoke_run_name}" \
    '(.status.phase // "") == "WaitingApproval" and (.status.approval.state // "") == "Pending"'

  local spoke_run_json spoke_run_id
  spoke_run_json="$(kubectl -n faber-spoke get automationrun "${spoke_run_name}" -o json)"
  spoke_run_id="$(printf '%s' "${spoke_run_json}" | jq -r '.status.transcriptRef // ""')"
  if [ -z "${spoke_run_id}" ]; then
    fail "Scenario 6(c) spoke WaitingApproval run missing status.transcriptRef run ID"
  fi

  # Poll Hub until kind-spoke-eu is online and spoke_run_id appears in WaitingApproval.
  local fleet_start fleet_now fleet_clusters_json fleet_runs_json
  fleet_start="$(date +%s)"
  while true; do
    fleet_clusters_json="$(curl -fsS "http://127.0.0.1:18080/api/v1/fleet/clusters")"
    fleet_runs_json="$(curl -fsS "http://127.0.0.1:18080/api/v1/fleet/runs?cluster=kind-spoke-eu")"
    if printf '%s' "${fleet_clusters_json}" | jq -e '[.[] | select(.clusterId == "kind-spoke-eu" and .status == "online")] | length == 1' >/dev/null 2>&1 && \
       printf '%s' "${fleet_runs_json}" | jq -e --arg rid "${spoke_run_id}" '[.[] | select(.clusterId == "kind-spoke-eu" and .runId == $rid and .phase == "WaitingApproval")] | length == 1' >/dev/null 2>&1; then
      log "Verified Fleet Hub reports kind-spoke-eu online and run ${spoke_run_id} WaitingApproval"
      break
    fi
    fleet_now="$(date +%s)"
    if [ $((fleet_now - fleet_start)) -ge 60 ]; then
      log "Hub fleet clusters: ${fleet_clusters_json}"
      log "Hub fleet runs: ${fleet_runs_json}"
      fail "Scenario 6(c) timed out waiting for spoke sync to Fleet Hub"
    fi
    sleep 2
  done

  # Queue remote approval command from Hub with trusted-proxy verified identity.
  local fleet_cmd_file fleet_cmd_code fleet_cmd_json
  fleet_cmd_file="$(mktemp /tmp/faber-e2e-fleet-cmd.XXXXXX)"
  fleet_cmd_code="$(curl -sS -o "${fleet_cmd_file}" -w '%{http_code}' -X POST \
    "http://127.0.0.1:18080/api/v1/fleet/clusters/kind-spoke-eu/runs/${spoke_run_id}/approve" \
    -H "Content-Type: application/json" \
    -H "X-Faber-Origin: cli" \
    -H "X-Remote-User: alice@example.com" \
    -H "X-Remote-Groups: sre" \
    -d '{"comment":"Remote approval queued from Fleet Hub in kind E2E"}')"
  fleet_cmd_json="$(cat "${fleet_cmd_file}")"
  rm -f "${fleet_cmd_file}"
  if [ "${fleet_cmd_code}" -ne 202 ]; then
    fail "Scenario 6(c) expected HTTP 202 from Fleet approve endpoint, got ${fleet_cmd_code}: ${fleet_cmd_json}"
  fi
  if ! printf '%s' "${fleet_cmd_json}" | jq -e --arg rid "${spoke_run_id}" '
    .clusterId == "kind-spoke-eu" and
    .runId == $rid and
    .action == "approve" and
    .actor == "alice@example.com"
  ' >/dev/null 2>&1; then
    fail "Scenario 6(c) unexpected queued FleetCommand payload: ${fleet_cmd_json}"
  fi
  log "Queued Fleet approve command on Hub for kind-spoke-eu/${spoke_run_id} as alice@example.com"

  # Wait for Spoke to pull, execute, ack, and complete AutomationRun as Succeeded.
  wait_for_run_succeeded faber-spoke "${spoke_run_name}" 120
  spoke_run_json="$(kubectl -n faber-spoke get automationrun "${spoke_run_name}" -o json)"
  if ! printf '%s' "${spoke_run_json}" | jq -e '
    (.status.approval.state // "") == "Approved" and
    (.status.approval.decidedBy // "") == "alice@example.com"
  ' >/dev/null 2>&1; then
    printf '%s\n' "${spoke_run_json}" | jq '.status'
    fail "Scenario 6(c) Spoke AutomationRun missing Approved status or decidedBy=alice@example.com"
  fi

  # Verify Hub receives updated Succeeded phase on next spoke sync cycle.
  fleet_start="$(date +%s)"
  while true; do
    fleet_runs_json="$(curl -fsS "http://127.0.0.1:18080/api/v1/fleet/runs?cluster=kind-spoke-eu")"
    if printf '%s' "${fleet_runs_json}" | jq -e --arg rid "${spoke_run_id}" '[.[] | select(.clusterId == "kind-spoke-eu" and .runId == $rid and .phase == "Succeeded")] | length == 1' >/dev/null 2>&1; then
      log "Verified Fleet Hub synced Succeeded phase for kind-spoke-eu/${spoke_run_id}"
      break
    fi
    fleet_now="$(date +%s)"
    if [ $((fleet_now - fleet_start)) -ge 60 ]; then
      log "Hub fleet runs: ${fleet_runs_json}"
      fail "Scenario 6(c) timed out waiting for Fleet Hub to observe Succeeded phase"
    fi
    sleep 2
  done

  stop_port_forward
  helm uninstall faber-spoke --namespace faber-spoke >/dev/null
  kubectl -n faber-spoke wait --for=delete pod -l app.kubernetes.io/instance=faber-spoke --timeout=90s >/dev/null 2>&1 || true

  log "Scenario 6(c) PASSED: Hub/Spoke Fleet sync and remote approval executed end-to-end"
  log "Scenario 6 PASSED"
}

run_scenario_7() {
  log "=== Scenario 7: v1.7.0 Composable Catalog API, Declarative Render/Apply, Metrics, and SPA Route ==="

  # Clean up Scenario 6 automations and upgrade Faber to clean default cluster-wide mode
  # with extra RBAC rules required by recipes/cert-and-secret-watch.
  kubectl -n faber delete automation e2e-v160-acl-quorum --ignore-not-found >/dev/null
  kubectl -n faber delete playbook e2e-v160-acl-quorum --ignore-not-found >/dev/null
  kubectl -n faber delete trustpolicy e2e-v160-acl-trust --ignore-not-found >/dev/null
  kubectl -n faber delete targetcluster e2e-remote-cluster --ignore-not-found >/dev/null

  helm upgrade --install faber "${REPO_ROOT}/charts/faber" \
    --namespace faber \
    --create-namespace \
    --set image.repository="${FABER_IMAGE_REPO}" \
    --set image.tag="${FABER_IMAGE_TAG}" \
    --set image.pullPolicy=IfNotPresent \
    --set networkPolicy.enabled=true \
    --set-json 'networkPolicy.llmNamespaces=["faber-e2e-infra"]' \
    --set-json 'rbac.extraClusterRules=[{"apiGroups":["external-secrets.io"],"resources":["externalsecrets","clustersecretstores"],"verbs":["get","list"]},{"apiGroups":["cert-manager.io"],"resources":["certificates","certificaterequests","clusterissuers"],"verbs":["get","list"]}]' \
    --wait --timeout 180s

  local deploy_s7_json
  deploy_s7_json="$(kubectl -n faber get deployment faber -o json)"
  if ! printf '%s' "${deploy_s7_json}" | jq -e '[.spec.template.spec.containers[0].args[]? | select(startswith("--catalog-"))] | length == 0' >/dev/null 2>&1; then
    printf '%s\n' "${deploy_s7_json}" | jq '.spec.template.spec.containers[0].args'
    fail "Scenario 7 expected default Deployment faber to omit --catalog-* flags"
  fi
  log "Verified Deployment faber omits default --catalog-* flags"

  local test_ns="faber"
  create_mockllm_secret_and_profile "${test_ns}" default-mockllm

  start_port_forward faber svc/faber 18080 8080 "http://127.0.0.1:18080/api/v1/whoami"

  # --- 7(a) GET /api/v1/catalog returns all 4 Catalog v2 categories ---
  log "Scenario 7(a): Verifying GET /api/v1/catalog returns all 4 Catalog v2 categories"
  local catalog_list_json
  catalog_list_json="$(curl -fsS "http://127.0.0.1:18080/api/v1/catalog")"
  if ! printf '%s' "${catalog_list_json}" | jq -e '
    (.count // 0) > 0 and
    ([.items[] | select(.category == "playbooks")] | length) >= 1 and
    ([.items[] | select(.category == "connectors")] | length) >= 1 and
    ([.items[] | select(.category == "signatures")] | length) >= 1 and
    ([.items[] | select(.category == "validators")] | length) >= 1
  ' >/dev/null 2>&1; then
    log "Observed GET /api/v1/catalog payload: ${catalog_list_json}"
    fail "Scenario 7(a) GET /api/v1/catalog missing one or more required Catalog v2 categories (playbooks, connectors, signatures, validators)"
  fi
  log "Scenario 7(a) PASSED: GET /api/v1/catalog returned packs across playbooks, connectors, signatures, and validators"

  # --- 7(b) GET /api/v1/catalog/playbooks/cert-and-secret-watch returns detail + rbacDelta ---
  log "Scenario 7(b): Verifying GET /api/v1/catalog/playbooks/cert-and-secret-watch returns pack detail and rbacDelta"
  local pack_detail_json
  pack_detail_json="$(curl -fsS "http://127.0.0.1:18080/api/v1/catalog/playbooks/cert-and-secret-watch")"
  if ! printf '%s' "${pack_detail_json}" | jq -e '
    .id == "playbooks/cert-and-secret-watch" and
    .category == "playbooks" and
    (.templateYaml // "") != "" and
    ((.rbacDelta.read // []) | length) >= 1 and
    (.rbacDelta.helmRbacValues // "") != ""
  ' >/dev/null 2>&1; then
    log "Observed pack detail payload: ${pack_detail_json}"
    fail "Scenario 7(b) GET /api/v1/catalog/playbooks/cert-and-secret-watch missing expected detail or rbacDelta"
  fi
  log "Scenario 7(b) PASSED: pack detail includes templateYaml and non-empty rbacDelta"

  # --- 7(c) POST /api/v1/catalog/render -> kubectl apply rendered Connector + Playbook/Automation ---
  log "Scenario 7(c): Rendering Connector and Playbook/Automation YAML via POST /api/v1/catalog/render and applying into ${test_ns}"
  local conn_render_json conn_yaml pb_render_json pb_yaml
  conn_render_json="$(curl -fsS -X POST "http://127.0.0.1:18080/api/v1/catalog/render" \
    -H "Content-Type: application/json" \
    -d "{\"category\":\"connectors\",\"name\":\"prometheus\",\"namespace\":\"${test_ns}\",\"params\":{\"name\":\"e2e-v200-prometheus\"}}")"
  conn_yaml="$(printf '%s' "${conn_render_json}" | jq -r '.yaml // ""')"
  if ! printf '%s' "${conn_yaml}" | grep -Fq '# faber-catalog:' || ! printf '%s' "${conn_yaml}" | grep -Fq 'faberops.dev/catalog-source'; then
    log "Observed rendered Connector YAML: ${conn_yaml}"
    fail "Scenario 7(c) rendered connectors/prometheus YAML missing # faber-catalog: or faberops.dev/catalog-source"
  fi

  pb_render_json="$(curl -fsS -X POST "http://127.0.0.1:18080/api/v1/catalog/render" \
    -H "Content-Type: application/json" \
    -d "{\"category\":\"playbooks\",\"name\":\"cert-and-secret-watch\",\"namespace\":\"${test_ns}\",\"params\":{\"name\":\"e2e-v200-cert-watch\",\"modelConnector\":\"default-mockllm\"}}")"
  pb_yaml="$(printf '%s' "${pb_render_json}" | jq -r '.yaml // ""')"
  if ! printf '%s' "${pb_yaml}" | grep -Fq '# faber-catalog:' || ! printf '%s' "${pb_yaml}" | grep -Fq 'faberops.dev/catalog-source'; then
    log "Observed rendered Playbook/Automation YAML: ${pb_yaml}"
    fail "Scenario 7(c) rendered playbooks/cert-and-secret-watch YAML missing # faber-catalog: or faberops.dev/catalog-source"
  fi
  if ! printf '%s' "${pb_render_json}" | jq -e '((.rbacDelta.read // []) | length) >= 1' >/dev/null 2>&1; then
    fail "Scenario 7(c) POST /api/v1/catalog/render missing rbacDelta for playbooks/cert-and-secret-watch"
  fi

  printf '%s\n' "${conn_yaml}" | kubectl apply -f - >/dev/null
  printf '%s\n' "${pb_yaml}" | kubectl apply -f - >/dev/null

  wait_for_json_condition \
    "Connector ${test_ns}/e2e-v200-prometheus admitted and reconciled Ready=True" \
    60 "${test_ns}" "connector/e2e-v200-prometheus" \
    '(.status.ready // false) == true and (.metadata.annotations["faberops.dev/catalog-source"] // "") != ""'

  wait_for_json_condition \
    "Automation ${test_ns}/e2e-v200-cert-watch admitted and reconciled Ready=True" \
    60 "${test_ns}" "automation/e2e-v200-cert-watch" \
    '(.status.ready // false) == true and (.metadata.annotations["faberops.dev/catalog-source"] // "") != ""'
  log "Scenario 7(c) PASSED: rendered Connector, Playbook, and Automation admitted and reconciled Ready=True with catalog provenance annotations"

  # --- 7(d) Controller returns JSON 404 on browser paths, standalone Proba serves HTML 200 ---
  log "Scenario 7(d): Verifying controller returns 404 on GET /catalog and standalone Proba serves HTTP 200 HTML"
  local ctrl_spa_code
  ctrl_spa_code="$(curl -sS -o /dev/null -w '%{http_code}' "http://127.0.0.1:18080/catalog")"
  if [ "${ctrl_spa_code}" != "404" ]; then
    fail "Scenario 7(d) expected controller GET /catalog HTTP 404 (no embedded UI), got ${ctrl_spa_code}"
  fi
  stop_port_forward

  start_port_forward faber svc/faber-proba 18085 80 "http://127.0.0.1:18085/"
  local spa_body_file spa_meta spa_code spa_ctype
  spa_body_file="$(mktemp /tmp/faber-e2e-s7-spa.XXXXXX)"
  spa_meta="$(curl -sS -o "${spa_body_file}" -w '%{http_code} %{content_type}' "http://127.0.0.1:18085/catalog")"
  spa_code="${spa_meta%% *}"
  spa_ctype="${spa_meta#* }"
  if [ "${spa_code}" != "200" ]; then
    rm -f "${spa_body_file}"
    fail "Scenario 7(d) expected Proba GET /catalog HTTP 200, got ${spa_code}"
  fi
  if ! printf '%s' "${spa_ctype}" | grep -iq 'text/html'; then
    rm -f "${spa_body_file}"
    fail "Scenario 7(d) expected Proba GET /catalog Content-Type text/html, got ${spa_ctype}"
  fi
  if ! grep -iq '<html' "${spa_body_file}"; then
    rm -f "${spa_body_file}"
    fail "Scenario 7(d) Proba GET /catalog response body missing HTML document markup"
  fi
  rm -f "${spa_body_file}"
  stop_port_forward
  log "Scenario 7(d) PASSED: controller returned 404 and standalone Proba returned HTTP 200 text/html"

  # --- 7(e) /metrics exposes faber_catalog_packs_loaded across Catalog v2 categories ---
  log "Scenario 7(e): Verifying /metrics on port 9090 exposes faber_catalog_packs_loaded"
  start_port_forward faber svc/faber 19090 9090 "http://127.0.0.1:19090/metrics"
  local metrics_body
  metrics_body="$(curl -fsS "http://127.0.0.1:19090/metrics")"
  stop_port_forward

  local cat_name
  for cat_name in playbooks connectors signatures validators; do
    if ! grep -Eq "^faber_catalog_packs_loaded\{category=\"${cat_name}\"\} [1-9]" <<< "${metrics_body}"; then
      log "Matching faber_catalog lines from /metrics:"
      printf '%s\n' "${metrics_body}" | grep -E '^faber_catalog_' || true
      fail "Scenario 7(e) /metrics missing positive faber_catalog_packs_loaded gauge for category=${cat_name}"
    fi
  done
  log "Scenario 7(e) PASSED: /metrics exposed faber_catalog_packs_loaded across all 4 Catalog v2 categories"

  kubectl -n "${test_ns}" delete automation e2e-v200-cert-watch --ignore-not-found >/dev/null
  kubectl -n "${test_ns}" delete playbook e2e-v200-cert-watch --ignore-not-found >/dev/null
  kubectl -n "${test_ns}" delete connector e2e-v200-prometheus --ignore-not-found >/dev/null

  log "Scenario 7 PASSED"
}

main() {
  require_cmd kubectl
  require_cmd helm
  require_cmd curl
  require_cmd jq
  require_cmd base64

  deploy_mockllm
  run_scenario_1
  run_scenario_2
  run_scenario_3
  run_scenario_4
  run_scenario_5
  run_scenario_6
  run_scenario_7

  log "All 7 v2.0 kind release E2E scenarios PASSED"
}

main "$@"
