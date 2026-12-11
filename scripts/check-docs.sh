#!/usr/bin/env bash
# Verifies generated API/CLI reference docs, Helm values parity, chart version parity,
# relative markdown links and anchors, naming and prose hygiene, and offline CRD schema
# plus CEL validation of config/samples/.
set -euo pipefail

SCRIPT_DIR="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd -- "${SCRIPT_DIR}/.." && pwd)"
TMP_DIR="$(mktemp -d)"
trap 'rm -rf -- "${TMP_DIR}"' EXIT

cd "${REPO_ROOT}"

echo "Checking generated CRD API and faberctl CLI reference docs..."
make gen-docs \
  API_DOC_OUT="${TMP_DIR}/api.md" \
  CLI_DOC_OUT="${TMP_DIR}/cli.md" \
  DOCGEN_SYNC_VERSION=false >/dev/null

if ! diff -u "${REPO_ROOT}/docs/reference/api.md" "${TMP_DIR}/api.md"; then
  echo "FAIL: docs/reference/api.md is out of date. Run 'make gen-docs'." >&2
  exit 1
fi
if ! diff -u "${REPO_ROOT}/docs/reference/cli.md" "${TMP_DIR}/cli.md"; then
  echo "FAIL: docs/reference/cli.md is out of date. Run 'make gen-docs'." >&2
  exit 1
fi
echo "OK: docs/reference/api.md and docs/reference/cli.md match make gen-docs byte-for-byte."

echo "Checking Helm values parity, chart version parity, relative links, and prose hygiene..."
go run ./cmd/faber-docgen check --repo-root "${REPO_ROOT}"

echo "Checking getting-started examples for retired Faber APIs and commands..."
if grep -nE '\bfaberops\.dev/v1alpha1\b|\b(GitOpsRepository|ModelProfile)\b|\bfaberctl pack render\b' docs/getting-started/*.md; then
  echo "FAIL: use current Faber API kinds and faberctl catalog install in getting-started examples." >&2
  exit 1
fi

echo "Validating config/samples/ against CRD OpenAPI schemas and CEL rules..."
go test -count=1 ./api/v1beta1 -run '^TestConfigSamplesValidAgainstCRDSchemas$'

echo "Documentation gate passed."
