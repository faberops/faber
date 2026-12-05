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

result=0
check_context Dockerfile faber-controller || result=1
check_context Dockerfile.standalone faber-standalone || result=1

# images.yaml rebuilds an image on main only when its inputs change, so every
# COPY source of the Go Dockerfiles must appear in its change detection.
while IFS= read -r src; do
  if ! grep -qF -- "$src" .github/workflows/images.yaml; then
    echo "images.yaml: change detection does not watch COPY source $src" >&2
    result=1
  fi
done < <(awk '/^COPY[[:space:]]/ && !/--from=/ { for (i = 2; i < NF; i++) if ($i !~ /^--/) print $i }' \
  Dockerfile Dockerfile.standalone | sort -u)
if ((result == 0)); then
  echo "images.yaml change detection covers the Go Dockerfile COPY sources"
fi
exit "$result"
