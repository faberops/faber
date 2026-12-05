#!/usr/bin/env bash
# Reports the Actions cache size of a GitHub repository and compares it with the limit.
#
# Usage:
#   scripts/actions-cache-usage.sh [owner/repo]
#
# The repository defaults to the origin remote of the current checkout. The limit
# defaults to 10 GiB and can be changed with ACTIONS_CACHE_LIMIT_BYTES.
set -euo pipefail

readonly DEFAULT_LIMIT_BYTES=10737418240

usage() {
  cat <<'EOF'
Usage: actions-cache-usage.sh [owner/repo]

Prints the Actions cache size of a GitHub repository and compares it with the limit.

Arguments:
  owner/repo   Repository to inspect. Defaults to the origin remote of the checkout.

Environment:
  ACTIONS_CACHE_LIMIT_BYTES   Cache size limit in bytes. Defaults to 10737418240 (10 GiB).
  GITHUB_TOKEN, GH_TOKEN      Token used for the API call. Optional for public repositories.
EOF
}

case "${1:-}" in
  -h | --help)
    usage
    exit 0
    ;;
esac

repo="${1:-}"
if [[ -z "${repo}" ]]; then
  remote="$(git config --get remote.origin.url || true)"
  repo="$(printf '%s' "${remote}" | sed -E 's#^(git@[^:]+:|https?://[^/]+/)##; s#\.git$##')"
  if [[ -z "${repo}" ]]; then
    echo "FAIL: no repository given and none found in the origin remote." >&2
    echo "Usage: actions-cache-usage.sh owner/repo" >&2
    exit 2
  fi
fi
if [[ ! "${repo}" =~ ^[A-Za-z0-9._-]+/[A-Za-z0-9._-]+$ ]]; then
  echo "FAIL: ${repo} is not an owner/repo pair." >&2
  exit 2
fi

limit_bytes="${ACTIONS_CACHE_LIMIT_BYTES:-${DEFAULT_LIMIT_BYTES}}"
if [[ ! "${limit_bytes}" =~ ^[0-9]+$ ]]; then
  echo "FAIL: ACTIONS_CACHE_LIMIT_BYTES must be a whole number of bytes." >&2
  exit 2
fi

token="${GITHUB_TOKEN:-${GH_TOKEN:-}}"
headers=(-H "Accept: application/vnd.github+json" -H "X-GitHub-Api-Version: 2022-11-28")
if [[ -n "${token}" ]]; then
  headers+=(-H "Authorization: Bearer ${token}")
fi

body="$(mktemp)"
trap 'rm -f -- "${body}"' EXIT
status="$(curl -sS -o "${body}" -w '%{http_code}' "${headers[@]}" \
  "https://api.github.com/repos/${repo}/actions/cache/usage")"
if [[ "${status}" != "200" ]]; then
  echo "FAIL: the API answered ${status} for ${repo}." >&2
  jq -r '.message // empty' <"${body}" >&2 || true
  exit 2
fi

size_bytes="$(jq -er '.active_caches_size_in_bytes' <"${body}")"
entry_count="$(jq -er '.active_caches_count' <"${body}")"

gib() {
  awk -v bytes="$1" 'BEGIN { printf "%.3f", bytes / 1073741824 }'
}

headroom_bytes=$((limit_bytes - size_bytes))

printf 'repository: %s\n' "${repo}"
printf 'cache entries: %s\n' "${entry_count}"
printf 'cache size: %s bytes (%s GiB)\n' "${size_bytes}" "$(gib "${size_bytes}")"
printf 'limit: %s bytes (%s GiB)\n' "${limit_bytes}" "$(gib "${limit_bytes}")"
printf 'headroom: %s bytes (%s GiB)\n' "${headroom_bytes}" "$(gib "${headroom_bytes}")"

if ((size_bytes > limit_bytes)); then
  echo "FAIL: the Actions cache is above the limit."
  exit 1
fi

echo "OK: the Actions cache is within the limit."
