package docgen

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode"

	"go.yaml.in/yaml/v3"
)

var (
	versionFlagRE    = regexp.MustCompile(`--version(?:=|\s+)v?([0-9]+\.[0-9]+\.[0-9]+(?:-[0-9A-Za-z.-]+)?)`)
	markdownLinkRE   = regexp.MustCompile(`\[[^\]]*\]\(([^)]+)\)`)
	markdownHeading  = regexp.MustCompile(`^\s{0,3}(#{1,6})\s+(.+?)\s*#*\s*$`)
	urlRE            = regexp.MustCompile(`(?:https?|oci|mailto):[^\s)<>"]+`)
	htmlEntityRE     = regexp.MustCompile(`&(?:[A-Za-z][A-Za-z0-9]+|#[0-9]+|#x[0-9A-Fa-f]+);`)
	forbiddenNames   = []string{"Faberops", "FABEROPS", "faberopsctl"}
	stopValuesBlocks = map[string]bool{
		"agentSandbox.resources":                            true,
		"agentSandbox.podSecurityContext":                   true,
		"agentSandbox.containerSecurityContext":             true,
		"grafanaDashboard.grafanaOperator.instanceSelector": true,
	}
)

// DiscoverMarkdownFiles returns README.md and all markdown files under docs/ in
// deterministic sorted order.
func DiscoverMarkdownFiles(repoRoot string) ([]string, error) {
	var files []string
	readmePath := filepath.Join(repoRoot, "README.md")
	if _, err := os.Stat(readmePath); err == nil {
		files = append(files, readmePath)
	} else {
		return nil, fmt.Errorf("stat README.md: %w", err)
	}

	docsRoot := filepath.Join(repoRoot, "docs")
	err := filepath.WalkDir(docsRoot, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		if strings.HasSuffix(d.Name(), ".md") {
			files = append(files, path)
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("walk docs/: %w", err)
	}
	sort.Strings(files)
	return files, nil
}

// CheckAll runs Helm values parity, chart version parity (including the image refs
// in deploy/docker/docker-compose.yml), relative markdown link checks, and
// naming/prose hygiene checks across README.md and docs/**/*.md.
func CheckAll(repoRoot string) []string {
	mdFiles, err := DiscoverMarkdownFiles(repoRoot)
	if err != nil {
		return []string{err.Error()}
	}

	var issues []string
	issues = append(issues, CheckHelmValuesParity(
		filepath.Join(repoRoot, "charts", "faber", "values.yaml"),
		filepath.Join(repoRoot, "docs", "reference", "helm-values.md"),
	)...)
	issues = append(issues, CheckVersionParity(
		filepath.Join(repoRoot, "charts", "faber", "Chart.yaml"),
		repoRoot,
		mdFiles,
	)...)
	issues = append(issues, CheckRelativeLinks(repoRoot, mdFiles)...)
	issues = append(issues, CheckNamingAndProseHygiene(repoRoot, mdFiles)...)
	return issues
}

// CheckHelmValuesParity verifies that every configuration path in charts/faber/values.yaml
// (stopping at structured upstream agentSandbox blocks and free-form selector maps) is
// documented in docs/reference/helm-values.md.
func CheckHelmValuesParity(valuesPath, helmDocPath string) []string {
	rawValues, err := os.ReadFile(valuesPath) // #nosec G304 -- repo-controlled Helm values path
	if err != nil {
		return []string{fmt.Sprintf("helm-values parity: read %s: %v", valuesPath, err)}
	}
	rawDoc, err := os.ReadFile(helmDocPath) // #nosec G304 -- repo-controlled Helm doc path
	if err != nil {
		return []string{fmt.Sprintf("helm-values parity: read %s: %v", helmDocPath, err)}
	}

	var root yaml.Node
	if err := yaml.Unmarshal(rawValues, &root); err != nil {
		return []string{fmt.Sprintf("helm-values parity: parse %s: %v", valuesPath, err)}
	}

	var keyPaths []string
	if len(root.Content) > 0 {
		collectYAMLPaths(root.Content[0], "", &keyPaths)
	}
	sort.Strings(keyPaths)

	docText := string(rawDoc)
	var issues []string
	for _, key := range keyPaths {
		needle := "`" + key + "`"
		if !strings.Contains(docText, needle) {
			issues = append(issues, fmt.Sprintf("helm-values parity: key %q from charts/faber/values.yaml is missing from docs/reference/helm-values.md", key))
		}
	}
	return issues
}

func collectYAMLPaths(node *yaml.Node, prefix string, out *[]string) {
	if node == nil {
		return
	}
	if node.Kind == yaml.DocumentNode && len(node.Content) > 0 {
		collectYAMLPaths(node.Content[0], prefix, out)
		return
	}
	if prefix != "" && stopValuesBlocks[prefix] {
		*out = append(*out, prefix)
		return
	}
	if node.Kind == yaml.MappingNode {
		if len(node.Content) == 0 {
			if prefix != "" {
				*out = append(*out, prefix)
			}
			return
		}
		for i := 0; i+1 < len(node.Content); i += 2 {
			k := node.Content[i].Value
			v := node.Content[i+1]
			next := k
			if prefix != "" {
				next = prefix + "." + k
			}
			collectYAMLPaths(v, next, out)
		}
		return
	}
	if prefix != "" {
		*out = append(*out, prefix)
	}
}

// CheckVersionParity verifies that every Faber Helm chart --version flag, Faber
// image tag line, and ghcr.io/faberops/faber*:vX.Y.Z reference across mdFiles
// matches the version and appVersion declared in charts/faber/Chart.yaml. It
// also checks the Faber and Proba image refs in deploy/docker/docker-compose.yml.
func CheckVersionParity(chartYAMLPath, repoRoot string, mdFiles []string) []string {
	info, err := ReadChartVersion(chartYAMLPath)
	if err != nil {
		return []string{fmt.Sprintf("version parity: %v", err)}
	}
	expected := info.Version
	expectedApp := info.AppVersion

	var issues []string
	for _, path := range mdFiles {
		raw, readErr := os.ReadFile(path) // #nosec G304 -- repo-controlled markdown file path
		if readErr != nil {
			issues = append(issues, fmt.Sprintf("version parity: read %s: %v", relPath(repoRoot, path), readErr))
			continue
		}
		lines := strings.Split(string(raw), "\n")
		for idx, line := range lines {
			if !isCatalogVersionContext(lines, idx) {
				matches := versionFlagRE.FindAllStringSubmatch(line, -1)
				for _, m := range matches {
					if m[1] != expected {
						issues = append(issues, fmt.Sprintf("version parity: %s:%d has --version %s, expected %s (from charts/faber/Chart.yaml)",
							relPath(repoRoot, path), idx+1, m[1], expected))
					}
				}
			}
			if idx > 0 && faberImageRepoRE.MatchString(lines[idx-1]) {
				if m := yamlImageTagLineRE.FindStringSubmatch(line); m != nil {
					wantTag := expectedApp
					if !strings.HasPrefix(m[2], "v") {
						wantTag = strings.TrimPrefix(expectedApp, "v")
					}
					if m[2] != wantTag {
						issues = append(issues, fmt.Sprintf("version parity: %s:%d has image tag %s, expected %s (from charts/faber/Chart.yaml)",
							relPath(repoRoot, path), idx+1, m[2], wantTag))
					}
				}
			}
			for _, m := range faberImageRefTagRE.FindAllStringSubmatch(line, -1) {
				if m[2] != expectedApp {
					issues = append(issues, fmt.Sprintf("version parity: %s:%d has image ref tag %s, expected %s (from charts/faber/Chart.yaml)",
						relPath(repoRoot, path), idx+1, m[2], expectedApp))
				}
			}
		}
	}
	issues = append(issues, composeVersionParity(repoRoot, expectedApp)...)
	return issues
}

// composeVersionParity checks that every Faber and Proba service image in
// deploy/docker/docker-compose.yml is tagged exactly with the chart appVersion,
// with no digest. A repository without that file passes.
func composeVersionParity(repoRoot, expectedApp string) []string {
	raw, err := os.ReadFile(filepath.Join(repoRoot, composeRelativePath)) // #nosec G304 -- repo-controlled Compose file path
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return []string{fmt.Sprintf("version parity: read %s: %v", composeRelativePath, err)}
	}
	images, err := composeImages(raw)
	if err != nil {
		return []string{fmt.Sprintf("version parity: parse %s: %v", composeRelativePath, err)}
	}
	var issues []string
	for _, img := range images {
		if img.ref == ":"+expectedApp {
			continue
		}
		got := strings.TrimPrefix(img.ref, ":")
		if got == "" {
			got = "(none)"
		}
		issues = append(issues, fmt.Sprintf("version parity: %s:%d has image ref tag %s, expected %s (from charts/faber/Chart.yaml)",
			composeRelativePath, img.node.Line, got, expectedApp))
	}
	return issues
}

// CheckRelativeLinks verifies that every relative markdown link across mdFiles resolves
// to an existing file and, when an anchor fragment is present on a markdown target,
// that the heading anchor exists in the target document.
func CheckRelativeLinks(repoRoot string, mdFiles []string) []string {
	headingCache := map[string]map[string]bool{}
	loadHeadings := func(targetFile string) (map[string]bool, error) {
		if cached, ok := headingCache[targetFile]; ok {
			return cached, nil
		}
		raw, err := os.ReadFile(targetFile) // #nosec G304 -- validated relative markdown file path
		if err != nil {
			return nil, err
		}
		slugs := extractMarkdownHeadingSlugs(string(raw))
		headingCache[targetFile] = slugs
		return slugs, nil
	}

	var issues []string
	for _, path := range mdFiles {
		raw, err := os.ReadFile(path) // #nosec G304 -- repo-controlled markdown file path
		if err != nil {
			issues = append(issues, fmt.Sprintf("link check: read %s: %v", relPath(repoRoot, path), err))
			continue
		}
		var fsState fenceState
		lines := strings.Split(string(raw), "\n")
		for idx, line := range lines {
			if fsState.Update(line) {
				continue
			}
			cleaned := stripInlineCode(line)
			matches := markdownLinkRE.FindAllStringSubmatch(cleaned, -1)
			for _, m := range matches {
				target := strings.TrimSpace(m[1])
				if target == "" {
					continue
				}
				// Strip optional markdown link title after whitespace.
				if sp := strings.IndexAny(target, " \t"); sp >= 0 {
					target = target[:sp]
				}
				target = strings.Trim(target, "<>")
				if isExternalLink(target) {
					continue
				}

				filePart, anchorPart, hasAnchor := strings.Cut(target, "#")
				// Strip optional query string from file path.
				if q := strings.IndexByte(filePart, '?'); q >= 0 {
					filePart = filePart[:q]
				}

				targetPath := path
				if filePart != "" {
					if strings.HasPrefix(filePart, "/") {
						targetPath = filepath.Join(repoRoot, strings.TrimPrefix(filePart, "/"))
					} else {
						targetPath = filepath.Clean(filepath.Join(filepath.Dir(path), filePart))
					}
					if _, statErr := os.Stat(targetPath); statErr != nil {
						issues = append(issues, fmt.Sprintf("link check: %s:%d broken relative link %q (resolved to %s)",
							relPath(repoRoot, path), idx+1, target, relPath(repoRoot, targetPath)))
						continue
					}
				}

				if hasAnchor && anchorPart != "" && strings.HasSuffix(strings.ToLower(targetPath), ".md") {
					slugs, loadErr := loadHeadings(targetPath)
					if loadErr != nil {
						issues = append(issues, fmt.Sprintf("link check: %s:%d read anchor target %s: %v",
							relPath(repoRoot, path), idx+1, relPath(repoRoot, targetPath), loadErr))
						continue
					}
					if !slugs[strings.ToLower(anchorPart)] {
						issues = append(issues, fmt.Sprintf("link check: %s:%d broken anchor %q in %s",
							relPath(repoRoot, path), idx+1, "#"+anchorPart, relPath(repoRoot, targetPath)))
					}
				}
			}
		}
	}
	return issues
}

// CheckNamingAndProseHygiene enforces Option B naming ("Faber by FaberOps") and prose
// punctuation rules (no em/en dashes, no ellipses, no semicolons) across mdFiles.
func CheckNamingAndProseHygiene(repoRoot string, mdFiles []string) []string {
	var issues []string
	for _, path := range mdFiles {
		raw, err := os.ReadFile(path) // #nosec G304 -- repo-controlled markdown file path
		if err != nil {
			issues = append(issues, fmt.Sprintf("hygiene check: read %s: %v", relPath(repoRoot, path), err))
			continue
		}
		rel := relPath(repoRoot, path)
		var fsState fenceState
		lines := strings.Split(string(raw), "\n")
		for idx, line := range lines {
			lineNum := idx + 1
			for _, bad := range forbiddenNames {
				if strings.Contains(line, bad) {
					issues = append(issues, fmt.Sprintf("naming check: %s:%d contains forbidden spelling %q", rel, lineNum, bad))
				}
			}

			if fsState.Update(line) {
				continue
			}

			if strings.ContainsRune(line, '\u2014') {
				issues = append(issues, fmt.Sprintf("prose check: %s:%d contains em dash (U+2014)", rel, lineNum))
			}
			if strings.ContainsRune(line, '\u2013') {
				issues = append(issues, fmt.Sprintf("prose check: %s:%d contains en dash (U+2013)", rel, lineNum))
			}

			prose := stripProseExemptions(line)
			if strings.Contains(prose, "...") {
				issues = append(issues, fmt.Sprintf("prose check: %s:%d contains ellipsis (...)", rel, lineNum))
			}
			if strings.ContainsRune(prose, ';') {
				issues = append(issues, fmt.Sprintf("prose check: %s:%d contains semicolon (;)", rel, lineNum))
			}
		}
	}
	return issues
}

type fenceState struct {
	inFence bool
	char    byte
	length  int
}

// Update advances fenced code block state and returns true if the current line is
// inside a fenced code block (including its opening and closing delimiter lines).
func (f *fenceState) Update(line string) bool {
	trimmed := strings.TrimLeft(line, " \t")
	if !f.inFence {
		if ch, n := leadingFence(trimmed); n >= 3 {
			f.inFence = true
			f.char = ch
			f.length = n
			return true
		}
		return false
	}
	if ch, n := leadingFence(trimmed); ch == f.char && n >= f.length {
		rest := strings.TrimSpace(trimmed[n:])
		if rest == "" {
			f.inFence = false
			f.char = 0
			f.length = 0
			return true
		}
	}
	return true
}

func leadingFence(s string) (byte, int) {
	if len(s) < 3 {
		return 0, 0
	}
	ch := s[0]
	if ch != '`' && ch != '~' {
		return 0, 0
	}
	n := 0
	for n < len(s) && s[n] == ch {
		n++
	}
	return ch, n
}

func stripProseExemptions(line string) string {
	s := stripInlineCode(line)
	s = markdownLinkRE.ReplaceAllStringFunc(s, func(m string) string {
		// Preserve link text so prose inside [text] is still checked, strip destination (target).
		if idx := strings.LastIndex(m, "]("); idx >= 0 {
			return m[:idx+1]
		}
		return m
	})
	s = urlRE.ReplaceAllString(s, "")
	s = htmlEntityRE.ReplaceAllString(s, "")
	return s
}

func stripInlineCode(line string) string {
	var b strings.Builder
	b.Grow(len(line))
	i := 0
	for i < len(line) {
		if line[i] != '`' {
			b.WriteByte(line[i])
			i++
			continue
		}
		ticks := 0
		for i+ticks < len(line) && line[i+ticks] == '`' {
			ticks++
		}
		delim := strings.Repeat("`", ticks)
		end := strings.Index(line[i+ticks:], delim)
		if end < 0 {
			b.WriteString(line[i:])
			break
		}
		i += ticks + end + ticks
	}
	return b.String()
}

func isExternalLink(target string) bool {
	lower := strings.ToLower(target)
	return strings.HasPrefix(lower, "http://") ||
		strings.HasPrefix(lower, "https://") ||
		strings.HasPrefix(lower, "mailto:") ||
		strings.HasPrefix(lower, "tel:") ||
		strings.HasPrefix(lower, "data:")
}

func extractMarkdownHeadingSlugs(content string) map[string]bool {
	slugs := map[string]bool{}
	counts := map[string]int{}
	var fsState fenceState
	for _, line := range strings.Split(content, "\n") {
		if fsState.Update(line) {
			continue
		}
		m := markdownHeading.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		base := githubHeadingSlug(m[2])
		if base == "" {
			continue
		}
		if n, exists := counts[base]; exists {
			slugs[base+"-"+strconv.Itoa(n)] = true
			counts[base] = n + 1
		} else {
			slugs[base] = true
			counts[base] = 1
		}
	}
	return slugs
}

// githubHeadingSlug computes a GitHub-Flavored Markdown heading anchor slug.
func githubHeadingSlug(heading string) string {
	// Strip inline markdown links [label](url) -> label.
	s := markdownLinkRE.ReplaceAllStringFunc(heading, func(m string) string {
		if idx := strings.Index(m, "]("); idx > 0 {
			return m[1:idx]
		}
		return m
	})
	s = strings.ReplaceAll(s, "`", "")
	s = strings.ToLower(strings.TrimSpace(s))

	var b strings.Builder
	for _, r := range s {
		switch {
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			b.WriteRune(r)
		case r == '-' || r == '_' || unicode.IsSpace(r):
			if r == ' ' || unicode.IsSpace(r) {
				b.WriteByte('-')
			} else {
				b.WriteRune(r)
			}
		}
	}
	return b.String()
}

func relPath(repoRoot, path string) string {
	if rel, err := filepath.Rel(repoRoot, path); err == nil {
		return filepath.ToSlash(rel)
	}
	return filepath.ToSlash(path)
}
