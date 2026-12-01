package forge

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	faberv1alpha1 "github.com/faberops/faber/api/v1alpha1"
	"github.com/faberops/faber/internal/observability"
	"github.com/faberops/faber/internal/operator/forge/forgetypes"
	forgegitea "github.com/faberops/faber/internal/operator/forge/gitea"
	forgegithub "github.com/faberops/faber/internal/operator/forge/github"
	forgegitlab "github.com/faberops/faber/internal/operator/forge/gitlab"
)

// Factory constructs a Forge driver for a GitOpsRepository.
type Factory func(ctx context.Context, repo *faberv1alpha1.GitOpsRepository) (Forge, error)

var (
	_ Client     = (*forgegithub.Driver)(nil)
	_ Client     = (*forgegitlab.Driver)(nil)
	_ Client     = (*forgegitea.Driver)(nil)
	_ FileReader = (*forgegithub.Driver)(nil)
	_ FileReader = (*forgegitlab.Driver)(nil)
	_ FileReader = (*forgegitea.Driver)(nil)
)

// HasCredentials reports whether repo declares a secret reference for its
// configured forge provider.
func HasCredentials(repo *faberv1alpha1.GitOpsRepository) bool {
	if repo == nil {
		return false
	}
	ef := repo.Spec.EffectiveForge()
	switch ef.Provider {
	case faberv1alpha1.ForgeProviderGitHub:
		return (repo.Spec.GitHub != nil && strings.TrimSpace(repo.Spec.GitHub.PrivateKeySecretRef.Name) != "") ||
			(ef.TokenSecretRef != nil && strings.TrimSpace(ef.TokenSecretRef.Name) != "")
	case faberv1alpha1.ForgeProviderGitLab, faberv1alpha1.ForgeProviderGitea, faberv1alpha1.ForgeProviderForgejo:
		return ef.TokenSecretRef != nil && strings.TrimSpace(ef.TokenSecretRef.Name) != ""
	default:
		return false
	}
}

// NewFromRepository resolves a GitOpsRepository's forge configuration (supporting
// both spec.forge and backwards-compatible spec.github), loads its Secret from
// repo.Namespace via k8sReader, and constructs the matching Forge driver.
func NewFromRepository(
	ctx context.Context,
	k8sReader client.Reader,
	repo *faberv1alpha1.GitOpsRepository,
	httpClient *http.Client,
	metrics *observability.Metrics,
	nowFn func() time.Time,
) (Forge, error) {
	if repo == nil {
		return nil, errors.New("forge: repository is required")
	}
	if repo.Spec.GitHub == nil && repo.Spec.Forge == nil {
		return nil, errors.New("forge: either spec.github or spec.forge must be configured")
	}
	if k8sReader == nil {
		return nil, errors.New("forge: kubernetes reader is required to load credentials")
	}

	ef := repo.Spec.EffectiveForge()
	if !ef.Provider.IsValid() {
		return nil, fmt.Errorf("forge: unsupported provider %q", ef.Provider)
	}
	if ef.Owner == "" || ef.Repo == "" {
		return nil, fmt.Errorf("forge: owner and repo are required for provider %q", ef.Provider)
	}

	boundedClient := forgetypes.EnsureHTTPClient(httpClient)

	switch ef.Provider {
	case faberv1alpha1.ForgeProviderGitHub:
		switch {
		case repo.Spec.GitHub != nil:
			pemBytes, err := readSecretBytes(ctx, k8sReader, repo.Namespace, repo.Spec.GitHub.PrivateKeySecretRef, "GitHub App private key")
			if err != nil {
				return nil, err
			}
			return forgegithub.New(forgegithub.Config{
				Owner:          ef.Owner,
				Repo:           ef.Repo,
				DefaultBranch:  ef.DefaultBranch,
				BranchPrefix:   ef.BranchPrefix,
				AppID:          repo.Spec.GitHub.AppID,
				InstallationID: repo.Spec.GitHub.InstallationID,
				PrivateKeyPEM:  pemBytes,
				APIBaseURL:     ef.BaseURL,
				HTTPClient:     boundedClient,
				Metrics:        metrics,
				Now:            nowFn,
			})
		case ef.TokenSecretRef != nil:
			tokBytes, err := readSecretBytes(ctx, k8sReader, repo.Namespace, *ef.TokenSecretRef, "GitHub API token")
			if err != nil {
				return nil, err
			}
			return forgegithub.New(forgegithub.Config{
				Owner:         ef.Owner,
				Repo:          ef.Repo,
				DefaultBranch: ef.DefaultBranch,
				BranchPrefix:  ef.BranchPrefix,
				Token:         strings.TrimSpace(string(tokBytes)),
				APIBaseURL:    ef.BaseURL,
				HTTPClient:    boundedClient,
				Metrics:       metrics,
				Now:           nowFn,
			})
		default:
			return nil, errors.New("forge: either spec.github or spec.forge.tokenSecretRef is required for provider github")
		}

	case faberv1alpha1.ForgeProviderGitLab:
		if ef.TokenSecretRef == nil {
			return nil, errors.New("forge: spec.forge.tokenSecretRef is required for provider gitlab")
		}
		tokBytes, err := readSecretBytes(ctx, k8sReader, repo.Namespace, *ef.TokenSecretRef, "GitLab API token")
		if err != nil {
			return nil, err
		}
		return forgegitlab.New(forgegitlab.Config{
			BaseURL:       ef.BaseURL,
			Owner:         ef.Owner,
			Repo:          ef.Repo,
			DefaultBranch: ef.DefaultBranch,
			BranchPrefix:  ef.BranchPrefix,
			Token:         strings.TrimSpace(string(tokBytes)),
			HTTPClient:    boundedClient,
			Metrics:       metrics,
			Now:           nowFn,
		})

	case faberv1alpha1.ForgeProviderGitea, faberv1alpha1.ForgeProviderForgejo:
		if ef.BaseURL == "" {
			return nil, fmt.Errorf("forge: spec.forge.baseUrl is required for provider %s", ef.Provider)
		}
		if ef.TokenSecretRef == nil {
			return nil, fmt.Errorf("forge: spec.forge.tokenSecretRef is required for provider %s", ef.Provider)
		}
		tokBytes, err := readSecretBytes(ctx, k8sReader, repo.Namespace, *ef.TokenSecretRef, fmt.Sprintf("%s API token", ef.Provider.DisplayName()))
		if err != nil {
			return nil, err
		}
		return forgegitea.New(forgegitea.Config{
			Provider:      ef.Provider,
			BaseURL:       ef.BaseURL,
			Owner:         ef.Owner,
			Repo:          ef.Repo,
			DefaultBranch: ef.DefaultBranch,
			BranchPrefix:  ef.BranchPrefix,
			Token:         strings.TrimSpace(string(tokBytes)),
			HTTPClient:    boundedClient,
			Metrics:       metrics,
			Now:           nowFn,
		})

	default:
		return nil, fmt.Errorf("forge: unsupported provider %q", ef.Provider)
	}
}

func readSecretBytes(ctx context.Context, reader client.Reader, namespace string, ref faberv1alpha1.SecretKeyRef, label string) ([]byte, error) {
	if strings.TrimSpace(ref.Name) == "" || strings.TrimSpace(ref.Key) == "" {
		return nil, fmt.Errorf("forge: %s secret name and key are required", label)
	}
	var sec corev1.Secret
	if err := reader.Get(ctx, types.NamespacedName{Namespace: namespace, Name: ref.Name}, &sec); err != nil {
		return nil, fmt.Errorf("forge: read %s secret %s/%s: %w", label, namespace, ref.Name, err)
	}
	val, ok := sec.Data[ref.Key]
	if !ok || len(bytesTrimSpace(val)) == 0 {
		return nil, fmt.Errorf("forge: %s secret %s/%s missing or empty key %q", label, namespace, ref.Name, ref.Key)
	}
	return val, nil
}

func bytesTrimSpace(b []byte) []byte {
	return []byte(strings.TrimSpace(string(b)))
}
