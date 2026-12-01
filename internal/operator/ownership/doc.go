// Package ownership implements the deterministic zero-cost Ownership resolver
// mapping Kubernetes workloads (Deployment, StatefulSet, DaemonSet, Pod,
// HelmRelease, Application) to their owning Repository, repository path,
// and commit SHA before any LLM call is made.
package ownership
