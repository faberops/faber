// Package effective defines the version-agnostic EffectiveAutomation domain seam
// consumed by the Faber operator controller.
//
// Adapters translate versioned Kubernetes CRD objects (faberops.dev/v1alpha1 in
// Wave 0, faberops.dev/v1beta1 in Wave 1) into an EffectiveAutomation so runtime
// execution, trust governance, and action routing remain decoupled from CRD
// schema versions without circular imports with internal/operator/controller.
package effective
