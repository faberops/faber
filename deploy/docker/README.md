# Faber Standalone Docker Deployment

Run Faber and the Proba web console in Docker Compose with zero Kubernetes cluster required. All resources are configured through `faber.yaml` and optional `faber.d/*.yaml` drop-in files.

## 60-Second Quickstart

```bash
cp faber.yaml.example faber.yaml
(umask 077; touch .env)
mkdir -p faber.d
```

Edit `.env` and set `OPENAI_API_KEY` (or point `connectors[0].url` in `faber.yaml` to LiteLLM, OpenRouter, Ollama, or Anthropic).

Start Faber and Proba:

```bash
docker compose up -d
```

Open Proba at `http://127.0.0.1:8080`, or inspect health from the terminal:

```bash
curl -s http://127.0.0.1:8080/api/v1/health
curl -s http://127.0.0.1:8080/api/v1/automations
```

Trigger a run immediately:

```bash
curl -s -X POST http://127.0.0.1:8080/api/v1/policies/service-health-triage/runs \
  -H 'Content-Type: application/json' \
  -d '{"input":{"service":"checkout","symptom":"elevated 5xx rate"}}'
```

## Dropping In Catalog Packs

Any raw Kubernetes YAML manifest (`kind: Playbook`, `kind: Automation`, `kind: Connector`, `kind: Repository`, or `kind: TrustPolicy`) can be dropped directly into `./faber.d/*.yaml`.

Reload configuration without restarting the container:

```bash
docker compose kill -s HUP faber
```

## Validating Configuration

Validate `faber.yaml`, `faber.d/*.yaml`, and environment secrets before restarting:

```bash
docker compose run --rm faber --validate --config /etc/faber/faber.yaml
```

## Notes on Permissions

The `faber` container runs as non-root `65532:65532` with a read-only root filesystem. If Docker creates the `faber-data` volume owned by `root`, initialize ownership once:

```bash
docker run --rm -v docker_faber-data:/data alpine:3.21 chown -R 65532:65532 /data
```

See the full guide in [Docker Standalone Guide](../../docs/getting-started/docker-standalone.md).
