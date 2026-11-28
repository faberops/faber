package eval

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	sigsyaml "sigs.k8s.io/yaml"

	faberv1alpha1 "github.com/janpuc/faber/api/v1alpha1"
)

// LoadFixtures loads one or more eval cases from a single YAML/JSON file or
// recursively from a directory sorted deterministically by path.
func LoadFixtures(path string) ([]Case, error) {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		return nil, errors.New("eval: fixtures path is required")
	}
	info, err := os.Stat(trimmed)
	if err != nil {
		return nil, fmt.Errorf("eval: stat fixtures path %q: %w", trimmed, err)
	}

	var files []string
	if info.IsDir() {
		walkErr := filepath.WalkDir(trimmed, func(p string, d fs.DirEntry, wErr error) error {
			if wErr != nil {
				return wErr
			}
			if d.IsDir() {
				return nil
			}
			if isFixtureFile(p) {
				files = append(files, p)
			}
			return nil
		})
		if walkErr != nil {
			return nil, fmt.Errorf("eval: walk fixtures dir %q: %w", trimmed, walkErr)
		}
		sort.Strings(files)
	} else {
		files = []string{trimmed}
	}

	if len(files) == 0 {
		return nil, fmt.Errorf("eval: no YAML or JSON fixture files found under %q", trimmed)
	}

	var out []Case
	for _, f := range files {
		loaded, loadErr := loadFixtureFile(f)
		if loadErr != nil {
			return nil, loadErr
		}
		out = append(out, loaded...)
	}
	return out, nil
}

func loadFixtureFile(path string) ([]Case, error) {
	raw, err := os.ReadFile(path) // #nosec G304 -- operator-supplied fixture file path
	if err != nil {
		return nil, fmt.Errorf("eval: read fixture %q: %w", path, err)
	}

	var probe struct {
		Cases []Case `json:"cases"`
	}
	if err := sigsyaml.Unmarshal(raw, &probe); err != nil {
		return nil, fmt.Errorf("eval: parse fixture %q: %w", path, err)
	}

	absFile, err := filepath.Abs(path)
	if err != nil {
		absFile = path
	}

	if len(probe.Cases) > 0 {
		var suite Suite
		if err := sigsyaml.Unmarshal(raw, &suite); err != nil {
			return nil, fmt.Errorf("eval: parse suite %q: %w", path, err)
		}
		cases := make([]Case, 0, len(suite.Cases))
		for i := range suite.Cases {
			c := suite.Cases[i]
			c.SourceFile = absFile
			if c.PolicyPath == "" {
				c.PolicyPath = suite.PolicyPath
			}
			if c.RepositoryPath == "" {
				c.RepositoryPath = suite.RepositoryPath
			}
			if strings.TrimSpace(c.Name) == "" {
				return nil, fmt.Errorf("eval: fixture %q case[%d] is missing name", path, i)
			}
			cases = append(cases, c)
		}
		return cases, nil
	}

	var single Case
	if err := sigsyaml.Unmarshal(raw, &single); err != nil {
		return nil, fmt.Errorf("eval: parse case %q: %w", path, err)
	}
	if strings.TrimSpace(single.Name) == "" {
		return nil, fmt.Errorf("eval: fixture %q is missing name", path)
	}
	single.SourceFile = absFile
	return []Case{single}, nil
}

// LoadPolicy reads and strictly unmarshals a MaintenancePolicy YAML or JSON file.
func LoadPolicy(path string) (*faberv1alpha1.MaintenancePolicy, error) {
	raw, err := os.ReadFile(path) // #nosec G304 -- operator-supplied policy file path
	if err != nil {
		return nil, fmt.Errorf("eval: read policy %q: %w", path, err)
	}
	var pol faberv1alpha1.MaintenancePolicy
	if err := sigsyaml.UnmarshalStrict(raw, &pol); err != nil {
		return nil, fmt.Errorf("eval: unmarshal MaintenancePolicy %q: %w", path, err)
	}
	if pol.Kind != "" && pol.Kind != "MaintenancePolicy" {
		return nil, fmt.Errorf("eval: %q has kind %q, want MaintenancePolicy", path, pol.Kind)
	}
	if strings.TrimSpace(pol.Name) == "" {
		return nil, fmt.Errorf("eval: policy %q is missing metadata.name", path)
	}
	return &pol, nil
}

// LoadRepository reads and strictly unmarshals a GitOpsRepository YAML or JSON file.
func LoadRepository(path string) (*faberv1alpha1.GitOpsRepository, error) {
	raw, err := os.ReadFile(path) // #nosec G304 -- operator-supplied repository file path
	if err != nil {
		return nil, fmt.Errorf("eval: read repository %q: %w", path, err)
	}
	var repo faberv1alpha1.GitOpsRepository
	if err := sigsyaml.UnmarshalStrict(raw, &repo); err != nil {
		return nil, fmt.Errorf("eval: unmarshal GitOpsRepository %q: %w", path, err)
	}
	if repo.Kind != "" && repo.Kind != "GitOpsRepository" {
		return nil, fmt.Errorf("eval: %q has kind %q, want GitOpsRepository", path, repo.Kind)
	}
	return &repo, nil
}

// ResolveRelativePath resolves a path referenced inside a fixture file against
// the fixture's parent directory first, falling back to the current working directory.
func ResolveRelativePath(sourceFile, target string) string {
	trimmed := strings.TrimSpace(target)
	if trimmed == "" || filepath.IsAbs(trimmed) {
		return trimmed
	}
	if sourceFile != "" {
		candidate := filepath.Clean(filepath.Join(filepath.Dir(sourceFile), trimmed))
		if _, err := os.Stat(candidate); err == nil {
			return candidate
		}
	}
	return filepath.Clean(trimmed)
}

func isFixtureFile(path string) bool {
	ext := strings.ToLower(filepath.Ext(path))
	return ext == ".yaml" || ext == ".yml" || ext == ".json"
}
