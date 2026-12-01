#!/usr/bin/env bash
# Verifies Helm chart lint and template rendering invariants for charts/faber,
# including opt-in catalog configuration defaults and overrides.
set -euo pipefail

SCRIPT_DIR="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd -- "${SCRIPT_DIR}/.." && pwd)"
CHART_DIR="${REPO_ROOT}/charts/faber"
HELM="${HELM:-helm}"

assert_not_contains() {
  local needle="$1"
  local haystack="$2"
  local label="$3"
  if grep -Fq -- "${needle}" <<< "${haystack}"; then
    echo "FAIL: expected ${label} to omit '${needle}'" >&2
    exit 1
  fi
}

echo "Linting charts/faber with default values..."
"${HELM}" lint "${CHART_DIR}" --strict

echo "Linting charts/faber with catalog values enabled..."
"${HELM}" lint "${CHART_DIR}" --strict \
  --set 'catalog.sources[0]=oci://ghcr.io/faberops/catalog:v1' \
  --set 'catalog.sources[1]=oci://registry.example.internal/faber/catalog:v2' \
  --set 'catalog.refreshInterval=15m' \
  --set 'catalog.registryAuthExistingSecret=faber-catalog-auth' \
  --set 'catalog.registryAuthSecretKey=pull-token'

echo "Checking default helm template omits catalog flags and FABER_CATALOG_TOKEN..."
default_out="$("${HELM}" template faber "${CHART_DIR}" --namespace faber)"
assert_not_contains "--catalog-" "${default_out}" "default helm template"
assert_not_contains "FABER_CATALOG_TOKEN" "${default_out}" "default helm template"

default_deploy="$("${HELM}" template faber "${CHART_DIR}" --namespace faber -s templates/deployment.yaml)"
assert_not_contains "--catalog-" "${default_deploy}" "default deployment"
assert_not_contains "FABER_CATALOG_TOKEN" "${default_deploy}" "default deployment"
assert_not_contains "env:" "${default_deploy}" "default deployment"

echo "Checking catalog.sources, catalog.refreshInterval, and catalog.registryAuthExistingSecret rendering..."
catalog_deploy="$("${HELM}" template faber "${CHART_DIR}" --namespace faber \
  --set 'catalog.sources[0]=oci://ghcr.io/faberops/catalog:v1' \
  --set 'catalog.sources[1]=oci://registry.example.internal/faber/catalog:v2' \
  --set 'catalog.refreshInterval=15m' \
  --set 'catalog.registryAuthExistingSecret=faber-catalog-auth' \
  -s templates/deployment.yaml)"
grep -Fq -- '- --catalog-source=oci://ghcr.io/faberops/catalog:v1' <<< "${catalog_deploy}"
grep -Fq -- '- --catalog-source=oci://registry.example.internal/faber/catalog:v2' <<< "${catalog_deploy}"
grep -Fq -- '- --catalog-refresh-interval=15m' <<< "${catalog_deploy}"
grep -Fq 'name: FABER_CATALOG_TOKEN' <<< "${catalog_deploy}"
grep -Fq 'name: faber-catalog-auth' <<< "${catalog_deploy}"
grep -Fq 'key: token' <<< "${catalog_deploy}"

echo "Checking custom catalog.registryAuthSecretKey override..."
custom_key_deploy="$("${HELM}" template faber "${CHART_DIR}" --namespace faber \
  --set 'catalog.registryAuthExistingSecret=faber-catalog-auth' \
  --set 'catalog.registryAuthSecretKey=pull-token' \
  -s templates/deployment.yaml)"
grep -Fq 'name: FABER_CATALOG_TOKEN' <<< "${custom_key_deploy}"
grep -Fq 'name: faber-catalog-auth' <<< "${custom_key_deploy}"
grep -Fq 'key: pull-token' <<< "${custom_key_deploy}"
assert_not_contains "--catalog-source=" "${custom_key_deploy}" "custom-key deployment"
assert_not_contains "--catalog-refresh-interval=" "${custom_key_deploy}" "custom-key deployment"

echo "Checking partial catalog.sources opt-in omits refreshInterval and FABER_CATALOG_TOKEN..."
sources_only_deploy="$("${HELM}" template faber "${CHART_DIR}" --namespace faber \
  --set 'catalog.sources[0]=oci://ghcr.io/faberops/catalog:v1' \
  -s templates/deployment.yaml)"
grep -Fq -- '- --catalog-source=oci://ghcr.io/faberops/catalog:v1' <<< "${sources_only_deploy}"
assert_not_contains "--catalog-refresh-interval=" "${sources_only_deploy}" "sources-only deployment"
assert_not_contains "FABER_CATALOG_TOKEN" "${sources_only_deploy}" "sources-only deployment"

echo "Checking values.schema.json rejects invalid catalog values..."
if "${HELM}" template faber "${CHART_DIR}" --namespace faber \
  --set 'catalog.unknownField=bad' >/dev/null 2>&1; then
  echo "FAIL: unknown catalog field should fail values.schema.json validation" >&2
  exit 1
fi
if "${HELM}" template faber "${CHART_DIR}" --namespace faber \
  --set 'catalog.sources[0]=' >/dev/null 2>&1; then
  echo "FAIL: empty string in catalog.sources should fail values.schema.json validation" >&2
  exit 1
fi

echo "Helm chart catalog checks passed."
