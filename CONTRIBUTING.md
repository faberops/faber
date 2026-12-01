# Contributing to faber

Thank you for contributing to `faber`. This guide covers local setup, code quality checks, CRD generation, embedded Web GUI builds, and Helm chart validation.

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
# Build the embedded Web GUI (also runs TypeScript typecheck)
make ui-build

# Regenerate deepcopy and CRD manifests and mirror into deploy/ and charts/
make generate manifests sync-crds

# Verify CRD parity across config/, deploy/ and charts/
make check-crds

# Lint and smoke-test the Helm chart (SQLite and PostgreSQL HA presets)
make helm-check

# Build static binaries, vet, run race tests and lint
CGO_ENABLED=0 go build ./...
go vet ./...
go test -race -count=1 ./...
golangci-lint run ./...
```

## Architecture Conventions

- **Engine boundary (Rule of Three)**: `internal/engine/...` must never import `github.com/faberops/faber/internal/operator/...` or `github.com/faberops/faber/api/v1alpha1`. This invariant is enforced automatically by `internal/engine/boundary_test.go`.
- **CRD parity**: Whenever `api/v1alpha1` types change, run `make generate manifests sync-crds` so `config/crd/bases/`, `deploy/home-ops/faber/crds/`, and `charts/faber/crds/` remain byte-for-byte identical.
- **Embedded Web GUI**: Changes under `internal/ui/web/` must be compiled into committed `internal/ui/dist/` with `pnpm --dir internal/ui/web run build`. CI checks `git diff --exit-code -- internal/ui/dist/`.
- **PostgreSQL store contract tests**: Set `FABER_TEST_POSTGRES_DSN` against a disposable PostgreSQL instance to run the shared `storetest` suite against PostgreSQL as well as SQLite.
- **GitHub Actions**: Pin every action to a full 40-character commit SHA with a version comment, keep top-level `permissions: {}`, and validate changes with `actionlint` and `zizmor .github/workflows/`.

## Contributor License Agreement

`faber` is dual-licensed under GNU AGPL v3.0 (`AGPL-3.0-or-later`) and a FaberOps Commercial License, with the `pkg/engine` Go SDK licensed under Apache-2.0 (see [COMMERCIAL-LICENSE.md](COMMERCIAL-LICENSE.md)). External contributions require signing a Contributor License Agreement (CLA) before merge so FaberOps can maintain dual licensing across open-source and commercial distributions.
