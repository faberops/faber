#!/usr/bin/env bash
set -euo pipefail

cd "$(dirname "${BASH_SOURCE[0]}")/.."
root=$(pwd -P)
tmp=$(mktemp -d)
trap 'rm -rf -- "$tmp"' EXIT

check_context() {
  local dockerfile=$1 binary=$2 arch file missing=0
  local probe="$tmp/$dockerfile" output="$tmp/$binary"

  # Let BuildKit apply the real COPY (including globs and destinations) and
  # .dockerignore rules, without fetching a Go image or running a compiler.
  if ! awk '
    /^# syntax=/ { print; next }
    /^[[:space:]]*#/ { next }
    {
      instruction = instruction $0
      if (sub(/\\[[:space:]]*$/, " ", instruction)) next
      sub(/^[[:space:]]+/, "", instruction)
      split(instruction, words, /[[:space:]]+/)
      name = toupper(words[1])
      if (name == "FROM") {
        builder = tolower(instruction) ~ /[[:space:]]as[[:space:]]+go-builder[[:space:]]*$/
        if (builder) print "FROM scratch AS go-builder"
      } else if (builder) {
        if (name ~ /^(COPY|WORKDIR|ARG|ENV)$/) print instruction
        if (name == "RUN" && instruction ~ /[[:space:]]go[[:space:]]+build[[:space:]]/) {
          found = 1
          exit
        }
      }
      instruction = ""
    }
    END { if (!found) exit 1 }
  ' "$dockerfile" > "$probe"; then
    echo "$dockerfile: could not find go build in the go-builder stage" >&2
    return 1
  fi
  if [[ -f $dockerfile.dockerignore ]]; then
    cp -- "$dockerfile.dockerignore" "$probe.dockerignore" || return 1
  fi
  if ! docker buildx build --progress=plain --network=none --output "type=local,dest=$output" \
      --file "$probe" . > "$tmp/build.log" 2>&1; then
    echo "$dockerfile: could not copy the Go build context (check COPY sources and .dockerignore)" >&2
    tail -n 40 "$tmp/build.log" >&2
    return 1
  fi

  for arch in amd64 arm64; do
    CGO_ENABLED=0 GOOS=linux GOARCH="$arch" "${GO:-go}" list -deps -json "./cmd/$binary" |
      jq -r --arg root "$root/" '
        select((.Dir // "") | startswith($root))
        | (.Dir | ltrimstr($root)) as $dir
        | [.GoFiles, .HFiles, .SFiles, .SysoFiles, .EmbedFiles][] // []
        | .[] | "\($dir)/\(.)"
      ' > "$tmp/$arch.files" || return 1
  done

  sort -u "$tmp/amd64.files" "$tmp/arm64.files" > "$tmp/files"
  for file in go.mod go.sum; do
    printf '%s\n' "$file" >> "$tmp/files"
  done
  while IFS= read -r file; do
    if ! cmp -s -- "$file" "$output/src/$file"; then
      echo "$dockerfile: $file is missing from the Go build context or differs (check COPY for $(dirname "$file") and .dockerignore)" >&2
      missing=1
    fi
  done < "$tmp/files"
  if ((missing == 0)); then
    echo "$dockerfile: Go build context covers $binary on linux/amd64 and linux/arm64"
  fi
  return "$missing"
}

check_image_inputs() {
  local entry=$1 dockerfile context paths copy_sources src pathspec missing=0
  local -a watched inputs
  dockerfile=$(jq -er '.dockerfile' <<< "$entry") || return 1
  context=$(jq -er '.context' <<< "$entry") || return 1
  paths=$(jq -er '.paths[]' <<< "$entry") || return 1
  mapfile -t watched <<< "$paths"
  git ls-files -z -- "${watched[@]}" | LC_ALL=C sort -zu > "$tmp/watched" || return 1

  # Read local COPY sources from both shell and JSON forms, excluding COPY --from stages.
  copy_sources=$(awk '
    /^[[:space:]]*#/ { next }
    {
      instruction = instruction $0
      if (sub(/\\[[:space:]]*$/, " ", instruction)) next
      if (toupper(instruction) ~ /^[[:space:]]*COPY[[:space:]]+/) {
        sub(/^[[:space:]]*[^[:space:]]+[[:space:]]+/, "", instruction)
        print instruction
      }
      instruction = ""
    }
  ' "$dockerfile" | jq -Rr '
    capture("^(?<flags>(?:--\\S+\\s+)*)(?<args>.*)$")
    | select(.flags | test("(^|\\s)--from=") | not)
    | .args | if startswith("[") then fromjson else [scan("\\S+")] end | .[0:-1][]
  ') || return 1

  inputs=("${dockerfile#./}")
  for src in "$context/.dockerignore" "$dockerfile.dockerignore"; do
    if [[ -f $src ]]; then inputs+=("${src#./}"); fi
  done
  if [[ -n $copy_sources ]]; then
    while IFS= read -r src; do
      src=${src#/}
      if [[ $context != . ]]; then src="${context#./}/${src#./}"; fi
      inputs+=("${src:-.}")
    done <<< "$copy_sources"
  fi

  for src in "${inputs[@]}"; do
    pathspec=$src
    if [[ $src == *[\*\?\[]* ]]; then pathspec=":(glob)$src"; fi
    git ls-files -z -- "$pathspec" | LC_ALL=C sort -zu > "$tmp/source" || return 1
    LC_ALL=C comm -z23 "$tmp/source" "$tmp/watched" > "$tmp/unwatched" || return 1
    if [[ ! -s $tmp/source || -s $tmp/unwatched ]]; then
      echo "$dockerfile: .github/image-inputs.json does not cover input $src" >&2
      missing=1
    fi
  done
  if ((missing == 0)); then
    echo "$dockerfile: image change detection covers its COPY and Docker inputs"
  fi
  return "$missing"
}

# Keep this set in sync with the matrix images and dedicated variant jobs in images.yaml.
if ! jq -e 'type == "array" and (map([.name, .variant]) | sort) == ([
  ["faber-controller", null], ["faber-standalone", null], ["proba", null], ["faber-sandbox", null],
  [null, "security"], [null, "iac"], [null, "gitops"]
] | sort)' .github/image-inputs.json >/dev/null; then
  echo '.github/image-inputs.json must list faber-controller, faber-standalone, proba, faber-sandbox and the security, iac, and gitops variants exactly once each' >&2
  exit 1
fi

result=0
entries=$(jq -ce '.[]' .github/image-inputs.json)
while IFS= read -r entry; do
  check_image_inputs "$entry" || result=1
done <<< "$entries"
((result == 0)) || exit "$result"

check_context Dockerfile faber-controller || result=1
check_context Dockerfile.standalone faber-standalone || result=1
exit "$result"
