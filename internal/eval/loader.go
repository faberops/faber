package eval

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"go.yaml.in/yaml/v3"
	sigsyaml "sigs.k8s.io/yaml"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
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

// LoadPlaybookAndAutomation reads a single or multi-document v1beta1 YAML/JSON file
// containing a Playbook, an Automation, or both.
func LoadPlaybookAndAutomation(path string) (*faberv1beta1.Playbook, *faberv1beta1.Automation, error) {
	raw, err := os.ReadFile(path) // #nosec G304 -- operator-supplied manifest path
	if err != nil {
		return nil, nil, fmt.Errorf("eval: read manifest %q: %w", path, err)
	}
	docs, err := splitYAMLDocuments(raw)
	if err != nil {
		return nil, nil, fmt.Errorf("eval: split YAML %q: %w", path, err)
	}
	var (
		pb   *faberv1beta1.Playbook
		auto *faberv1beta1.Automation
	)
	for _, doc := range docs {
		var meta struct {
			Kind string `json:"kind"`
		}
		if err := sigsyaml.Unmarshal(doc, &meta); err != nil {
			return nil, nil, fmt.Errorf("eval: inspect kind in %q: %w", path, err)
		}
		switch meta.Kind {
		case "Playbook":
			var p faberv1beta1.Playbook
			if err := sigsyaml.UnmarshalStrict(doc, &p); err != nil {
				return nil, nil, fmt.Errorf("eval: unmarshal Playbook %q: %w", path, err)
			}
			pb = &p
		case "Automation":
			var a faberv1beta1.Automation
			if err := sigsyaml.UnmarshalStrict(doc, &a); err != nil {
				return nil, nil, fmt.Errorf("eval: unmarshal Automation %q: %w", path, err)
			}
			auto = &a
		}
	}
	if pb == nil && auto == nil {
		return nil, nil, fmt.Errorf("eval: %q contains neither Playbook nor Automation", path)
	}
	return pb, auto, nil
}

// LoadPlaybook reads and strictly unmarshals a Playbook YAML or JSON file.
func LoadPlaybook(path string) (*faberv1beta1.Playbook, error) {
	pb, _, err := LoadPlaybookAndAutomation(path)
	if err != nil {
		return nil, err
	}
	if pb == nil {
		return nil, fmt.Errorf("eval: %q does not contain a Playbook", path)
	}
	if strings.TrimSpace(pb.Name) == "" {
		return nil, fmt.Errorf("eval: playbook %q is missing metadata.name", path)
	}
	return pb, nil
}

// LoadRepository reads and strictly unmarshals a Repository YAML or JSON file.
func LoadRepository(path string) (*faberv1beta1.Repository, error) {
	raw, err := os.ReadFile(path) // #nosec G304 -- operator-supplied repository file path
	if err != nil {
		return nil, fmt.Errorf("eval: read repository %q: %w", path, err)
	}
	var repo faberv1beta1.Repository
	if err := sigsyaml.UnmarshalStrict(raw, &repo); err != nil {
		return nil, fmt.Errorf("eval: unmarshal Repository %q: %w", path, err)
	}
	if repo.Kind != "" && repo.Kind != "Repository" {
		return nil, fmt.Errorf("eval: %q has kind %q, want Repository", path, repo.Kind)
	}
	return &repo, nil
}

// LoadConnector reads and strictly unmarshals a Connector YAML or JSON file.
func LoadConnector(path string) (*faberv1beta1.Connector, error) {
	raw, err := os.ReadFile(path) // #nosec G304 -- operator-supplied connector file path
	if err != nil {
		return nil, fmt.Errorf("eval: read connector %q: %w", path, err)
	}
	var conn faberv1beta1.Connector
	if err := sigsyaml.UnmarshalStrict(raw, &conn); err != nil {
		return nil, fmt.Errorf("eval: unmarshal Connector %q: %w", path, err)
	}
	if conn.Kind != "" && conn.Kind != "Connector" {
		return nil, fmt.Errorf("eval: %q has kind %q, want Connector", path, conn.Kind)
	}
	return &conn, nil
}

// LoadTrustPolicy reads and strictly unmarshals a TrustPolicy YAML or JSON file.
func LoadTrustPolicy(path string) (*faberv1beta1.TrustPolicy, error) {
	raw, err := os.ReadFile(path) // #nosec G304 -- operator-supplied trust policy file path
	if err != nil {
		return nil, fmt.Errorf("eval: read trust policy %q: %w", path, err)
	}
	var tp faberv1beta1.TrustPolicy
	if err := sigsyaml.UnmarshalStrict(raw, &tp); err != nil {
		return nil, fmt.Errorf("eval: unmarshal TrustPolicy %q: %w", path, err)
	}
	if tp.Kind != "" && tp.Kind != "TrustPolicy" {
		return nil, fmt.Errorf("eval: %q has kind %q, want TrustPolicy", path, tp.Kind)
	}
	return &tp, nil
}

func discoverSiblingResources(dirs ...string) (map[string]*faberv1beta1.Connector, map[string]*faberv1beta1.Playbook) {
	connectors := make(map[string]*faberv1beta1.Connector)
	playbooks := make(map[string]*faberv1beta1.Playbook)
	visited := make(map[string]struct{})
	for _, dir := range dirs {
		clean := filepath.Clean(strings.TrimSpace(dir))
		if clean == "" || clean == "." {
			continue
		}
		if _, seen := visited[clean]; seen {
			continue
		}
		visited[clean] = struct{}{}
		entries, err := os.ReadDir(clean)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			if entry.IsDir() || !isFixtureFile(entry.Name()) {
				continue
			}
			fullPath := filepath.Join(clean, entry.Name())
			raw, readErr := os.ReadFile(fullPath) // #nosec G304 -- sibling manifest discovery in fixture directory
			if readErr != nil {
				continue
			}
			docs, splitErr := splitYAMLDocuments(raw)
			if splitErr != nil {
				continue
			}
			for _, doc := range docs {
				var metaProbe struct {
					Kind string `json:"kind"`
				}
				if unmarshalErr := sigsyaml.Unmarshal(doc, &metaProbe); unmarshalErr != nil {
					continue
				}
				switch metaProbe.Kind {
				case "Connector":
					var conn faberv1beta1.Connector
					if err := sigsyaml.UnmarshalStrict(doc, &conn); err == nil && conn.Name != "" {
						connectors[conn.Name] = &conn
					}
				case "Playbook":
					var pb faberv1beta1.Playbook
					if err := sigsyaml.UnmarshalStrict(doc, &pb); err == nil && pb.Name != "" {
						playbooks[pb.Name] = &pb
					}
				}
			}
		}
	}
	return connectors, playbooks
}

func splitYAMLDocuments(raw []byte) ([][]byte, error) {
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	var docs [][]byte
	for {
		var node yaml.Node
		err := dec.Decode(&node)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		if node.Kind == 0 {
			continue
		}
		b, err := yaml.Marshal(&node)
		if err != nil {
			return nil, err
		}
		if len(bytes.TrimSpace(b)) > 0 {
			docs = append(docs, b)
		}
	}
	return docs, nil
}

// ResolveRelativePath resolves a path referenced inside a fixture file against
// the fixture's parent directory first, falling back to the current working directory.
func ResolveRelativePath(sourceFile, target string) string {
	trimmed := strings.TrimSpace(target)
	if trimmed == "" || filepath.IsAbs(trimmed) {
		return trimmed
	}
	if sourceFile != "" {
		cand := filepath.Join(filepath.Dir(sourceFile), trimmed)
		if _, err := os.Stat(cand); err == nil {
			return cand
		}
	}
	return trimmed
}

func isFixtureFile(path string) bool {
	ext := strings.ToLower(filepath.Ext(path))
	return ext == ".yaml" || ext == ".yml" || ext == ".json"
}
