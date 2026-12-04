package policy

import (
	"fmt"
	"math/rand"
	"testing"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/engine/sandbox"
)

// Property test for commits fd0220a and fe84d3d (I-1, I-2, I-4): path traversal,
// leading-slash paths, and symlinks must ALWAYS fail closed in policy evaluation.
func TestPropertyPolicyGateFailClosedSymlinksAndTraversal(t *testing.T) {
	t.Parallel()

	eval := NewEvaluator(nil)
	repo := &faberv1beta1.Repository{
		Spec: faberv1beta1.RepositorySpec{
			Guardrails: faberv1beta1.RepositoryGuardrails{
				AllowPaths: []string{"**"},
			},
		},
	}

	badPaths := []string{
		"../secret.yaml",
		"kubernetes/../../etc/passwd",
		"/etc/shadow",
		"apps/./../../root/.ssh/id_ed25519",
	}
	for _, p := range badPaths {
		res := eval.Evaluate(EvalRequest{
			PolicyName: "prop-test",
			Repository: repo,
			Diff: &sandbox.DiffResult{
				Additions:    []sandbox.FileChange{{Path: p, Content: []byte("ok: true\n")}},
				ChangedFiles: 1,
				ChangedLines: 1,
			},
			Validation: &sandbox.ValidationResult{
				Passed:   true,
				Commands: []sandbox.ValidationCommandResult{{Command: "kubeconform", ExitCode: 0}},
			},
		})
		if res.Allowed {
			t.Fatalf("expected traversal/absolute path %q to be denied", p)
		}
	}

	// Any symlink present in Diff.Symlinks must fail closed.
	rng := rand.New(rand.NewSource(202601))
	for i := 0; i < 50; i++ {
		sym := fmt.Sprintf("kubernetes/apps/app-%d/link", rng.Intn(1000))
		res := eval.Evaluate(EvalRequest{
			PolicyName: "prop-symlink",
			Repository: repo,
			Diff: &sandbox.DiffResult{
				Additions:    []sandbox.FileChange{{Path: "kubernetes/apps/demo/deploy.yaml", Content: []byte("ok: true\n")}},
				Symlinks:     []string{sym},
				ChangedFiles: 1,
				ChangedLines: 1,
			},
			Validation: &sandbox.ValidationResult{
				Passed:   true,
				Commands: []sandbox.ValidationCommandResult{{Command: "kubeconform", ExitCode: 0}},
			},
		})
		if res.Allowed {
			t.Fatalf("expected symlink %q to fail closed", sym)
		}
	}
}

// Property test for commit fe84d3d (I-4): DenyPaths must ALWAYS win over
// AllowPaths, even when AllowPaths is a wildcard matching everything.
func TestPropertyPolicyGateDenyAlwaysWinsOverAllow(t *testing.T) {
	t.Parallel()

	eval := NewEvaluator(nil)
	rng := rand.New(rand.NewSource(840304))
	deniedPrefixes := []string{"flux/", "talos/", ".github/workflows/", "kubernetes/bootstrap/"}

	for i := 0; i < 100; i++ {
		prefix := deniedPrefixes[rng.Intn(len(deniedPrefixes))]
		filePath := fmt.Sprintf("%sitem-%d/config.yaml", prefix, rng.Intn(500))
		repo := &faberv1beta1.Repository{
			Spec: faberv1beta1.RepositorySpec{
				Guardrails: faberv1beta1.RepositoryGuardrails{
					AllowPaths: []string{"**"},
					DenyPaths:  []string{"flux/**", "talos/**", ".github/workflows/**", "kubernetes/bootstrap/**"},
				},
			},
		}
		res := eval.Evaluate(EvalRequest{
			PolicyName: "prop-deny-wins",
			Repository: repo,
			Diff: &sandbox.DiffResult{
				Additions:    []sandbox.FileChange{{Path: filePath, Content: []byte("key: value\n")}},
				ChangedFiles: 1,
				ChangedLines: 1,
			},
			Validation: &sandbox.ValidationResult{
				Passed:   true,
				Commands: []sandbox.ValidationCommandResult{{Command: "kubeconform", ExitCode: 0}},
			},
		})
		if res.Allowed {
			t.Fatalf("denied path %q was allowed despite DenyPaths", filePath)
		}
	}
}

// Property test for commit fe84d3d (I-5): synthetic credentials embedded in
// arbitrary surrounding YAML content must ALWAYS be blocked by the secret scanner.
func TestPropertySecretScannerAlwaysBlocksSyntheticSecrets(t *testing.T) {
	t.Parallel()

	eval := NewEvaluator(nil)
	repo := &faberv1beta1.Repository{
		Spec: faberv1beta1.RepositorySpec{
			Guardrails: faberv1beta1.RepositoryGuardrails{
				AllowPaths: []string{"kubernetes/**"},
			},
		},
	}

	// Build synthetic test tokens dynamically so static scanners do not flag test literals.
	awsKey := "AKIA" + "IOSFODNN7EXAMPLE"
	ghPat := "ghp_" + "1234567890abcdefghijklmnopqrstuvwxyzABCD"
	privKey := "-----BEGIN " + "RSA PRIVATE KEY-----\nMIIEowIBAAKCAQEAtest\n-----END RSA PRIVATE KEY-----"
	secrets := []string{awsKey, ghPat, privKey}

	rng := rand.New(rand.NewSource(840305))
	for i := 0; i < 60; i++ {
		tok := secrets[rng.Intn(len(secrets))]
		body := fmt.Sprintf("# prefix-%d\napiVersion: v1\nkind: ConfigMap\ndata:\n  val: %q\n# suffix-%d\n",
			rng.Intn(999), tok, rng.Intn(999))
		res := eval.Evaluate(EvalRequest{
			PolicyName: "prop-secrets",
			Repository: repo,
			Diff: &sandbox.DiffResult{
				Additions:    []sandbox.FileChange{{Path: fmt.Sprintf("kubernetes/apps/app-%d/cm.yaml", i), Content: []byte(body)}},
				ChangedFiles: 1,
				ChangedLines: 5,
			},
			Validation: &sandbox.ValidationResult{
				Passed:   true,
				Commands: []sandbox.ValidationCommandResult{{Command: "kubeconform", ExitCode: 0}},
			},
		})
		if res.Allowed {
			t.Fatalf("iter %d: secret scanner failed to block embedded synthetic secret", i)
		}
	}
}
