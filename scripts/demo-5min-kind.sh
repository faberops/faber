#!/usr/bin/env bash
# Standalone 5-minute Faber + Proba Shadow Mode demo on a local kind cluster.
# Uses the published OCI Helm chart from GHCR (no repository clone or local build required).
set -euo pipefail

KIND_CLUSTER="${KIND_CLUSTER:-faber-demo}"
NAMESPACE="${NAMESPACE:-faber}"
DEMO_APP_NS="${DEMO_APP_NS:-demo-app}"
CHART_VERSION="${CHART_VERSION:-2.3.7}"
KEEP_CLUSTER="${KEEP_CLUSTER:-true}"
API_LOCAL_PORT="${API_LOCAL_PORT:-18080}"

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

for cmd in docker kind kubectl helm curl; do
  require_cmd "${cmd}"
done

echo "==> Step 1/5: Ensuring kind cluster '${KIND_CLUSTER}' is running"
if ! kind get clusters | grep -qx "${KIND_CLUSTER}"; then
  kind create cluster --name "${KIND_CLUSTER}" --wait 90s
fi
kubectl config use-context "kind-${KIND_CLUSTER}" >/dev/null

echo "==> Step 2/5: Installing Faber and Proba v${CHART_VERSION} from GHCR (namespace: ${NAMESPACE})"
helm upgrade --install faber oci://ghcr.io/faberops/charts/faber \
  --version "${CHART_VERSION}" \
  --namespace "${NAMESPACE}" \
  --create-namespace \
  --set proba.enabled=true \
  --set "networkPolicy.llmNamespaces={ai,${NAMESPACE}}" \
  --wait \
  --timeout 180s

echo "==> Step 3/5: Configuring LLM Connector"
if [[ -z "${OPENAI_API_KEY:-}" ]]; then
  echo "    OPENAI_API_KEY is unset, deploying inline offline mock LLM inside ${NAMESPACE}"
  kubectl -n "${NAMESPACE}" apply -f - <<'EOF'
apiVersion: v1
kind: ConfigMap
metadata:
  name: mock-llm-script
data:
  server.py: |
    import json
    from http.server import BaseHTTPRequestHandler, HTTPServer

    RESULT = {
        "action": "notify",
        "severity": "warning",
        "summary": "demo-app/checkout-api is stuck in ImagePullBackOff because ghcr.io/faberops/nonexistent-demo-image:v999.0.0 does not exist.",
        "rootCause": "Container image tag v999.0.0 cannot be pulled from ghcr.io.",
        "recommendedFix": "Pin checkout-api to a valid published digest.",
        "evidence": ["pod/checkout-api status ImagePullBackOff"]
    }

    class Handler(BaseHTTPRequestHandler):
        def do_POST(self):
            length = int(self.headers.get("Content-Length", "0"))
            if length:
                self.rfile.read(length)
            body = json.dumps({
                "id": "chatcmpl-demo",
                "object": "chat.completion",
                "model": "demo-model",
                "choices": [{
                    "index": 0,
                    "finish_reason": "tool_calls",
                    "message": {
                        "role": "assistant",
                        "content": "",
                        "tool_calls": [{
                            "id": "call_submit_1",
                            "type": "function",
                            "function": {
                                "name": "submit_result",
                                "arguments": json.dumps(RESULT)
                            }
                        }]
                    }
                }],
                "usage": {"prompt_tokens": 120, "completion_tokens": 64, "total_tokens": 184}
            }).encode()
            self.send_response(200)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            self.wfile.write(body)
        def log_message(self, format, *args):
            return

    HTTPServer(("0.0.0.0", 8080), Handler).serve_forever()
---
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
          image: python:3.12-alpine
          command: ["python3", "/app/server.py"]
          ports:
            - containerPort: 8080
          volumeMounts:
            - name: script
              mountPath: /app
      volumes:
        - name: script
          configMap:
            name: mock-llm-script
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
  LLM_MODEL="demo-model"
else
  LLM_URL="https://api.openai.com/v1"
  LLM_KEY="${OPENAI_API_KEY}"
  LLM_MODEL="${OPENAI_MODEL:-gpt-5-mini}"
fi

kubectl -n "${NAMESPACE}" create secret generic faber-demo-llm \
  --from-literal=apiKey="${LLM_KEY}" \
  --dry-run=client -o yaml | kubectl apply -f -

echo "==> Step 4/5: Applying Shadow Mode Connector, Playbook, Automation, and synthetic broken Pod"
kubectl create namespace "${DEMO_APP_NS}" --dry-run=client -o yaml | kubectl apply -f -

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
    model: ${LLM_MODEL}
---
apiVersion: faberops.dev/v1beta1
kind: Playbook
metadata:
  name: broken-pod-triage
  namespace: ${NAMESPACE}
spec:
  version: "2.0.0"
  description: Read-only triage for broken Pods in Shadow Mode.
  triggers:
    - name: broken-pod
      kubernetes:
        apiVersion: v1
        kind: Pod
        namespaces:
          - ${DEMO_APP_NS}
        match: 'has(object.status.containerStatuses) && object.status.containerStatuses.exists(c, has(c.state.waiting) && (c.state.waiting.reason == "ImagePullBackOff" || c.state.waiting.reason == "ErrImagePull"))'
  prompt: |
    Inspect the unhealthy pod and its events in namespace ${DEMO_APP_NS} using read-only Kubernetes tools.
    Identify the root cause and return action "notify" with a concise brief.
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
---
apiVersion: faberops.dev/v1beta1
kind: Automation
metadata:
  name: broken-pod-triage
  namespace: ${NAMESPACE}
spec:
  playbookRef:
    name: broken-pod-triage
  trust: Observe
EOF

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

echo "==> Step 5/5: Triggering Shadow Mode run and printing Shadow Scorecard"
kubectl -n "${NAMESPACE}" port-forward svc/faber "${API_LOCAL_PORT}:8080" >/dev/null 2>&1 &
PF_PID=$!

for _ in $(seq 1 30); do
  if curl -sf "http://127.0.0.1:${API_LOCAL_PORT}/api/v1/health" >/dev/null 2>&1; then
    break
  fi
  sleep 1
done

curl -sf -X POST "http://127.0.0.1:${API_LOCAL_PORT}/api/v1/policies/broken-pod-triage/runs" \
  -H "Content-Type: application/json" \
  -d "{\"namespace\":\"${NAMESPACE}\"}" >/dev/null || true

sleep 5
echo ""
echo "--- Shadow Scorecard (7d Markdown) ---"
curl -sf "http://127.0.0.1:${API_LOCAL_PORT}/api/v1/scorecard?days=7&format=markdown" || true

echo ""
echo "Demo complete. Open the Proba web console with:"
echo "  kubectl -n ${NAMESPACE} port-forward svc/faber-proba 8081:80"
echo "  # then open http://127.0.0.1:8081"
echo ""
echo "When finished, remove the demo cluster with:"
echo "  kind delete cluster --name ${KIND_CLUSTER}"
