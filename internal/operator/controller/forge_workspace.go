package controller

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/engine/runner"
	"github.com/faberops/faber/internal/engine/sandbox"
	"github.com/faberops/faber/internal/operator/forge"
	"github.com/faberops/faber/internal/operator/forge/forgetypes"
)

// forgeWorkspaceProvider lets the deterministic upgrade fast path run without
// a sandbox. Sessions read target files from the forge at one ref and keep
// edits in memory, so the resulting diff can be opened as a pull request.
type forgeWorkspaceProvider struct {
	forge forge.Forge
	ref   string
}

// fastPathForgeWorkspace returns a forgeWorkspaceProvider for repo, or nil
// when the repository has no forge access.
func (r *AutomationRunReconciler) fastPathForgeWorkspace(ctx context.Context, repo *faberv1beta1.Repository, logger *slog.Logger) runner.SandboxProvider {
	if repo == nil || (r.ForgeFactory == nil && !forge.HasCredentials(repo)) {
		return nil
	}
	drv, err := r.buildForge(ctx, repo)
	if err != nil {
		if logger != nil {
			logger.Warn("init forge client for upgrade fast path failed", slog.String("repository", repo.Name), slog.Any("error", err))
		}
		return nil
	}
	return &forgeWorkspaceProvider{forge: drv, ref: repo.Spec.EffectiveForge().DefaultBranch}
}

func (p *forgeWorkspaceProvider) Acquire(_ context.Context, _ string) (runner.SandboxSession, error) {
	return &forgeWorkspaceSession{
		forge:  p.forge,
		ref:    p.ref,
		base:   map[string][]byte{},
		edited: map[string][]byte{},
	}, nil
}

// forgeWorkspaceSession implements sandbox.Tier1Session over forge reads and
// in-memory writes. It cannot run validation commands.
type forgeWorkspaceSession struct {
	forge  forge.Forge
	ref    string
	base   map[string][]byte
	edited map[string][]byte
}

var _ sandbox.Tier1Session = (*forgeWorkspaceSession)(nil)

func (s *forgeWorkspaceSession) ClaimName() string             { return "" }
func (s *forgeWorkspaceSession) Tools() []runner.Tool          { return nil }
func (s *forgeWorkspaceSession) Close(_ context.Context) error { return nil }
func (s *forgeWorkspaceSession) SetOutcome(_ string)           {}

func (s *forgeWorkspaceSession) ReadWorkspaceFile(ctx context.Context, relPath string) ([]byte, error) {
	cleaned, err := forgetypes.CleanRepoPath(relPath)
	if err != nil {
		return nil, err
	}
	if data, ok := s.edited[cleaned]; ok {
		return data, nil
	}
	if data, ok := s.base[cleaned]; ok {
		return data, nil
	}
	data, found, err := forge.ReadRepoFile(ctx, s.forge, s.ref, cleaned)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, fmt.Errorf("%s not found at %s", cleaned, s.ref)
	}
	s.base[cleaned] = data
	return data, nil
}

func (s *forgeWorkspaceSession) WriteWorkspaceFile(_ context.Context, relPath string, content []byte) error {
	cleaned, err := forgetypes.CleanRepoPath(relPath)
	if err != nil {
		return err
	}
	s.edited[cleaned] = append([]byte(nil), content...)
	return nil
}

func (s *forgeWorkspaceSession) ExtractDiff(_ context.Context) (*sandbox.DiffResult, error) {
	return sandbox.DiffEditedFiles(s.base, s.edited), nil
}

func (s *forgeWorkspaceSession) RunValidation(_ context.Context, commands []string) (*sandbox.ValidationResult, error) {
	if len(commands) > 0 {
		return nil, errors.New("validation commands need a sandbox")
	}
	return &sandbox.ValidationResult{Passed: true}, nil
}
