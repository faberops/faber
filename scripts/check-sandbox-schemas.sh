#!/usr/bin/env bash
# Verifies sandbox-image/Dockerfile pinned tool and Kubernetes/CRD schema versions,
# offline kubeconform wrapper consistency, and shellcheck cleanliness.
set -euo pipefail

SCRIPT_DIR="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd -- "${SCRIPT_DIR}/.." && pwd)"
DOCKERFILE="${REPO_ROOT}/sandbox-image/Dockerfile"
WRAPPER="${REPO_ROOT}/sandbox-image/kubeconform-offline.sh"
SECURITY_DOCKERFILE="${REPO_ROOT}/sandbox-image/security/Dockerfile"
SECURITY_WRAPPER="${REPO_ROOT}/sandbox-image/security/kubeconform-offline.sh"
IAC_DOCKERFILE="${REPO_ROOT}/sandbox-image/iac/Dockerfile"
GITOPS_DOCKERFILE="${REPO_ROOT}/sandbox-image/gitops/Dockerfile"
GITOPS_WRAPPER="${REPO_ROOT}/sandbox-image/gitops/kubeconform-offline.sh"
README="${REPO_ROOT}/README.md"
AGENT_SANDBOX_CHART_YAML="${REPO_ROOT}/charts/faber/charts/agent-sandbox/Chart.yaml"
CHART_VALUES="${REPO_ROOT}/charts/faber/values.yaml"
EXPECTED_AGENT_SANDBOX_CHART_VERSION="0.1.5"

ONLINE=0
for arg in "$@"; do
  case "${arg}" in
    --online)
      ONLINE=1
      ;;
    -h|--help)
      echo "Usage: $0 [--online]"
      exit 0
      ;;
    *)
      echo "Unknown argument: ${arg}" >&2
      exit 2
      ;;
  esac
done

fail() {
  echo "FAIL: $*" >&2
  exit 1
}

[ -f "${DOCKERFILE}" ] || fail "missing ${DOCKERFILE}"
[ -f "${WRAPPER}" ] || fail "missing ${WRAPPER}"
[ -x "${WRAPPER}" ] || fail "${WRAPPER} must be executable (chmod +x)"

extract_arg_from() {
  local file="$1"
  local name="$2"
  local val
  val="$(awk -F= -v key="ARG ${name}" '$1 == key { print $2; exit }' "${file}")"
  printf '%s' "${val}"
}

extract_arg() {
  extract_arg_from "${DOCKERFILE}" "$1"
}

check_semver_arg_in() {
  local file="$1"
  local label="$2"
  local name="$3"
  local pattern="$4"
  local val
  val="$(extract_arg_from "${file}" "${name}")"
  if [ -z "${val}" ]; then
    fail "missing or empty ARG ${name} in ${label}"
  fi
  if ! [[ "${val}" =~ ${pattern} ]]; then
    fail "ARG ${name}=${val} in ${label} does not match expected pattern ${pattern}"
  fi
  echo "OK: ${label} ${name}=${val}"
}

check_semver_arg() {
  check_semver_arg_in "${DOCKERFILE}" "sandbox-image/Dockerfile" "$1" "$2"
}

check_semver_arg "GO_VERSION" '^[0-9]+\.[0-9]+(\.[0-9]+)?$'
check_semver_arg "AGENT_SANDBOX_VERSION" '^v[0-9]+\.[0-9]+\.[0-9]+$'
check_semver_arg "FLATE_VERSION" '^v[0-9]+\.[0-9]+\.[0-9]+$'
check_semver_arg "HELM_VERSION" '^v[0-9]+\.[0-9]+\.[0-9]+$'
check_semver_arg "KUSTOMIZE_VERSION" '^v[0-9]+\.[0-9]+\.[0-9]+$'
check_semver_arg "KUBECONFORM_VERSION" '^v[0-9]+\.[0-9]+\.[0-9]+$'
check_semver_arg "K8S_SCHEMA_VERSION" '^v[0-9]+\.[0-9]+\.[0-9]+$'
check_semver_arg "YQ_VERSION" '^v[0-9]+\.[0-9]+\.[0-9]+$'

K8S_SCHEMA_VERSION="$(extract_arg "K8S_SCHEMA_VERSION")"
AGENT_SANDBOX_VERSION="$(extract_arg "AGENT_SANDBOX_VERSION")"

# Enforce minimum Kubernetes schema freshness floor (v1.30+).
K8S_MAJOR="${K8S_SCHEMA_VERSION#v}"
K8S_MINOR="${K8S_MAJOR#*.}"
K8S_MINOR="${K8S_MINOR%%.*}"
K8S_MAJOR="${K8S_MAJOR%%.*}"
if [ "${K8S_MAJOR}" -lt 1 ] || { [ "${K8S_MAJOR}" -eq 1 ] && [ "${K8S_MINOR}" -lt 30 ]; }; then
  fail "K8S_SCHEMA_VERSION=${K8S_SCHEMA_VERSION} is below minimum supported schema floor v1.30.0"
fi

# Verify Dockerfile header comment stays aligned with pinned agent-sandbox version.
if ! grep -Fq "agent-sandbox ${AGENT_SANDBOX_VERSION}" "${DOCKERFILE}"; then
  fail "sandbox-image/Dockerfile header comment does not match AGENT_SANDBOX_VERSION=${AGENT_SANDBOX_VERSION}"
fi

# Verify pinned upstream URLs are well-formed HTTPS endpoints.
for required_url in \
  "https://github.com/kubernetes-sigs/agent-sandbox.git" \
  "https://get.helm.sh/helm-\${HELM_VERSION}-\${TARGETOS}-\${TARGETARCH}.tar.gz" \
  "https://github.com/yannh/kubernetes-json-schema.git" \
  "https://k8s-schemas.home-operations.com/\${rel}"; do
  if ! grep -Fq "${required_url}" "${DOCKERFILE}"; then
    fail "sandbox-image/Dockerfile is missing expected upstream URL: ${required_url}"
  fi
done

if ! grep -Fq "\"\${K8S_SCHEMA_VERSION}-standalone-strict\"" "${DOCKERFILE}"; then
  fail "sandbox-image/Dockerfile must check out \${K8S_SCHEMA_VERSION}-standalone-strict schemas"
fi

# Parse pinned CRD schema relative paths from the Dockerfile loop.
mapfile -t CRD_SCHEMAS < <(
  awk '
    /for rel in/ { in_loop=1; next }
    in_loop {
      done_line = ($0 ~ /;[[:space:]]*do([[:space:]]|\\|$)/)
      sub(/;[[:space:]]*do.*$/, "")
      gsub(/\\/, "")
      gsub(/^[[:space:]]+|[[:space:]]+$/, "")
      if (length($0) > 0) print $0
      if (done_line) exit
    }
  ' "${DOCKERFILE}"
)

if [ "${#CRD_SCHEMAS[@]}" -eq 0 ]; then
  fail "no pinned CRD schemas found in sandbox-image/Dockerfile"
fi

declare -A SEEN_SCHEMAS=()
for rel in "${CRD_SCHEMAS[@]}"; do
  if ! [[ "${rel}" =~ ^[a-z0-9.-]+/[a-z0-9-]+_v[0-9]+((alpha|beta)[0-9]+)?\.json$ ]]; then
    fail "malformed CRD schema path in sandbox-image/Dockerfile: ${rel}"
  fi
  if [ -n "${SEEN_SCHEMAS[${rel}]+x}" ]; then
    fail "duplicate CRD schema path in sandbox-image/Dockerfile: ${rel}"
  fi
  SEEN_SCHEMAS["${rel}"]=1
  if [ "${ONLINE}" -eq 1 ]; then
    curl -fsSI "https://k8s-schemas.home-operations.com/${rel}" >/dev/null \
      || fail "online check failed for https://k8s-schemas.home-operations.com/${rel}"
  fi
done
echo "OK: ${#CRD_SCHEMAS[@]} pinned CRD schemas validated"

# Verify Dockerfile runtime wiring matches kubeconform-offline.sh and security invariants.
for dockerfile_line in \
  "USER 65532:65532" \
  "git config --system safe.directory /workspace" \
  "COPY --from=tools-builder /out/kubeconform /usr/local/libexec/kubeconform" \
  "COPY --from=schemas /out/schemas /usr/local/share/kubeconform-schemas" \
  "COPY --chmod=0755 kubeconform-offline.sh /usr/local/bin/kubeconform"; do
  if ! grep -Fq "${dockerfile_line}" "${DOCKERFILE}"; then
    fail "sandbox-image/Dockerfile missing required line: ${dockerfile_line}"
  fi
done

for wrapper_line in \
  "exec /usr/local/libexec/kubeconform" \
  "-schema-location '/usr/local/share/kubeconform-schemas/{{ .Group }}/{{ .ResourceKind }}_{{ .ResourceAPIVersion }}.json'" \
  "-schema-location '/usr/local/share/kubeconform-schemas/k8s/{{ .ResourceKind }}{{ .KindSuffix }}.json'" \
  "-schema-location|-schema-location=*)"; do
  if ! grep -Fq "${wrapper_line}" "${WRAPPER}"; then
    fail "sandbox-image/kubeconform-offline.sh missing required line: ${wrapper_line}"
  fi
done
echo "OK: sandbox-image/kubeconform-offline.sh matches Dockerfile schema layout"

# Verify specialized security sandbox variant Dockerfile and offline wrapper.
[ -f "${SECURITY_DOCKERFILE}" ] || fail "missing ${SECURITY_DOCKERFILE}"
[ -f "${SECURITY_WRAPPER}" ] || fail "missing ${SECURITY_WRAPPER}"
[ -x "${SECURITY_WRAPPER}" ] || fail "${SECURITY_WRAPPER} must be executable (chmod +x)"
if ! cmp -s "${WRAPPER}" "${SECURITY_WRAPPER}"; then
  fail "sandbox-image/security/kubeconform-offline.sh drifted from sandbox-image/kubeconform-offline.sh"
fi

check_semver_arg_in "${SECURITY_DOCKERFILE}" "sandbox-image/security/Dockerfile" "GO_VERSION" '^[0-9]+\.[0-9]+(\.[0-9]+)?$'
check_semver_arg_in "${SECURITY_DOCKERFILE}" "sandbox-image/security/Dockerfile" "AGENT_SANDBOX_VERSION" '^v[0-9]+\.[0-9]+\.[0-9]+$'
check_semver_arg_in "${SECURITY_DOCKERFILE}" "sandbox-image/security/Dockerfile" "TRIVY_VERSION" '^v[0-9]+\.[0-9]+\.[0-9]+$'
check_semver_arg_in "${SECURITY_DOCKERFILE}" "sandbox-image/security/Dockerfile" "KYVERNO_VERSION" '^v[0-9]+\.[0-9]+\.[0-9]+$'
check_semver_arg_in "${SECURITY_DOCKERFILE}" "sandbox-image/security/Dockerfile" "PLUTO_VERSION" '^v[0-9]+\.[0-9]+\.[0-9]+$'
check_semver_arg_in "${SECURITY_DOCKERFILE}" "sandbox-image/security/Dockerfile" "KUBECONFORM_VERSION" '^v[0-9]+\.[0-9]+\.[0-9]+$'
check_semver_arg_in "${SECURITY_DOCKERFILE}" "sandbox-image/security/Dockerfile" "K8S_SCHEMA_VERSION" '^v[0-9]+\.[0-9]+\.[0-9]+$'
check_semver_arg_in "${SECURITY_DOCKERFILE}" "sandbox-image/security/Dockerfile" "YQ_VERSION" '^v[0-9]+\.[0-9]+\.[0-9]+$'

SEC_AGENT_SANDBOX_VERSION="$(extract_arg_from "${SECURITY_DOCKERFILE}" "AGENT_SANDBOX_VERSION")"
if [ "${SEC_AGENT_SANDBOX_VERSION}" != "${AGENT_SANDBOX_VERSION}" ]; then
  fail "sandbox-image/security/Dockerfile AGENT_SANDBOX_VERSION=${SEC_AGENT_SANDBOX_VERSION} does not match base ${AGENT_SANDBOX_VERSION}"
fi
SEC_K8S_SCHEMA_VERSION="$(extract_arg_from "${SECURITY_DOCKERFILE}" "K8S_SCHEMA_VERSION")"
if [ "${SEC_K8S_SCHEMA_VERSION}" != "${K8S_SCHEMA_VERSION}" ]; then
  fail "sandbox-image/security/Dockerfile K8S_SCHEMA_VERSION=${SEC_K8S_SCHEMA_VERSION} does not match base ${K8S_SCHEMA_VERSION}"
fi

for sec_line in \
  "agent-sandbox ${AGENT_SANDBOX_VERSION}" \
  "https://github.com/kubernetes-sigs/agent-sandbox.git" \
  "https://github.com/aquasecurity/trivy/releases/download/\${TRIVY_VERSION}/trivy_\${TRIVY_VERSION#v}_Linux-\${TRIVY_ARCH}.tar.gz" \
  "https://github.com/kyverno/kyverno/releases/download/\${KYVERNO_VERSION}/kyverno-cli_\${KYVERNO_VERSION}_linux_\${KYVERNO_ARCH}.tar.gz" \
  "https://github.com/FairwindsOps/pluto/releases/download/\${PLUTO_VERSION}/pluto_\${PLUTO_VERSION#v}_linux_\${TARGETARCH}.tar.gz" \
  "https://github.com/yannh/kubernetes-json-schema.git" \
  "https://k8s-schemas.home-operations.com/\${rel}" \
  "USER 65532:65532" \
  "git config --system safe.directory /workspace" \
  "TRIVY_SKIP_CHECK_UPDATE=true" \
  "TRIVY_DISABLE_TELEMETRY=true" \
  "COPY --from=tools-builder /out/kubeconform /usr/local/libexec/kubeconform" \
  "COPY --from=schemas /out/schemas /usr/local/share/kubeconform-schemas" \
  "COPY --chmod=0755 kubeconform-offline.sh /usr/local/bin/kubeconform"; do
  if ! grep -Fq "${sec_line}" "${SECURITY_DOCKERFILE}"; then
    fail "sandbox-image/security/Dockerfile missing required line: ${sec_line}"
  fi
done
echo "OK: sandbox-image/security/Dockerfile pinned tools and offline security invariants validated"

# Verify specialized IaC sandbox variant Dockerfile.
[ -f "${IAC_DOCKERFILE}" ] || fail "missing ${IAC_DOCKERFILE}"

check_semver_arg_in "${IAC_DOCKERFILE}" "sandbox-image/iac/Dockerfile" "GO_VERSION" '^[0-9]+\.[0-9]+(\.[0-9]+)?$'
check_semver_arg_in "${IAC_DOCKERFILE}" "sandbox-image/iac/Dockerfile" "AGENT_SANDBOX_VERSION" '^v[0-9]+\.[0-9]+\.[0-9]+$'
check_semver_arg_in "${IAC_DOCKERFILE}" "sandbox-image/iac/Dockerfile" "OPENTOFU_VERSION" '^v[0-9]+\.[0-9]+\.[0-9]+$'
check_semver_arg_in "${IAC_DOCKERFILE}" "sandbox-image/iac/Dockerfile" "TFLINT_VERSION" '^v[0-9]+\.[0-9]+\.[0-9]+$'

IAC_AGENT_SANDBOX_VERSION="$(extract_arg_from "${IAC_DOCKERFILE}" "AGENT_SANDBOX_VERSION")"
if [ "${IAC_AGENT_SANDBOX_VERSION}" != "${AGENT_SANDBOX_VERSION}" ]; then
  fail "sandbox-image/iac/Dockerfile AGENT_SANDBOX_VERSION=${IAC_AGENT_SANDBOX_VERSION} does not match base ${AGENT_SANDBOX_VERSION}"
fi

for iac_line in \
  "agent-sandbox ${AGENT_SANDBOX_VERSION}" \
  "https://github.com/kubernetes-sigs/agent-sandbox.git" \
  "https://github.com/opentofu/opentofu/releases/download/\${OPENTOFU_VERSION}/tofu_\${OPENTOFU_VERSION#v}_linux_\${TARGETARCH}.tar.gz" \
  "https://github.com/terraform-linters/tflint/releases/download/\${TFLINT_VERSION}/tflint_linux_\${TARGETARCH}.zip" \
  "USER 65532:65532" \
  "git config --system safe.directory /workspace" \
  "TF_IN_AUTOMATION=1" \
  "CHECKPOINT_DISABLE=1"; do
  if ! grep -Fq "${iac_line}" "${IAC_DOCKERFILE}"; then
    fail "sandbox-image/iac/Dockerfile missing required line: ${iac_line}"
  fi
done
echo "OK: sandbox-image/iac/Dockerfile pinned tools and offline IaC invariants validated"

# Verify specialized GitOps diff sandbox variant Dockerfile.
[ -f "${GITOPS_DOCKERFILE}" ] || fail "missing ${GITOPS_DOCKERFILE}"
[ -f "${GITOPS_WRAPPER}" ] || fail "missing ${GITOPS_WRAPPER}"
[ -x "${GITOPS_WRAPPER}" ] || fail "${GITOPS_WRAPPER} must be executable (chmod +x)"
if ! cmp -s "${WRAPPER}" "${GITOPS_WRAPPER}"; then
  fail "sandbox-image/gitops/kubeconform-offline.sh drifted from sandbox-image/kubeconform-offline.sh"
fi

check_semver_arg_in "${GITOPS_DOCKERFILE}" "sandbox-image/gitops/Dockerfile" "GO_VERSION" '^[0-9]+\.[0-9]+(\.[0-9]+)?$'
check_semver_arg_in "${GITOPS_DOCKERFILE}" "sandbox-image/gitops/Dockerfile" "AGENT_SANDBOX_VERSION" '^v[0-9]+\.[0-9]+\.[0-9]+$'
check_semver_arg_in "${GITOPS_DOCKERFILE}" "sandbox-image/gitops/Dockerfile" "FLATE_VERSION" '^v[0-9]+\.[0-9]+\.[0-9]+$'
check_semver_arg_in "${GITOPS_DOCKERFILE}" "sandbox-image/gitops/Dockerfile" "KUBECONFORM_VERSION" '^v[0-9]+\.[0-9]+\.[0-9]+$'
check_semver_arg_in "${GITOPS_DOCKERFILE}" "sandbox-image/gitops/Dockerfile" "K8S_SCHEMA_VERSION" '^v[0-9]+\.[0-9]+\.[0-9]+$'
check_semver_arg_in "${GITOPS_DOCKERFILE}" "sandbox-image/gitops/Dockerfile" "PLUTO_VERSION" '^v[0-9]+\.[0-9]+\.[0-9]+$'
check_semver_arg_in "${GITOPS_DOCKERFILE}" "sandbox-image/gitops/Dockerfile" "YQ_VERSION" '^v[0-9]+\.[0-9]+\.[0-9]+$'
check_semver_arg_in "${GITOPS_DOCKERFILE}" "sandbox-image/gitops/Dockerfile" "RG_VERSION" '^[0-9]+\.[0-9]+\.[0-9]+$'
check_semver_arg_in "${GITOPS_DOCKERFILE}" "sandbox-image/gitops/Dockerfile" "FD_VERSION" '^v[0-9]+\.[0-9]+\.[0-9]+$'

GITOPS_AGENT_SANDBOX_VERSION="$(extract_arg_from "${GITOPS_DOCKERFILE}" "AGENT_SANDBOX_VERSION")"
if [ "${GITOPS_AGENT_SANDBOX_VERSION}" != "${AGENT_SANDBOX_VERSION}" ]; then
  fail "sandbox-image/gitops/Dockerfile AGENT_SANDBOX_VERSION=${GITOPS_AGENT_SANDBOX_VERSION} does not match base ${AGENT_SANDBOX_VERSION}"
fi
GITOPS_K8S_SCHEMA_VERSION="$(extract_arg_from "${GITOPS_DOCKERFILE}" "K8S_SCHEMA_VERSION")"
if [ "${GITOPS_K8S_SCHEMA_VERSION}" != "${K8S_SCHEMA_VERSION}" ]; then
  fail "sandbox-image/gitops/Dockerfile K8S_SCHEMA_VERSION=${GITOPS_K8S_SCHEMA_VERSION} does not match base ${K8S_SCHEMA_VERSION}"
fi

for gitops_line in \
  "agent-sandbox ${AGENT_SANDBOX_VERSION}" \
  "https://github.com/kubernetes-sigs/agent-sandbox.git" \
  "github.com/home-operations/flate/cmd/flate@\${FLATE_VERSION}" \
  "https://github.com/FairwindsOps/pluto/releases/download/\${PLUTO_VERSION}/pluto_\${PLUTO_VERSION#v}_linux_\${TARGETARCH}.tar.gz" \
  "https://github.com/BurntSushi/ripgrep/releases/download/\${RG_VERSION}/ripgrep-\${RG_VERSION}-\${MUSL_ARCH}.tar.gz" \
  "https://github.com/sharkdp/fd/releases/download/\${FD_VERSION}/fd-\${FD_VERSION}-\${MUSL_ARCH}.tar.gz" \
  "https://github.com/yannh/kubernetes-json-schema.git" \
  "https://k8s-schemas.home-operations.com/\${rel}" \
  "USER 65532:65532" \
  "ENV HOME=/tmp" \
  "git config --system safe.directory /workspace" \
  "COPY --from=tools-builder /out/kubeconform /usr/local/libexec/kubeconform" \
  "COPY --from=schemas /out/schemas /usr/local/share/kubeconform-schemas" \
  "COPY --chmod=0755 kubeconform-offline.sh /usr/local/bin/kubeconform"; do
  if ! grep -Fq "${gitops_line}" "${GITOPS_DOCKERFILE}"; then
    fail "sandbox-image/gitops/Dockerfile missing required line: ${gitops_line}"
  fi
done
echo "OK: sandbox-image/gitops/Dockerfile pinned tools and offline GitOps invariants validated"

# Verify README documents offline kubeconform schemas consistently.
if [ -f "${README}" ] && ! grep -Fq "offline \`kubeconform\`" "${README}"; then
  fail "README.md does not document offline kubeconform validation"
fi

# Verify vendored agent-sandbox subchart version and values.yaml image tag stay aligned.
[ -f "${AGENT_SANDBOX_CHART_YAML}" ] || fail "missing ${AGENT_SANDBOX_CHART_YAML}"
[ -f "${CHART_VALUES}" ] || fail "missing ${CHART_VALUES}"

SUBCHART_VERSION="$(awk '/^version:[[:space:]]*/ { sub(/^version:[[:space:]]*/, ""); gsub(/["'\''[:space:]]/, ""); print; exit }' "${AGENT_SANDBOX_CHART_YAML}")"
if [ "${SUBCHART_VERSION}" != "${EXPECTED_AGENT_SANDBOX_CHART_VERSION}" ]; then
  fail "charts/faber/charts/agent-sandbox/Chart.yaml version=${SUBCHART_VERSION} does not match expected ${EXPECTED_AGENT_SANDBOX_CHART_VERSION}"
fi
echo "OK: charts/faber/charts/agent-sandbox/Chart.yaml version=${SUBCHART_VERSION}"

SUBCHART_IMAGE_TAG="$(awk '
  /^agentSandbox:/ { in_as=1; next }
  in_as && /^[^[:space:]#]/ { in_as=0 }
  in_as && /^  image:/ { in_img=1; next }
  in_img && /^  [^[:space:]#]/ { in_img=0 }
  in_img && /^    tag:[[:space:]]*/ {
    sub(/^    tag:[[:space:]]*/, "")
    sub(/[[:space:]]*#.*/, "")
    gsub(/["'\''[:space:]]/, "")
    print
    exit
  }
' "${CHART_VALUES}")"
if [ "${SUBCHART_IMAGE_TAG}" != "${AGENT_SANDBOX_VERSION}" ]; then
  fail "charts/faber/values.yaml agentSandbox.image.tag=${SUBCHART_IMAGE_TAG} does not match AGENT_SANDBOX_VERSION=${AGENT_SANDBOX_VERSION}"
fi
echo "OK: charts/faber/values.yaml agentSandbox.image.tag=${SUBCHART_IMAGE_TAG}"

# Lint all shell scripts under scripts/ and sandbox-image/ when shellcheck is available.
mapfile -t SHELL_SCRIPTS < <(find "${REPO_ROOT}/scripts" "${REPO_ROOT}/sandbox-image" -maxdepth 2 -type f -name '*.sh' | sort)
if [ "${#SHELL_SCRIPTS[@]}" -gt 0 ]; then
  if command -v shellcheck >/dev/null 2>&1; then
    shellcheck "${SHELL_SCRIPTS[@]}"
    echo "OK: shellcheck passed for ${#SHELL_SCRIPTS[@]} script(s)"
  else
    echo "WARN: shellcheck not installed, skipped linting ${#SHELL_SCRIPTS[@]} script(s)" >&2
  fi
fi

echo "Sandbox schema integrity check passed."
