#!/bin/sh
# Offline wrapper around kubeconform for zero-egress gVisor sandboxes.
# Defaults to baked-in local JSON schemas under /usr/local/share/kubeconform-schemas
# unless the caller explicitly passes -schema-location.
set -eu

for arg in "$@"; do
  case "$arg" in
    -schema-location|-schema-location=*)
      exec /usr/local/libexec/kubeconform "$@"
      ;;
  esac
done

exec /usr/local/libexec/kubeconform \
  -schema-location '/usr/local/share/kubeconform-schemas/{{ .Group }}/{{ .ResourceKind }}_{{ .ResourceAPIVersion }}.json' \
  -schema-location '/usr/local/share/kubeconform-schemas/k8s/{{ .ResourceKind }}{{ .KindSuffix }}.json' \
  "$@"
