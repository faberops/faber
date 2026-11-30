// Package trigger provides a zero-dependency Apache-2.0 Go SDK for emitting
// CloudEvents v1.0 incident triggers from application microservices to Faber.
//
// The package uses only the Go standard library so external services can import
// github.com/faberops/faber/pkg/trigger without pulling Kubernetes, operator,
// or AGPL dependencies.
//
// Client signs request bodies with HMAC-SHA256 in the X-Faber-Signature-256
// header (or authenticates with a Bearer token), sends structured CloudEvents
// 1.0 JSON payloads, retries transient 429, 5xx, and network errors with
// exponential backoff and jitter, and fails immediately on non-retryable 4xx
// responses.
package trigger
