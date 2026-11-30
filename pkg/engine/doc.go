// Package engine exposes faber's bounded ReAct agent runtime as a stable,
// domain-agnostic Go SDK.
//
// The package wraps faber's verified internal engine components without
// coupling callers to Kubernetes CRDs, GitOps controllers, SQLite or
// PostgreSQL storage, or the embedded Web GUI:
//
//   - Runner executes bounded multi-step tool loops and toolless strict-JSON
//     turns with optional independent verification and structured EventSink
//     callbacks.
//   - LLMClient, OpenAIClient, AnthropicClient, and FallbackClient handle
//     OpenAI-compatible and Anthropic Messages endpoints with deterministic
//     prompt prefix caching and automatic 429/5xx model fallback.
//   - Governor enforces hard step, token, USD cost, wall-clock timeout, and
//     repeated-tool-call loop limits outside the model loop.
//   - StrictSchema compiles OpenAPI v3 and JSON Schema documents for strict
//     input and output validation with single-turn automatic repair.
//   - MCPClient connects to Streamable HTTP Model Context Protocol servers
//     with per-tool allowlists and wraps discovered tools for Runner.
//   - OCIToolkit and HTTPFetchToolkit provide allowlisted, SSRF-guarded
//     read-only OCI registry and HTTP GET tools for Runner and Code Mode.
//   - Sandbox, SandboxdClient, and AgentSandboxProvider integrate isolated
//     ephemeral gVisor sandboxes via sandboxd HTTP and gRPC endpoints.
package engine
