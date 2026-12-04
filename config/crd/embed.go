// Package crd exposes the canonical faberops.dev/v1beta1 CRD manifests as an
// embedded filesystem so Go packages share config/crd/bases directly without
// duplicating YAML copies across the repository.
package crd

import "embed"

// BasesFS holds the generated faberops.dev CRD YAML files under bases/*.yaml.
//
//go:embed bases/*.yaml
var BasesFS embed.FS
