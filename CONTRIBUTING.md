# Contributing to faber

Thank you for contributing to `faber`. This guide covers local setup, code quality checks, CRD generation, Proba web console builds, documentation checks, and Helm chart validation.

## Prerequisites

Install the pinned developer toolchain with [mise](https://mise.jdx.dev/) or install the equivalent tools directly:

- Go `1.27`
- Node.js `22` and `pnpm 11.10.0`
- `golangci-lint` (`v2.15.0`)
- `controller-gen` (`sigs.k8s.io/controller-tools/cmd/controller-gen`)
- `helm` v3
- `actionlint` and `zizmor` (when editing `.github/workflows/`)

## Common Commands

```bash
# Typecheck and build the standalone Proba web console under ui/
make ui-typecheck
make ui-build

# Regenerate deepcopy and the 7 v1beta1 CRD manifests and mirror across config/, deploy/, charts/, and internal/catalog/
make generate manifests sync-crds

# Verify CRD parity across config/, deploy/, charts/, and internal/catalog/
make check-crds

# Regenerate and verify API/CLI reference docs, Helm values parity, links, and prose hygiene
make gen-docs
make check-docs

# Lint and smoke-test the Helm chart (SQLite and PostgreSQL HA presets)
make helm-check

# Report the Actions cache size of this repository and compare it with the limit
make actions-cache-usage

# Run offline evals
make eval

# Build static binaries, vet, run race tests, and lint
CGO_ENABLED=0 go build ./...
go vet ./...
go test -race -count=1 ./...
golangci-lint run ./...
```

## Architecture Conventions

- **Engine boundary**: `internal/engine/...` must never import `github.com/faberops/faber/internal/operator/...` or `github.com/faberops/faber/api/v1beta1`. This invariant is enforced automatically by `internal/engine/boundary_test.go`.
- **Trust isolation**: `internal/operator/trust/...` must never import `internal/operator/memory` or `internal/store`. Promotion eligibility reads verified execution outcomes only, enforced by AST boundary tests.
- **CRD parity**: Whenever `api/v1beta1` types change, run `make generate manifests sync-crds` so `config/crd/bases/` and `charts/faber/crds/` remain byte-for-byte identical.
- **Standalone Proba web console**: Frontend code lives under top-level `ui/` and builds into the separate `ghcr.io/faberops/proba` container image via `ui/Dockerfile`. The controller binary and root `Dockerfile` stay completely Node-free and never embed static SPA assets. Run `pnpm --dir ui run typecheck` and `pnpm --dir ui run build` after frontend edits.
- **PostgreSQL store contract tests**: Set `FABER_TEST_POSTGRES_DSN` against a disposable PostgreSQL instance to run the shared `storetest` suite against PostgreSQL as well as SQLite.
- **GitHub Actions**: Pin every action to a full 40-character commit SHA with a version comment, keep top-level `permissions: {}`, and validate changes with `actionlint` and `zizmor .github/workflows/`.

## Contributor License Agreement

`faber` is dual-licensed under GNU AGPL v3.0 (`AGPL-3.0-or-later`) and a FaberOps Commercial License, while the official Catalog (`faberops/catalog`) is licensed under Apache-2.0 (see [COMMERCIAL-LICENSE.md](COMMERCIAL-LICENSE.md)). External contributions require signing a Contributor License Agreement (CLA) before merge so FaberOps can maintain dual licensing across open-source and commercial distributions.
