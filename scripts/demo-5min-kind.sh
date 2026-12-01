#!/usr/bin/env bash
# Repeatable 5-minute Faber + Proba Shadow Mode demo on a local kind cluster.
# Installs Faber and Proba in Observe trust, creates a synthetic broken Deployment
# incident, runs an investigation, prints the evidence brief and Shadow Scorecard v2,
# and shows how to open Proba with faberctl proba.
set -euo pipefail

SCRIPT_DIR="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd -- "${SCRIPT_DIR}/.." && pwd)"

KIND_CLUSTER="${KIND_CLUSTER:-faber-demo}"
NAMESPACE="${NAMESPACE:-faber}"
DEMO_APP_NS="${DEMO_APP_NS:-demo-app}"
SKIP_IMAGE_BUILD="${SKIP_IMAGE_BUILD:-false}"
KEEP_CLUSTER="${KEEP_CLUSTER:-true}"
API_LOCAL_PORT="${API_LOCAL_PORT:-18080}"

CONTROLLER_IMAGE="ghcr.io/faberops/faber-controller:demo"
PROBA_IMAGE="ghcr.io/faberops/proba:demo"
MOCKLLM_IMAGE="faber-mockllm:demo"

PF_PID=""
cleanup() {
  if [[ -n "${PF_PID}" ]] && kill -0 "${PF_PID}" 2>/dev/null; then
    kill "${PF_PID}" 2>/dev/null || true
    wait "${PF_PID}" 2>/dev/null || true
  fi
  if [[ "${KEEP_CLUSTER}" != "true" ]]; then
    kind delete cluster --name "${KIND_CLUSTER}" >/dev/null 2>&1 || true
  fi
}
trap cleanup EXIT

require_cmd() {
  if ! command -v "$1" >/dev/null 2>&1; then
    echo "ERROR: required command '$1' not found on PATH" >&2
    exit 1
  fi
}

for cmd in docker kind kubectl helm; do
  require_cmd "${cmd}"
done

FABERCTL_CMD=()
if command -v faberctl >/dev/null 2>&1; then
  FABERCTL_CMD=(faberctl)
else
  require_cmd go
  FABERCTL_CMD=(go run "${REPO_ROOT}/cmd/faberctl")
fi

run_faberctl() {
  "${FABERCTL_CMD[@]}" "$@"
}

echo "==> Step 1/6: Ensuring kind cluster '${KIND_CLUSTER}' is running"
if ! kind get clusters | grep -qx "${KIND_CLUSTER}"; then
  kind create cluster --name "${KIND_CLUSTER}" --wait 90s
fi
kubectl config use-context "kind-${KIND_CLUSTER}" >/dev/null

echo "==> Step 2/6: Building and loading Faber and Proba container images"
if [[ "${SKIP_IMAGE_BUILD}" != "true" ]]; then
  docker build -t "${CONTROLLER_IMAGE}" -f "${REPO_ROOT}/Dockerfile" "${REPO_ROOT}"
  docker build -t "${PROBA_IMAGE}" -f "${REPO_ROOT}/ui/Dockerfile" "${REPO_ROOT}/ui"
  kind load docker-image "${CONTROLLER_IMAGE}" --name "${KIND_CLUSTER}"
  kind load docker-image "${PROBA_IMAGE}" --name "${KIND_CLUSTER}"
  if [[ -z "${OPENAI_API_KEY:-}" ]]; then
    docker build -t "${MOCKLLM_IMAGE}" -f "${REPO_ROOT}/test/e2e/kind/mockllm/Dockerfile" "${REPO_ROOT}"
    kind load docker-image "${MOCKLLM_IMAGE}" --name "${KIND_CLUSTER}"
  fi
fi

echo "==> Step 3/6: Installing Faber and Proba in Shadow Mode (namespace: ${NAMESPACE})"
kubectl create namespace "${NAMESPACE}" --dry-run=client -o yaml | kubectl apply -f -

if [[ -z "${OPENAI_API_KEY:-}" ]]; then
  echo "    OPENAI_API_KEY is unset, deploying offline mock LLM inside ${NAMESPACE}"
  kubectl -n "${NAMESPACE}" apply -f - <<EOF
apiVersion: apps/v1
kind: Deployment
metadata:
  name: mock-llm
spec:
  replicas: 1
  selector:
    matchLabels:
      app: mock-llm
  template:
    metadata:
      labels:
        app: mock-llm
    spec:
      containers:
        - name: mock-llm
          image: ${MOCKLLM_IMAGE}
          imagePullPolicy: IfNotPresent
          ports:
            - containerPort: 8080
---
apiVersion: v1
kind: Service
metadata:
  name: mock-llm
spec:
  selector:
    app: mock-llm
  ports:
    - port: 8080
      targetPort: 8080
EOF
  kubectl -n "${NAMESPACE}" rollout status deployment/mock-llm --timeout=90s
  LLM_URL="http://mock-llm.${NAMESPACE}.svc.cluster.local:8080/v1"
  LLM_KEY="demo-offline-key"
else
  LLM_URL="https://api.openai.com/v1"
  LLM_KEY="${OPENAI_API_KEY}"
fi

kubectl -n "${NAMESPACE}" create secret generic faber-demo-llm \
  --from-literal=apiKey="${LLM_KEY}" \
  --dry-run=client -o yaml | kubectl apply -f -

helm upgrade --install faber "${REPO_ROOT}/charts/faber" \
  --namespace "${NAMESPACE}" \
  --create-namespace \
  --set image.repository="ghcr.io/faberops/faber-controller" \
  --set image.tag="demo" \
  --set image.pullPolicy="IfNotPresent" \
  --set proba.enabled="true" \
  --set proba.image.repository="ghcr.io/faberops/proba" \
  --set proba.image.tag="demo" \
  --set proba.image.pullPolicy="IfNotPresent" \
  --set agentSandbox.enabled="false" \
  --set sandbox.enabled="false" \
  --wait \
  --timeout 180s

kubectl -n "${NAMESPACE}" port-forward svc/faber "${API_LOCAL_PORT}:8080" >/dev/null 2>&1 &
PF_PID=$!

for _ in $(seq 1 30); do
  if curl -sf "http://127.0.0.1:${API_LOCAL_PORT}/api/v1/health" >/dev/null 2>&1; then
    break
  fi
  sleep 1
done

echo "==> Waiting for Faber control plane readiness via faberctl status --wait"
run_faberctl status --server "http://127.0.0.1:${API_LOCAL_PORT}" --namespace "${NAMESPACE}" --wait --wait-timeout 90s

echo "==> Step 4/6: Applying Shadow Mode Connector, Playbook, and Automation"
kubectl -n "${NAMESPACE}" apply -f - <<EOF
apiVersion: faberops.dev/v1beta1
kind: Connector
metadata:
  name: default-llm
  namespace: ${NAMESPACE}
spec:
  type: llm
  default: true
  url: ${LLM_URL}
  capabilities:
    - read
  secretRef:
    name: faber-demo-llm
    key: apiKey
  config:
    protocol: openai
    model: demo-model
---
apiVersion: faberops.dev/v1beta1
kind: Playbook
metadata:
  name: broken-deployment-triage
  namespace: ${NAMESPACE}
spec:
  version: "2.0.0"
  description: Read-only triage for degraded Deployments in Shadow Mode.
  triggers:
    - name: degraded-deployment
      kubernetes:
        apiVersion: apps/v1
        kind: Deployment
        namespaces:
          - ${DEMO_APP_NS}
        match: 'has(object.status.unavailableReplicas) && object.status.unavailableReplicas > 0'
  prompt: |
    Inspect the degraded Deployment and its pods in namespace ${DEMO_APP_NS} using read-only Kubernetes tools.
    Identify the root cause (such as ImagePullBackOff or CrashLoopBackOff) and return action "notify" with a concise brief.
  actions:
    - name: notify-triage
      kind: notify
      ceiling: Observe
  routes:
    - name: notify-triage
      when: 'output.action == "notify"'
      action: notify-triage
  requires:
    connectors:
      - llm
    k8sReadScopes:
      - apiGroups: [""]
        resources: ["pods", "events"]
        verbs: ["get", "list"]
      - apiGroups: ["apps"]
        resources: ["deployments"]
        verbs: ["get", "list"]
---
apiVersion: faberops.dev/v1beta1
kind: Automation
metadata:
  name: broken-deployment-triage
  namespace: ${NAMESPACE}
spec:
  playbookRef:
    name: broken-deployment-triage
  trust: Observe
EOF

echo "==> Step 5/6: Creating synthetic broken Deployment incident (${DEMO_APP_NS}/checkout-api)"
kubectl create namespace "${DEMO_APP_NS}" --dry-run=client -o yaml | kubectl apply -f -
kubectl -n "${DEMO_APP_NS}" apply -f - <<'EOF'
apiVersion: apps/v1
kind: Deployment
metadata:
  name: checkout-api
  labels:
    app: checkout-api
spec:
  replicas: 1
  selector:
    matchLabels:
      app: checkout-api
  template:
    metadata:
      labels:
        app: checkout-api
    spec:
      containers:
        - name: api
          image: ghcr.io/faberops/nonexistent-demo-image:v999.0.0
          imagePullPolicy: IfNotPresent
EOF

echo "==> Triggering Shadow Mode investigation run"
run_faberctl runs trigger broken-deployment-triage \
  --server "http://127.0.0.1:${API_LOCAL_PORT}" \
  --namespace "${NAMESPACE}" \
  --sync || true

echo "==> Step 6/6: Printing Shadow Scorecard v2 and evidence summary"
echo ""
run_faberctl runs list \
  --server "http://127.0.0.1:${API_LOCAL_PORT}" \
  --policy broken-deployment-triage \
  --limit 5 || true
echo ""
run_faberctl scorecard \
  --server "http://127.0.0.1:${API_LOCAL_PORT}" \
  --days 7 || true
echo ""
echo "--- Executive Markdown Report ---"
run_faberctl scorecard \
  --server "http://127.0.0.1:${API_LOCAL_PORT}" \
  --days 7 \
  -o markdown || true

echo ""
echo "Demo complete. Open the Proba web console with:"
echo "  faberctl proba --namespace ${NAMESPACE}"
echo ""
echo "When finished, remove the demo cluster with:"
echo "  kind delete cluster --name ${KIND_CLUSTER}"
