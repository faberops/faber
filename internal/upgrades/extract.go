package upgrades

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
)

const defaultMaxScanFileBytes int64 = 2 * 1024 * 1024

var defaultIgnoreDirs = map[string]bool{
	".git":         true,
	".worktrees":   true,
	"node_modules": true,
	"vendor":       true,
	"dist":         true,
	"bin":          true,
}

// ScanDir walks root on disk and deterministically extracts all pinned dependencies
// enabled by opts.Managers.
func ScanDir(ctx context.Context, root string, opts ScanOptions) (deps []Dependency, err error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	maxBytes := opts.MaxFileBytes
	if maxBytes <= 0 {
		maxBytes = defaultMaxScanFileBytes
	}
	ignored := make(map[string]bool, len(defaultIgnoreDirs)+len(opts.IgnoreDirs))
	for k, v := range defaultIgnoreDirs {
		ignored[k] = v
	}
	for _, d := range opts.IgnoreDirs {
		if trimmed := strings.TrimSpace(d); trimmed != "" {
			ignored[trimmed] = true
		}
	}

	rootDir, err := os.OpenRoot(root)
	if err != nil {
		return nil, fmt.Errorf("upgrades: open root %s: %w", root, err)
	}
	defer func() {
		err = errors.Join(err, rootDir.Close())
	}()

	files := make(map[string][]byte)
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if d.IsDir() {
			if path != root && ignored[d.Name()] {
				return filepath.SkipDir
			}
			return nil
		}
		// Skip symlinks to keep scanning deterministic and fail-closed against traversal.
		if d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if info.Size() <= 0 || info.Size() > maxBytes {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if !isCandidateFile(rel) {
			return nil
		}
		data, err := rootDir.ReadFile(rel)
		if err != nil {
			return fmt.Errorf("upgrades: read %s: %w", rel, err)
		}
		files[rel] = data
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("upgrades: walk %s: %w", root, err)
	}
	return ScanFiles(files, opts)
}

// ExtractRepository runs all enabled deterministic dependency extractors over a
// repository file map keyed by slash-normalized repository-relative paths.
func ExtractRepository(files map[string][]byte, opts ScanOptions) ([]Dependency, error) {
	return ScanFiles(files, opts)
}

// ScanFiles runs all enabled deterministic extractors over an in-memory file map
// keyed by slash-normalized repository-relative paths.
func ScanFiles(files map[string][]byte, opts ScanOptions) ([]Dependency, error) {
	enabled := makeManagerSet(opts.Managers)
	paths := make([]string, 0, len(files))
	for p := range files {
		paths = append(paths, filepath.ToSlash(p))
	}
	sort.Strings(paths)

	// Pass 1: collect Flux HelmRepository/OCIRepository registries, OCIRepository consumer links,
	// and per-directory deployed env/config keys from YAML files.
	idx := newRepoIndex()
	for _, p := range paths {
		if isYAMLFile(p) {
			idx.indexYAMLFile(p, files[p])
		}
	}

	var deps []Dependency
	for _, p := range paths {
		data := files[p]
		if len(data) == 0 {
			continue
		}

		if isYAMLFile(p) {
			yamlDeps := extractYAMLFile(p, data, idx, enabled)
			deps = append(deps, yamlDeps...)
		}
		if enabled[faberv1beta1.DependencyManagerDockerfile] && isDockerfile(p) {
			deps = append(deps, extractDockerfile(p, data)...)
		}
		if enabled[faberv1beta1.DependencyManagerGitHubActions] && isGitHubWorkflowOrAction(p) {
			deps = append(deps, extractGitHubActions(p, data)...)
		}
		if enabled[faberv1beta1.DependencyManagerMise] && isMiseFile(p) {
			deps = append(deps, extractMiseFile(p, data)...)
		}
		if enabled[faberv1beta1.DependencyManagerAqua] && isAquaFile(p) {
			deps = append(deps, extractAquaFile(p, data)...)
		}
		if enabled[faberv1beta1.DependencyManagerGoMod] && isGoModFile(p) {
			deps = append(deps, extractGoMod(p, data)...)
		}
		if enabled[faberv1beta1.DependencyManagerNPM] && isPackageJSONFile(p) {
			deps = append(deps, extractPackageJSON(p, data)...)
		}
		if enabled[faberv1beta1.DependencyManagerInlineAnnotations] || enabled[faberv1beta1.DependencyManagerGrafanaDashboard] || enabled[faberv1beta1.DependencyManagerTalos] {
			annDeps := extractInlineAnnotations(p, data, enabled)
			deps = append(deps, annDeps...)
		}
	}

	// Enrich dependencies with canonical datasources, shared OCIRepository consumer lists,
	// and directory-level env keys.
	for i := range deps {
		deps[i].Datasource = NormalizeDatasource(deps[i].Datasource)
		if deps[i].Manager == faberv1beta1.DependencyManagerFluxOCI && deps[i].SharedSourceRef != "" {
			if consumers := idx.ociConsumers[deps[i].SharedSourceRef]; len(consumers) > 0 {
				deps[i].AffectedReleases = uniqueSortedStrings(consumers)
			}
		}
		dir := filepath.ToSlash(filepath.Dir(deps[i].File))
		if dirKeys := idx.dirEnvKeys[dir]; len(dirKeys) > 0 {
			deps[i].DeployedEnvKeys = uniqueSortedStrings(append(deps[i].DeployedEnvKeys, dirKeys...))
		}
	}

	deps = dedupeDependencies(deps)
	sort.Slice(deps, func(i, j int) bool {
		if deps[i].File != deps[j].File {
			return deps[i].File < deps[j].File
		}
		if deps[i].Line != deps[j].Line {
			return deps[i].Line < deps[j].Line
		}
		if deps[i].PackageName != deps[j].PackageName {
			return deps[i].PackageName < deps[j].PackageName
		}
		return deps[i].Manager < deps[j].Manager
	})
	return deps, nil
}

func makeManagerSet(managers []faberv1beta1.DependencyManager) map[faberv1beta1.DependencyManager]bool {
	set := make(map[faberv1beta1.DependencyManager]bool)
	if len(managers) == 0 {
		for _, m := range faberv1beta1.AllDependencyManagers() {
			set[m] = true
		}
		return set
	}
	for _, m := range managers {
		set[m] = true
	}
	return set
}

func isCandidateFile(rel string) bool {
	return isYAMLFile(rel) ||
		isDockerfile(rel) ||
		isMiseFile(rel) ||
		isAnnotationScannableFile(rel) || isGoModFile(rel) || isPackageJSONFile(rel)
}

func isGoModFile(rel string) bool { return filepath.Base(rel) == "go.mod" }

func isPackageJSONFile(rel string) bool { return filepath.Base(rel) == "package.json" }

func isYAMLFile(rel string) bool {
	lower := strings.ToLower(rel)
	return strings.HasSuffix(lower, ".yaml") || strings.HasSuffix(lower, ".yml")
}

func isDockerfile(rel string) bool {
	base := filepath.Base(rel)
	lower := strings.ToLower(base)
	return lower == "dockerfile" || strings.HasPrefix(lower, "dockerfile.") || strings.HasSuffix(lower, ".dockerfile")
}

func isGitHubWorkflowOrAction(rel string) bool {
	slash := filepath.ToSlash(rel)
	if strings.HasPrefix(slash, ".github/workflows/") && isYAMLFile(slash) {
		return true
	}
	if strings.HasPrefix(slash, ".github/actions/") && (strings.HasSuffix(slash, "/action.yaml") || strings.HasSuffix(slash, "/action.yml")) {
		return true
	}
	return false
}

func isMiseFile(rel string) bool {
	base := filepath.Base(rel)
	slash := filepath.ToSlash(rel)
	return base == ".mise.toml" || base == "mise.toml" || strings.HasSuffix(slash, "/.config/mise/config.toml") || slash == ".config/mise/config.toml"
}

func isAquaFile(rel string) bool {
	base := strings.ToLower(filepath.Base(rel))
	slash := strings.ToLower(filepath.ToSlash(rel))
	return base == "aqua.yaml" || base == "aqua.yml" || base == ".aqua.yaml" || base == ".aqua.yml" ||
		(strings.Contains(slash, "/aqua/") && isYAMLFile(slash)) ||
		(strings.HasPrefix(slash, "aqua/") && isYAMLFile(slash))
}

func isChartYAML(rel string) bool {
	return strings.EqualFold(filepath.Base(rel), "Chart.yaml")
}

func isAnnotationScannableFile(rel string) bool {
	lower := strings.ToLower(rel)
	for _, ext := range []string{".yaml", ".yml", ".toml", ".sh", ".bash", ".env", ".json5", ".tf", ".hcl"} {
		if strings.HasSuffix(lower, ext) {
			return true
		}
	}
	base := strings.ToLower(filepath.Base(rel))
	return base == "makefile" || strings.HasPrefix(base, "dockerfile")
}

func dedupeDependencies(in []Dependency) []Dependency {
	seen := make(map[string]struct{}, len(in))
	out := make([]Dependency, 0, len(in))
	for _, d := range in {
		key := fmt.Sprintf("%s|%d|%d|%d|%s|%s",
			d.File, d.VersionSpan.StartOffset, d.VersionSpan.EndOffset, d.Line, d.PackageName, d.CurrentValue)
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, d)
	}
	return out
}

func uniqueSortedStrings(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	out := make([]string, 0, len(in))
	for _, s := range in {
		if trimmed := strings.TrimSpace(s); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	sort.Strings(out)
	return slices.Compact(out)
}

// lineIndex converts 1-based line numbers into byte offsets inside a file.
type lineIndex struct {
	data    []byte
	offsets []int // offsets[i] is byte offset of 1-based line (i+1)
}

func newLineIndex(data []byte) *lineIndex {
	offsets := []int{0}
	for i, b := range data {
		if b == '\n' {
			offsets = append(offsets, i+1)
		}
	}
	return &lineIndex{data: data, offsets: offsets}
}

func (li *lineIndex) lineStart(line int) int {
	if line < 1 || line > len(li.offsets) {
		return -1
	}
	return li.offsets[line-1]
}

func (li *lineIndex) lineEnd(line int) int {
	if line < 1 || line > len(li.offsets) {
		return -1
	}
	if line < len(li.offsets) {
		return li.offsets[line]
	}
	return len(li.data)
}

func (li *lineIndex) lineBytes(line int) []byte {
	start := li.lineStart(line)
	end := li.lineEnd(line)
	if start < 0 || end < start {
		return nil
	}
	return li.data[start:end]
}

// findTokenSpan locates needle on 1-based line (starting at optional 1-based col hint)
// and returns an exact Span verified against li.data.
func (li *lineIndex) findTokenSpan(line, colHint int, needle string) (Span, bool) {
	if needle == "" {
		return Span{}, false
	}
	start := li.lineStart(line)
	end := li.lineEnd(line)
	if start < 0 || end <= start {
		return Span{}, false
	}
	lineText := string(li.data[start:end])
	searchFrom := 0
	if colHint > 1 && colHint-1 < len(lineText) {
		searchFrom = colHint - 1
	}
	relIdx := strings.Index(lineText[searchFrom:], needle)
	if relIdx >= 0 {
		absStart := start + searchFrom + relIdx
		return Span{
			Line:        line,
			StartOffset: absStart,
			EndOffset:   absStart + len(needle),
			MatchText:   needle,
		}, true
	}
	// Fallback: search the full line if colHint pointed inside quotes or punctuation.
	relIdx = strings.Index(lineText, needle)
	if relIdx >= 0 {
		absStart := start + relIdx
		return Span{
			Line:        line,
			StartOffset: absStart,
			EndOffset:   absStart + len(needle),
			MatchText:   needle,
		}, true
	}
	return Span{}, false
}
