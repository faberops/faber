# 5-Minute Local Demo (`kind`)

This local demo shows a synthetic broken Pod incident in Shadow Mode (`Observe` trust) and where its brief and scorecard appear in Proba. For a first check without a model, start with the [Tier 0 quickstart](../getting-started/quickstart-tier0.md).

No production cluster or Git credential is needed. Use your own OpenAI-compatible endpoint or the offline mock. The mock returns a fixed brief and does not diagnose the Pod. It needs a Faber build that accepts an OpenAI-compatible Connector without a `secretRef`. On an older build the run fails with `llm: API key is required`.

## Prerequisites

- Docker (or compatible container runtime)
- `kind`
- `kubectl`
- `helm` v3

## Step 1: Create a Local `kind` Cluster

```bash
kind create cluster --name faber-demo --wait 90s
kubectl config use-context kind-faber-demo
```

## Step 2: Install Faber and Proba from GHCR

Install the Cosign-signed OCI Helm chart directly in Shadow Mode (Tier 0 read-only, no sandbox needed):

```bash
helm upgrade --install faber oci://ghcr.io/faberops/charts/faber \
  --version 2.5.0 \
  --namespace faber \
  --create-namespace \
  --set proba.enabled=true \
  --set 'networkPolicy.llmNamespaces={ai,faber}' \
  --wait \
  --timeout 180s
```

## Step 3: Connect an LLM (or Run Offline with a Mock LLM)

### Option A: Use Your Own OpenAI-Compatible API Key

```bash
kubectl -n faber create secret generic faber-demo-llm \
  --from-literal=apiKey="$OPENAI_API_KEY" \
  --dry-run=client -o yaml | kubectl apply -f -

kubectl -n faber apply -f - <<'EOF'
apiVersion: faberops.dev/v1beta1
kind: Connector
metadata:
  name: default-llm
  namespace: faber
spec:
  type: llm
  default: true
  url: https://api.openai.com/v1
  capabilities:
    - read
  secretRef:
    name: faber-demo-llm
    key: apiKey
  config:
    protocol: openai
    model: gpt-5-mini
EOF
```

### Option B: No API Key (Deterministic Offline Mock LLM)

Run a minimal Python mock responder in namespace `faber`. It accepts anonymous requests. No Secret or model account is required.

```bash
kubectl -n faber apply -f - <<'EOF'
apiVersion: v1
kind: ConfigMap
metadata:
  name: mock-llm-script
  namespace: faber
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
  namespace: faber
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
  namespace: faber
spec:
  selector:
    app: mock-llm
  ports:
    - port: 8080
      targetPort: 8080
---
apiVersion: faberops.dev/v1beta1
kind: Connector
metadata:
  name: default-llm
  namespace: faber
spec:
  type: llm
  default: true
  url: http://mock-llm.faber.svc.cluster.local:8080/v1
  capabilities:
    - read
  config:
    protocol: openai
    model: demo-model
EOF

kubectl -n faber rollout status deployment/mock-llm --timeout=90s
```

### Option C: Use an existing Ollama service

If you already run Ollama in the cluster, use its OpenAI-compatible `/v1` endpoint. No paid model or API key is needed for an anonymous Ollama service. Load a model that supports tool calls before starting the demo. Use only one namespace-default LLM Connector.

The chart allows in-cluster model connections to namespace `ai` on TCP ports 4000, 8080, and 8081 by default. For an Ollama Service named `ollama` in `ai`, add port 11434 to the existing list in the Helm values you use to install or upgrade Faber:

```yaml
networkPolicy:
  llmPorts: [4000, 8080, 8081, 11434]
```

Include the service namespace in `networkPolicy.llmNamespaces` if it is not already on your list. Helm replaces lists instead of appending to them. Keep the entries for any other model and MCP endpoints you use.

```yaml
apiVersion: faberops.dev/v1beta1
kind: Connector
metadata:
  name: default-llm
  namespace: faber
spec:
  type: llm
  default: true
  url: http://ollama.ai.svc.cluster.local:11434/v1
  capabilities:
    - read
  config:
    protocol: openai
    defaultModel: qwen3:8b
```

Replace `qwen3:8b` with the model loaded on your Ollama server. As with the mock, anonymous mode needs a Faber build that accepts a Connector without a `secretRef`.

For a LAN or Tailscale model endpoint or Git forge, the chart's public HTTPS rule excludes private, link-local, and Tailscale address ranges. The Kubernetes API port rule is separate. If the endpoint is not already reachable, use `networkPolicy.extraEgress` to allow only its address and TCP port. For example, replace the address below with the address of your private Ollama server:

```yaml
networkPolicy:
  extraEgress:
    - to:
        - ipBlock:
            cidr: 192.0.2.10/32
      ports:
        - protocol: TCP
          port: 11434
```

## Step 4: Apply a Read-Only `Playbook`, `Automation`, and Broken Pod

Apply a Shadow Mode `Playbook` and `Automation` (`trust: Observe`). Wait for the watcher to be ready before creating the broken Pod in `demo-app`.

```bash
kubectl create namespace demo-app --dry-run=client -o yaml | kubectl apply -f -

kubectl -n faber apply -f - <<'EOF'
apiVersion: faberops.dev/v1beta1
kind: Playbook
metadata:
  name: broken-pod-triage
  namespace: faber
spec:
  version: "2.0.0"
  description: Read-only triage for broken Pods in Shadow Mode.
  triggers:
    - name: broken-pod
      kubernetes:
        apiVersion: v1
        kind: Pod
        namespaces:
          - demo-app
        match: 'has(object.status.containerStatuses) && object.status.containerStatuses.exists(c, has(c.state.waiting) && (c.state.waiting.reason == "ImagePullBackOff" || c.state.waiting.reason == "ErrImagePull"))'
  prompt: |
    Inspect the unhealthy pod and its events in namespace demo-app using read-only Kubernetes tools.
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
  namespace: faber
spec:
  playbookRef:
    name: broken-pod-triage
  trust: Observe
EOF

kubectl -n faber wait --for=condition=Ready automation/broken-pod-triage --timeout=90s

kubectl -n demo-app apply -f - <<'EOF'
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
```

## Step 5: Open Proba and Inspect the Run and Shadow Scorecard

Port-forward the Proba web console and open `http://127.0.0.1:8081` in your browser:

```bash
kubectl -n faber port-forward svc/faber-proba 8081:80
```

You can also trigger an immediate run or pull the 7-day Markdown Shadow Scorecard from the API in a second terminal. If you already port-forwarded the controller API in the quickstart, use that address instead.

```bash
curl -sS -X POST http://127.0.0.1:8081/api/v1/policies/broken-pod-triage/runs \
  -H "Content-Type: application/json" \
  -d '{"namespace":"faber"}'

curl -sS "http://127.0.0.1:8081/api/v1/scorecard?days=7&format=markdown"
```

Inside Proba (`http://127.0.0.1:8081`), browse:

- **Runs**: Inspect the completed Shadow Mode run, its `Observe` trust decision, and its evidence summary.
- **Scorecard**: View verified precision, median time to brief, `$0` pre-check skip rate, model spend, and estimated savings against a `$4.00` per completed brief SaaS benchmark. Click **Export Markdown** to download the 7-day executive report.
- **Catalog**: Browse Catalog packs across `Playbooks`, `Connectors`, `Signatures`, and `Validators`.

## Clean Up

Delete the local `kind` cluster when finished:

```bash
kind delete cluster --name faber-demo
```
