package docgen

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"go.yaml.in/yaml/v3"
)

// ChartVersionInfo holds the chart version and container appVersion read from
// charts/faber/Chart.yaml.
type ChartVersionInfo struct {
	Version    string
	AppVersion string
}

var (
	semverPatternRE     = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+(?:-[0-9A-Za-z.-]+)?$`)
	chartTopVersionRE   = regexp.MustCompile(`(?m)^version:\s*.*$`)
	chartTopAppVerRE    = regexp.MustCompile(`(?m)^appVersion:\s*.*$`)
	faberImageRepoRE    = regexp.MustCompile(`^\s*repository:\s*ghcr\.io/faberops/faber(?:-[a-z0-9-]+)?\s*$`)
	yamlImageTagLineRE  = regexp.MustCompile(`^(\s*tag:\s*["']?)(v?[0-9]+\.[0-9]+\.[0-9]+(?:-[0-9A-Za-z.-]+)?)(["']?\s*)$`)
	faberImageRefTagRE  = regexp.MustCompile(`(ghcr\.io/faberops/faber(?:-[a-z0-9-]+)?:)(v[0-9]+\.[0-9]+\.[0-9]+(?:-[0-9A-Za-z.-]+)?)`)
	versionFlagAssignRE = regexp.MustCompile(`(--version(?:=|\s+))(v?)([0-9]+\.[0-9]+\.[0-9]+(?:-[0-9A-Za-z.-]+)?)`)
)

// firstPartyImageRE splits a Faber or Proba image ref into the image name and
// everything after it (tag and digest).
var firstPartyImageRE = regexp.MustCompile(`^(ghcr\.io/faberops/(?:faber(?:-[a-z0-9-]+)?|proba))([:@].*)?$`)

// composeRelativePath is the Docker Compose file whose Faber and Proba image
// tags are version pins like the ones in the docs.
const composeRelativePath = "deploy/docker/docker-compose.yml"

// ReadChartVersion reads the authoritative chart version and appVersion from Chart.yaml.
func ReadChartVersion(chartYAMLPath string) (ChartVersionInfo, error) {
	rawChart, err := os.ReadFile(chartYAMLPath) // #nosec G304 -- repo-controlled Chart.yaml path
	if err != nil {
		return ChartVersionInfo{}, fmt.Errorf("read %s: %w", chartYAMLPath, err)
	}
	var chartMeta struct {
		Version    string `yaml:"version"`
		AppVersion string `yaml:"appVersion"`
	}
	if err := yaml.Unmarshal(rawChart, &chartMeta); err != nil {
		return ChartVersionInfo{}, fmt.Errorf("parse %s: %w", chartYAMLPath, err)
	}
	version := strings.TrimSpace(chartMeta.Version)
	if version == "" {
		return ChartVersionInfo{}, fmt.Errorf("empty .version in %s", chartYAMLPath)
	}
	appVersion := strings.TrimSpace(chartMeta.AppVersion)
	if appVersion == "" {
		appVersion = "v" + strings.TrimPrefix(version, "v")
	}
	return ChartVersionInfo{
		Version:    version,
		AppVersion: appVersion,
	}, nil
}

// BumpChartVersion updates top-level version and appVersion in charts/faber/Chart.yaml
// while preserving comments, key ordering, and dependency versions.
func BumpChartVersion(chartYAMLPath, rawVersion string) (info ChartVersionInfo, retErr error) {
	clean := strings.TrimPrefix(strings.TrimSpace(rawVersion), "v")
	if !semverPatternRE.MatchString(clean) {
		return ChartVersionInfo{}, fmt.Errorf("invalid semver %q (expected X.Y.Z)", rawVersion)
	}
	appVer := "v" + clean

	raw, err := os.ReadFile(chartYAMLPath) // #nosec G304 -- repo-controlled Chart.yaml path
	if err != nil {
		return ChartVersionInfo{}, fmt.Errorf("read %s: %w", chartYAMLPath, err)
	}
	text := string(raw)
	if !chartTopVersionRE.MatchString(text) {
		return ChartVersionInfo{}, fmt.Errorf("top-level version field not found in %s", chartYAMLPath)
	}
	if !chartTopAppVerRE.MatchString(text) {
		return ChartVersionInfo{}, fmt.Errorf("top-level appVersion field not found in %s", chartYAMLPath)
	}

	updated := chartTopVersionRE.ReplaceAllString(text, "version: "+clean)
	updated = chartTopAppVerRE.ReplaceAllString(updated, fmt.Sprintf("appVersion: %q", appVer))

	if updated != text {
		cleanChart := filepath.Clean(chartYAMLPath)
		root, openErr := os.OpenRoot(filepath.Dir(cleanChart))
		if openErr != nil {
			return ChartVersionInfo{}, fmt.Errorf("open dir for %s: %w", cleanChart, openErr)
		}
		defer func() {
			if closeErr := root.Close(); closeErr != nil && retErr == nil {
				retErr = fmt.Errorf("close dir for %s: %w", cleanChart, closeErr)
			}
		}()
		if err := root.WriteFile(filepath.Base(cleanChart), []byte(updated), 0o600); err != nil {
			return ChartVersionInfo{}, fmt.Errorf("write %s: %w", cleanChart, err)
		}
	}
	return ChartVersionInfo{
		Version:    clean,
		AppVersion: appVer,
	}, nil
}

// SyncVersions updates all Faber Helm chart --version flags, Faber container
// image tag lines, and ghcr.io/faberops/faber*:vX.Y.Z image refs across
// README.md and docs/**/*.md, and the ghcr.io/faberops/faber* and
// ghcr.io/faberops/proba image refs in deploy/docker/docker-compose.yml, to
// match charts/faber/Chart.yaml.
// It returns the repo-relative paths of files that were modified.
func SyncVersions(repoRoot string) (changed []string, retErr error) {
	chartPath := filepath.Join(repoRoot, "charts", "faber", "Chart.yaml")
	info, err := ReadChartVersion(chartPath)
	if err != nil {
		return nil, fmt.Errorf("sync versions: %w", err)
	}

	mdFiles, err := DiscoverMarkdownFiles(repoRoot)
	if err != nil {
		return nil, fmt.Errorf("sync versions: %w", err)
	}

	root, err := os.OpenRoot(filepath.Clean(repoRoot))
	if err != nil {
		return nil, fmt.Errorf("sync versions: open root %s: %w", repoRoot, err)
	}
	defer func() {
		if closeErr := root.Close(); closeErr != nil && retErr == nil {
			retErr = fmt.Errorf("sync versions: close root %s: %w", repoRoot, closeErr)
		}
	}()

	for _, path := range mdFiles {
		rel := relPath(repoRoot, path)
		raw, readErr := root.ReadFile(rel)
		if readErr != nil {
			return nil, fmt.Errorf("sync versions: read %s: %w", rel, readErr)
		}
		orig := string(raw)
		updated := syncMarkdownVersions(orig, info)
		if updated == orig {
			continue
		}
		if writeErr := root.WriteFile(rel, []byte(updated), 0o600); writeErr != nil {
			return nil, fmt.Errorf("sync versions: write %s: %w", rel, writeErr)
		}
		changed = append(changed, rel)
	}

	composeChanged, err := syncComposeImageRefs(root, info)
	if err != nil {
		return nil, fmt.Errorf("sync versions: %w", err)
	}
	if composeChanged {
		changed = append(changed, composeRelativePath)
	}
	return changed, nil
}

// syncComposeImageRefs rewrites the Faber and Proba service images in
// deploy/docker/docker-compose.yml. A repository without that file is left alone.
func syncComposeImageRefs(root *os.Root, info ChartVersionInfo) (bool, error) {
	raw, err := root.ReadFile(composeRelativePath)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, fmt.Errorf("read %s: %w", composeRelativePath, err)
	}
	images, err := composeImages(raw)
	if err != nil {
		return false, fmt.Errorf("parse %s: %w", composeRelativePath, err)
	}
	// Rewrite from the end of the file so earlier positions stay valid.
	sort.Slice(images, func(i, j int) bool {
		a, b := images[i].node, images[j].node
		return a.Line > b.Line || (a.Line == b.Line && a.Column > b.Column)
	})
	lines := strings.Split(string(raw), "\n")
	for _, img := range images {
		want := img.name + ":" + info.AppVersion
		if img.node.Value == want {
			continue
		}
		line, err := replaceScalar(lines[img.node.Line-1], img.node, want)
		if err != nil {
			return false, fmt.Errorf("%s:%d: %w", composeRelativePath, img.node.Line, err)
		}
		lines[img.node.Line-1] = line
	}
	updated := strings.Join(lines, "\n")
	if updated == string(raw) {
		return false, nil
	}
	if err := root.WriteFile(composeRelativePath, []byte(updated), 0o600); err != nil {
		return false, fmt.Errorf("write %s: %w", composeRelativePath, err)
	}
	return true, nil
}

// composeImage is the image field of a Compose service that names a Faber or
// Proba image.
type composeImage struct {
	node *yaml.Node // scalar holding the image ref
	name string     // image name without tag or digest
	ref  string     // tag and digest after the name, empty when absent
}

// composeImages returns the Faber and Proba images of the services in a
// Compose file. Only services.<name>.image counts, including values reached
// through YAML anchors and merge keys; other text such as scripts is ignored.
func composeImages(raw []byte) ([]composeImage, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return nil, err
	}
	if len(doc.Content) == 0 {
		return nil, nil
	}
	services := yamlMappingValue(yamlResolve(doc.Content[0]), "services")
	if services == nil || services.Kind != yaml.MappingNode {
		return nil, nil
	}
	seen := map[*yaml.Node]bool{}
	var images []composeImage
	for i := 1; i < len(services.Content); i += 2 {
		node := composeServiceImage(yamlResolve(services.Content[i]), 0)
		if node == nil || node.Kind != yaml.ScalarNode || seen[node] {
			continue
		}
		seen[node] = true
		if m := firstPartyImageRE.FindStringSubmatch(node.Value); m != nil {
			images = append(images, composeImage{node: node, name: m[1], ref: m[2]})
		}
	}
	return images, nil
}

// composeServiceImage returns the image value of a service mapping, following
// merge keys. An explicit image key wins over merged ones, like in Compose.
func composeServiceImage(service *yaml.Node, depth int) *yaml.Node {
	if service == nil || service.Kind != yaml.MappingNode || depth > 16 {
		return nil
	}
	if v := yamlMappingValue(service, "image"); v != nil {
		return yamlResolve(v)
	}
	for i := 0; i+1 < len(service.Content); i += 2 {
		if service.Content[i].ShortTag() != "!!merge" {
			continue
		}
		bases := []*yaml.Node{yamlResolve(service.Content[i+1])}
		if bases[0] != nil && bases[0].Kind == yaml.SequenceNode {
			bases = bases[0].Content
		}
		for _, base := range bases {
			if v := composeServiceImage(yamlResolve(base), depth+1); v != nil {
				return v
			}
		}
	}
	return nil
}

func yamlResolve(node *yaml.Node) *yaml.Node {
	for node != nil && node.Kind == yaml.AliasNode {
		node = node.Alias
	}
	return node
}

func yamlMappingValue(mapping *yaml.Node, key string) *yaml.Node {
	if mapping == nil || mapping.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(mapping.Content); i += 2 {
		if k := mapping.Content[i]; k.Kind == yaml.ScalarNode && k.Value == key && k.ShortTag() == "!!str" {
			return mapping.Content[i+1]
		}
	}
	return nil
}

// replaceScalar replaces the single-line plain or quoted scalar node in line
// with value, keeping its quotes and the rest of the line.
func replaceScalar(line string, node *yaml.Node, value string) (string, error) {
	runes := []rune(line)
	start := node.Column - 1
	switch node.Style {
	case 0:
	case yaml.SingleQuotedStyle, yaml.DoubleQuotedStyle:
		start++
	default:
		return "", fmt.Errorf("cannot rewrite image %q: use a plain or quoted value on one line", node.Value)
	}
	old := []rune(node.Value)
	end := start + len(old)
	if start < 0 || end > len(runes) || string(runes[start:end]) != node.Value {
		return "", fmt.Errorf("cannot rewrite image %q: use a plain or quoted value on one line", node.Value)
	}
	return string(runes[:start]) + value + string(runes[end:]), nil
}

func isCatalogVersionContext(lines []string, idx int) bool {
	if strings.Contains(lines[idx], "faberctl catalog") || strings.Contains(lines[idx], "ghcr.io/faberops/catalog") {
		return true
	}
	for back := 1; back <= 3 && idx-back >= 0; back++ {
		prev := strings.TrimSpace(lines[idx-back])
		if prev == "" || strings.HasPrefix(prev, "```") {
			break
		}
		if !strings.HasSuffix(prev, `\`) {
			break
		}
		if strings.Contains(prev, "faberctl catalog") || strings.Contains(prev, "ghcr.io/faberops/catalog") {
			return true
		}
	}
	return false
}

func syncMarkdownVersions(content string, info ChartVersionInfo) string {
	lines := strings.Split(content, "\n")
	for i := range lines {
		line := lines[i]
		if !isCatalogVersionContext(lines, i) {
			line = versionFlagAssignRE.ReplaceAllString(line, "${1}${2}"+info.Version)
		}
		if i > 0 && faberImageRepoRE.MatchString(lines[i-1]) {
			if m := yamlImageTagLineRE.FindStringSubmatch(line); m != nil {
				targetTag := info.AppVersion
				if !strings.HasPrefix(m[2], "v") {
					targetTag = strings.TrimPrefix(info.AppVersion, "v")
				}
				line = m[1] + targetTag + m[3]
			}
		}
		line = faberImageRefTagRE.ReplaceAllString(line, "${1}"+info.AppVersion)
		lines[i] = line
	}
	return strings.Join(lines, "\n")
}
