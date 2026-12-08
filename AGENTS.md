# faber

Faber is a Kubernetes operator with a CLI (`faberctl`), a standalone mode and the Proba web console. Go code lives in `api/`, `cmd/` and `internal/`, the console in `ui/`, the Helm chart in `charts/faber/`, the docs in `docs/`. `CONTRIBUTING.md` has the full setup and the pinned tool versions.

## Commands

| You changed | Run |
|---|---|
| Go code | `CGO_ENABLED=0 go build ./...`, `go vet ./...`, then `go test -race -count=1` on the packages you touched as a quick check and `make test-race` for the full suite |
| `api/v1beta1` types | `make generate manifests sync-crds`, then `make check-crds` |
| The engine or eval fixtures | `make eval` |
| Docs, CLI flags, Helm values or version pins | `make gen-docs`, then `make check-docs` |
| The chart or the dashboards | `make helm-check` |
| Dockerfiles, `.dockerignore` or image inputs | `make check-dockerfile` (needs Docker Buildx and `jq`) |
| Sandbox images or their scripts | `make check-sandbox-schemas` |
| `ui/` | in `ui/`: `pnpm install --frozen-lockfile`, `pnpm run build`, `node --test scripts/unit-test.mjs` |
| `.github/workflows/` | `actionlint` and `zizmor .github/workflows/` |

`make lint` runs golangci-lint and needs more than 4 GB of memory. CI runs it on every pull request, along with `govulncheck` and Trivy scans. On a small machine, run `go vet` and the tests above and let CI lint.

Prose in `docs/`, `README.md` and `CONTRIBUTING.md` must pass the shared copy lint (`faberops/actions`, `copylint`) in CI.

## Conventions

- `internal/engine/...` never imports `internal/operator/...` or `api/v1beta1`. `internal/operator/trust/...` never imports `internal/operator/memory` or `internal/store`. Boundary tests enforce both.
- The controller binary and the root `Dockerfile` stay free of Node. The console ships as its own image from `ui/Dockerfile`.
- Pin every GitHub Action to a full commit SHA with a version comment and keep top-level `permissions: {}`.
- A behaviour change comes with a test that fails without it.
- Commits follow Conventional Commits, for example `fix(cli): handle an empty catalog`.

## Done means

The change does what its issue asks, the commands for what you touched pass, CI is green, and the docs that describe the changed behaviour are updated in the same pull request. External contributions need a signed CLA before merge.
