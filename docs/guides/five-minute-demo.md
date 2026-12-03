# 5-Minute Local Demo (`kind`)

This guide walks through a repeatable local demo using `kind` with **no repository clone, no Go toolchain, and no local image builds**. In under five minutes you will create a local cluster, install the signed Faber and Proba OCI Helm chart in Shadow Mode (`Observe` trust), trigger a synthetic broken pod incident, inspect the evidence brief and Shadow Scorecard, and open Proba in your browser.

No production cluster, GitHub token, or paid LLM key is required. You can point Faber at any OpenAI-compatible API key, or deploy the 25-line offline mock LLM below so the entire flow runs deterministically with zero external calls.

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
  --version 2.3.6 \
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

Run a minimal Python stdlib mock responder in namespace `faber` so you can test the full controller, evidence pipeline, and Proba console with zero API spend:

```bash
kubectl -n faber create secret generic faber-demo-llm \
  --from-literal=apiKey="demo-offline-key" \
  --dry-run=client -o yaml | kubectl apply -f -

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
  secretRef:
    name: faber-demo-llm
    key: apiKey
  config:
    protocol: openai
    model: demo-model
EOF

kubectl -n faber rollout status deployment/mock-llm --timeout=90s
```

## Step 4: Apply a Read-Only `Playbook`, `Automation`, and Broken Pod

Apply a Shadow Mode `Playbook` and `Automation` (`trust: Observe`), then deploy a broken pod in `demo-app`:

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

You can also trigger an immediate run or pull the 7-day Markdown Shadow Scorecard directly from the API (in a second terminal):

```bash
curl -sS -X POST http://127.0.0.1:8081/api/v1/policies/broken-pod-triage/runs \
  -H "Content-Type: application/json" \
  -d '{"namespace":"faber"}'

curl -sS "http://127.0.0.1:8081/api/v1/scorecard?days=7&format=markdown"
```

Inside Proba (`http://127.0.0.1:8081`), browse:

- **Runs**: Inspect the completed Shadow Mode run, its `Observe` trust decision, and its evidence summary.
- **Scorecard**: View verified precision, median time to brief, `$0` pre-check skip rate, model spend, and estimated savings vs the `$4.00/run` SaaS benchmark. Click **Export Markdown** to download the 7-day executive report.
- **Catalog**: Browse Catalog packs across `Playbooks`, `Connectors`, `Signatures`, and `Validators`.

## Clean Up

Delete the local `kind` cluster when finished:

```bash
kind delete cluster --name faber-demo
```
