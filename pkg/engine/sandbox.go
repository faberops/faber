package engine

import (
	"github.com/faberops/faber/internal/engine/runner"
	"github.com/faberops/faber/internal/engine/sandbox"
)

// Sandbox is the narrow transport interface to a running sandboxd instance
// (HTTP FilesystemService plus gRPC process.v1.ProcessService).
type Sandbox = sandbox.SandboxClient

// SandboxProvider provisions an ephemeral SandboxSession before a Runner loop.
type SandboxProvider = runner.SandboxProvider

// SandboxSession represents an active sandbox session attached to a run.
type SandboxSession = runner.SandboxSession

// SandboxdConfig configures direct in-cluster connectivity to sandboxd.
type SandboxdConfig = sandbox.SandboxdClientConfig

// SandboxdClient implements Sandbox over HTTP REST (:8080) and gRPC (:9090).
type SandboxdClient = sandbox.SandboxdClient

// SandboxFileEntry describes one entry returned by Sandbox.ListFiles.
type SandboxFileEntry = sandbox.FileEntry

// SandboxExecRequest configures one process execution inside a Sandbox.
type SandboxExecRequest = sandbox.ExecRequest

// SandboxExecResult holds captured stdout, stderr, duration, and exit code.
type SandboxExecResult = sandbox.ExecResult

// SandboxFileChange describes one added, modified, or deleted workspace file.
type SandboxFileChange = sandbox.FileChange

// SandboxDiffResult summarizes filesystem modifications extracted from a sandbox.
type SandboxDiffResult = sandbox.DiffResult

// SandboxValidationResult aggregates offline validation commands run in a sandbox.
type SandboxValidationResult = sandbox.ValidationResult

// AgentSandboxConfig configures AgentSandboxProvider for kubernetes-sigs/agent-sandbox.
type AgentSandboxConfig = sandbox.AgentSandboxConfig

// AgentSandboxProvider provisions ephemeral v1beta1 agent-sandbox pods directly.
type AgentSandboxProvider = sandbox.AgentSandboxProvider

// RepoBundle carries a repository archive and recent commit history for offline
// injection into a sandbox workspace.
type RepoBundle = sandbox.RepoBundle

// CommitHistoryEntry records one recent commit message replayed into offline git history.
type CommitHistoryEntry = sandbox.CommitHistoryEntry

// NewSandboxdClient dials sandboxd directly over its HTTP and gRPC endpoints.
func NewSandboxdClient(cfg SandboxdConfig) (*SandboxdClient, error) {
	return sandbox.NewSandboxdClient(cfg)
}

// NewAgentSandboxProvider constructs a Kubernetes v1beta1 AgentSandboxProvider.
func NewAgentSandboxProvider(cfg AgentSandboxConfig) (*AgentSandboxProvider, error) {
	return sandbox.NewAgentSandboxProvider(cfg)
}
