#!/usr/bin/env bash
# End-to-end release verification suite for Faber running against a kind cluster.
# Executes three sequential scenarios with zero external LLM spend:
#   1. Zero-Git Tier 0 quickstart, namespace default ModelProfile, and RBAC pre-flight
#   2. Multi-tenant isolation with rbac.namespaced=true and --watch-namespace
#   3. One-command Tier 1 agent-sandbox subchart and real Forgejo pull request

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
  kubectl get maintenancepolicies,modelprofiles,gitopsrepositories,remediationruns -A -o yaml || true
  kubectl get sandboxtemplates,sandboxwarmpools,sandboxclaims,sandboxes -A -o yaml 2>/dev/null || true

  local ns
  for ns in faber team-b faber-e2e-infra agent-sandbox-system forgejo; do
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
    raw="$(kubectl -n "${ns}" get remediationrun "${run_name}" -o json 2>/dev/null || true)"
    phase="$(printf '%s' "${raw}" | jq -r '.status.phase // ""' 2>/dev/null || true)"
    case "${phase}" in
      Succeeded)
        log "RemediationRun ${ns}/${run_name} reached phase Succeeded"
        return 0
        ;;
      Failed|Cancelled|Skipped)
        log "RemediationRun ${ns}/${run_name} ended in unexpected phase ${phase}:"
        printf '%s\n' "${raw}" | jq '.status' 2>/dev/null || printf '%s\n' "${raw}"
        fail "RemediationRun ${ns}/${run_name} entered terminal phase ${phase}"
        ;;
    esac
    now_ts="$(date +%s)"
    if [ $((now_ts - start_ts)) -ge "${timeout_sec}" ]; then
      log "Last RemediationRun status for ${ns}/${run_name} (phase=${phase}):"
      printf '%s\n' "${raw}" | jq '.status' 2>/dev/null || printf '%s\n' "${raw}"
      fail "Timed out after ${timeout_sec}s waiting for RemediationRun ${ns}/${run_name} to succeed"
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
apiVersion: faberops.dev/v1alpha1
kind: ModelProfile
metadata:
  name: ${profile_name}
  namespace: ${ns}
spec:
  default: true
  endpoint:
    baseUrl: http://mockllm.faber-e2e-infra.svc.cluster.local:8080
    protocol: openai
    apiKeySecretRef:
      name: mockllm-api-key
      key: api-key
  primary: mock-primary
  verifier: mock-verifier
EOF

  wait_for_json_condition \
    "ModelProfile ${ns}/${profile_name} ready" \
    60 "${ns}" "modelprofile/${profile_name}" \
    '.status.ready == true'
}

run_scenario_1() {
  log "=== Scenario 1: Zero-Git Tier 0 Quickstart, Default ModelProfile, and RBAC Pre-Flight ==="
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
apiVersion: faberops.dev/v1alpha1
kind: MaintenancePolicy
metadata:
  name: e2e-cert-watch
  namespace: faber
spec:
  preset: cert-and-secret-watch
EOF

  wait_for_json_condition \
    "MaintenancePolicy faber/e2e-cert-watch reports Ready=False with Reason=MissingRBAC" \
    60 faber "maintenancepolicy/e2e-cert-watch" \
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

  # Trigger immediate policy re-reconciliation so SelfSubjectAccessReview runs against the updated ClusterRole.
  kubectl -n faber annotate maintenancepolicy e2e-cert-watch faberops.dev/rbac-recheck=granted --overwrite >/dev/null

  wait_for_json_condition \
    "MaintenancePolicy faber/e2e-cert-watch transitions to Ready=True with activePreset and default ModelProfile" \
    60 faber "maintenancepolicy/e2e-cert-watch" \
    '.status.ready == true and .status.activePreset == "cert-and-secret-watch" and .status.modelProfile == "default-mockllm"'

  start_port_forward faber svc/faber 18080 8080 "http://127.0.0.1:18080/api/v1/whoami"

  local trigger_resp run_name
  trigger_resp="$(curl -fsS -X POST "http://127.0.0.1:18080/api/v1/policies/e2e-cert-watch/runs" \
    -H "Content-Type: application/json" \
    -d '{"namespace":"faber"}')"
  stop_port_forward

  run_name="$(printf '%s' "${trigger_resp}" | jq -r '.name // ""')"
  if [ -z "${run_name}" ]; then
    fail "Scenario 1 trigger did not return a RemediationRun name: ${trigger_resp}"
  fi
  log "Triggered Scenario 1 RemediationRun faber/${run_name}"

  wait_for_run_succeeded faber "${run_name}" 120

  # Clean up the cluster-wide faber release before Scenario 2 so only faber-team-b reconciles team-b,
  # and so Scenario 3 exercises a clean one-command install with agentSandbox.enabled=true.
  kubectl -n faber delete maintenancepolicy e2e-cert-watch --ignore-not-found >/dev/null
  kubectl -n faber delete remediationrun "${run_name}" --ignore-not-found >/dev/null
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
apiVersion: faberops.dev/v1alpha1
kind: MaintenancePolicy
metadata:
  name: team-b-pod-watch
  namespace: team-b
spec:
  systemPrompt: Inspect crashing pods in the team-b namespace.
  triggers:
    - name: watch-pods
      kubernetes:
        apiVersion: v1
        kind: Pod
        namespaces:
          - default
  tools:
    kubernetes:
      - apiGroups:
          - ""
        resources:
          - pods
        verbs:
          - get
          - list
EOF

  wait_for_json_condition \
    "MaintenancePolicy team-b/team-b-pod-watch fails closed with Reason=NamespaceNotWatched" \
    60 team-b "maintenancepolicy/team-b-pod-watch" \
    '(.status.ready // false) == false and ([.status.conditions[]? | select(.type == "Ready" and .status == "False" and .reason == "NamespaceNotWatched")] | length > 0)'

  log "Patching trigger namespace on team-b/team-b-pod-watch from default to team-b"
  kubectl -n team-b patch maintenancepolicy team-b-pod-watch \
    --type=json \
    -p='[{"op":"replace","path":"/spec/triggers/0/kubernetes/namespaces","value":["team-b"]}]' >/dev/null

  wait_for_json_condition \
    "MaintenancePolicy team-b/team-b-pod-watch transitions to Ready=True" \
    60 team-b "maintenancepolicy/team-b-pod-watch" \
    '.status.ready == true and .status.modelProfile == "team-b-default"'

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
apiVersion: faberops.dev/v1alpha1
kind: GitOpsRepository
metadata:
  name: e2e-forgejo-repo
  namespace: faber
spec:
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
  validation:
    sandboxTemplateRef:
      name: faber-validator
    commands:
      - kubeconform -strict kubernetes/apps/demo/deployment.yaml
EOF

  wait_for_json_condition \
    "GitOpsRepository faber/e2e-forgejo-repo ready" \
    60 faber "gitopsrepository/e2e-forgejo-repo" \
    '.status.ready == true'

  cat <<'EOF' | kubectl apply -f -
apiVersion: faberops.dev/v1alpha1
kind: MaintenancePolicy
metadata:
  name: e2e-manifest-fix
  namespace: faber
spec:
  repositoryRef:
    name: e2e-forgejo-repo
  systemPrompt: |
    E2E_SCENARIO_3_MANIFEST_FIX
    Reconcile kubernetes/apps/demo/deployment.yaml so spec.replicas is 2.
    Read the file in the sandbox, update spec.replicas to 2, validate with offline kubeconform, and open a PR.
  tools:
    sandbox:
      enabled: true
      validationCommands:
        - kubeconform -strict kubernetes/apps/demo/deployment.yaml
  diffPolicy:
    allowPaths:
      - kubernetes/apps/**
    requireValidation: true
EOF

  wait_for_json_condition \
    "MaintenancePolicy faber/e2e-manifest-fix ready with default ModelProfile and verifier" \
    60 faber "maintenancepolicy/e2e-manifest-fix" \
    '.status.ready == true and .status.modelProfile == "default-mockllm" and .status.effectiveVerifier == "mock-verifier"'

  start_port_forward faber svc/faber 18080 8080 "http://127.0.0.1:18080/api/v1/whoami"
  local trigger_resp run_name
  trigger_resp="$(curl -fsS -X POST "http://127.0.0.1:18080/api/v1/policies/e2e-manifest-fix/runs" \
    -H "Content-Type: application/json" \
    -d '{"namespace":"faber","input":{"targetPath":"kubernetes/apps/demo/deployment.yaml"}}')"
  stop_port_forward

  run_name="$(printf '%s' "${trigger_resp}" | jq -r '.name // ""')"
  if [ -z "${run_name}" ]; then
    fail "Scenario 3 trigger did not return a RemediationRun name: ${trigger_resp}"
  fi
  log "Triggered Scenario 3 RemediationRun faber/${run_name}"

  wait_for_run_succeeded faber "${run_name}" 240

  local run_json pr_number pr_url pr_branch
  run_json="$(kubectl -n faber get remediationrun "${run_name}" -o json)"
  pr_number="$(printf '%s' "${run_json}" | jq -r '.status.pr.number // 0')"
  pr_url="$(printf '%s' "${run_json}" | jq -r '.status.pr.url // ""')"
  pr_branch="$(printf '%s' "${run_json}" | jq -r '.status.pr.branch // ""')"

  if [ "${pr_number}" -le 0 ] || [ -z "${pr_url}" ]; then
    printf '%s\n' "${run_json}" | jq '.status'
    fail "Expected RemediationRun ${run_name} to record an opened PR, got number=${pr_number} url=${pr_url}"
  fi
  log "RemediationRun opened Forgejo PR #${pr_number} (${pr_url}) on branch ${pr_branch}"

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

  log "All 3 v1.3.1 kind release E2E scenarios PASSED"
}

main "$@"
