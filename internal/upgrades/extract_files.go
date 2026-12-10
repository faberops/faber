package upgrades

import (
	"fmt"
	"regexp"
	"strings"

	"go.yaml.in/yaml/v3"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
)

var (
	dockerfileFromRe = regexp.MustCompile(`(?i)^\s*FROM\s+(?:--platform=\S+\s+)?(\S+)(?:\s+AS\s+(\S+))?`)
	dockerfileArgRe  = regexp.MustCompile(`(?i)^\s*ARG\s+([A-Za-z_][A-Za-z0-9_]*)\s*=\s*(.+?)\s*$`)
	dockerArgRefRe   = regexp.MustCompile(`\$\{?([A-Za-z_][A-Za-z0-9_]*)\}?`)
	goModRequireRe   = regexp.MustCompile(`^\s*(?:require\s+)?([A-Za-z0-9._~/-]+\.[A-Za-z0-9._~/-]+)\s+(v\d+\.\d+\.\d+(?:[-+][A-Za-z0-9._-]+)?)`)
	npmDepLineRe     = regexp.MustCompile(`^\s*"((?:@[A-Za-z0-9._-]+/)?[A-Za-z0-9._-]+)"\s*:\s*"([\^~]?v?\d+\.\d+\.\d+(?:[-+][A-Za-z0-9._-]+)?)"`)

	ghActionUsesRe = regexp.MustCompile(`^\s*-?\s*uses:\s*['"]?([A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+(?:/[A-Za-z0-9_./-]+)?)@([A-Za-z0-9._/-]+)['"]?(?:\s*#\s*(?:tag=)?([^\s#]+))?`)
	gitSHARe       = regexp.MustCompile(`^[0-9a-fA-F]{40}$`)

	inlineAnnotationRe = regexp.MustCompile(`#\s*(renovate|faber):\s*(.+)$`)
	annotationKVRe     = regexp.MustCompile(`([A-Za-z][A-Za-z0-9_-]*)=("[^"]*"|'[^']*'|\S+)`)
	versionTokenRe     = regexp.MustCompile(`(?:^|[:=\s"'(/@])(v?\d+(?:\.\d+){1,3}(?:[-+][A-Za-z0-9._-]+)?)(?:@(sha256:[0-9a-f]{64}))?`)
	integerTokenRe     = regexp.MustCompile(`(?:revision|version|rev)\s*[:=]\s*['"]?(\d+)['"]?`)

	miseSectionRe = regexp.MustCompile(`^\s*\[([^\]]+)\]\s*$`)
	miseKVRe      = regexp.MustCompile(`^\s*(?:"([^"]+)"|'([^']+)'|([A-Za-z0-9_./:-]+))\s*=\s*(.+?)\s*(?:#.*)?$`)
	miseStrValRe  = regexp.MustCompile(`^["']([^"']+)["']$`)
	miseInlineVer = regexp.MustCompile(`version\s*=\s*["']([^"']+)["']`)
)

type dockerArgDef struct {
	lineNum int
	value   string
}

func extractDockerfile(rel string, data []byte) []Dependency {
	li := newLineIndex(data)
	stages := make(map[string]bool)
	args := make(map[string]dockerArgDef)
	seenArgSpan := make(map[string]bool)
	var out []Dependency

	for lineNum := 1; lineNum <= len(li.offsets); lineNum++ {
		line := strings.TrimRight(string(li.lineBytes(lineNum)), "\r\n")
		if am := dockerfileArgRe.FindStringSubmatch(line); len(am) == 3 {
			val := strings.Trim(strings.TrimSpace(am[2]), `"'`)
			if val != "" {
				args[am[1]] = dockerArgDef{lineNum: lineNum, value: val}
			}
			continue
		}
		m := dockerfileFromRe.FindStringSubmatch(line)
		if len(m) < 2 {
			continue
		}
		imgRef := m[1]
		if len(m) >= 3 && m[2] != "" {
			stages[strings.ToLower(m[2])] = true
		}
		if strings.EqualFold(imgRef, "scratch") || stages[strings.ToLower(imgRef)] {
			continue
		}

		if strings.Contains(imgRef, "$") {
			refs := dockerArgRefRe.FindAllStringSubmatch(imgRef, -1)
			if len(refs) == 0 {
				continue
			}
			resolved := imgRef
			var targetArg *dockerArgDef
			missing := false
			for _, r := range refs {
				def, ok := args[r[1]]
				if !ok {
					missing = true
					break
				}
				resolved = strings.ReplaceAll(resolved, r[0], def.value)
				if targetArg == nil {
					dCopy := def
					targetArg = &dCopy
				}
			}
			if missing || targetArg == nil || strings.Contains(resolved, "$") {
				continue
			}
			repo, tag, digest, ok := splitContainerImageRef(resolved)
			if !ok || (tag == "" && digest == "") {
				continue
			}
			primary := tag
			if primary == "" {
				primary = digest
			}
			verToken := primary
			if !strings.Contains(targetArg.value, primary) {
				verToken = targetArg.value
			}
			verSpan, spanOK := li.findTokenSpan(targetArg.lineNum, 1, verToken)
			if !spanOK {
				continue
			}
			dedupeKey := fmt.Sprintf("%d:%d:%d", targetArg.lineNum, verSpan.StartOffset, verSpan.EndOffset)
			if seenArgSpan[dedupeKey] {
				continue
			}
			seenArgSpan[dedupeKey] = true
			var digestSpan *Span
			if digest != "" && strings.Contains(targetArg.value, digest) {
				if sp, spOK := li.findTokenSpan(targetArg.lineNum, 1, digest); spOK {
					digestSpan = &sp
				}
			}
			out = append(out, Dependency{
				File:          rel,
				Line:          targetArg.lineNum,
				VersionSpan:   verSpan,
				DigestSpan:    digestSpan,
				Manager:       faberv1beta1.DependencyManagerDockerfile,
				Datasource:    "docker",
				PackageName:   repo,
				CurrentValue:  verToken,
				CurrentDigest: digest,
				Versioning:    "docker",
				DepType:       "dockerfile-arg",
			})
			continue
		}

		repo, tag, digest, ok := splitContainerImageRef(imgRef)
		if !ok || (tag == "" && digest == "") {
			continue
		}
		primary := tag
		if primary == "" {
			primary = digest
		}
		verSpan, ok := li.findTokenSpan(lineNum, 1, primary)
		if !ok {
			continue
		}
		var digestSpan *Span
		if digest != "" {
			if sp, spOK := li.findTokenSpan(lineNum, 1, digest); spOK {
				digestSpan = &sp
			}
		}
		out = append(out, Dependency{
			File:          rel,
			Line:          lineNum,
			VersionSpan:   verSpan,
			DigestSpan:    digestSpan,
			Manager:       faberv1beta1.DependencyManagerDockerfile,
			Datasource:    "docker",
			PackageName:   repo,
			CurrentValue:  primary,
			CurrentDigest: digest,
			Versioning:    "docker",
			DepType:       "dockerfile-from",
		})
	}
	return out
}

func extractGoMod(rel string, data []byte) []Dependency {
	li := newLineIndex(data)
	inRequireBlock := false
	inOtherBlock := false
	var out []Dependency

	for lineNum := 1; lineNum <= len(li.offsets); lineNum++ {
		raw := strings.TrimRight(string(li.lineBytes(lineNum)), "\r\n")
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" || strings.HasPrefix(trimmed, "//") {
			continue
		}
		if strings.HasPrefix(trimmed, "require (") || trimmed == "require(" {
			inRequireBlock = true
			continue
		}
		if strings.HasSuffix(trimmed, "(") && !strings.HasPrefix(trimmed, "require") {
			inOtherBlock = true
			continue
		}
		if trimmed == ")" {
			inRequireBlock = false
			inOtherBlock = false
			continue
		}
		if inOtherBlock || (!inRequireBlock && !strings.HasPrefix(trimmed, "require ")) || strings.Contains(raw, "// indirect") {
			continue
		}
		m := goModRequireRe.FindStringSubmatch(raw)
		if len(m) != 3 {
			continue
		}
		verSpan, ok := li.findTokenSpan(lineNum, 1, m[2])
		if !ok {
			continue
		}
		out = append(out, Dependency{
			File:         rel,
			Line:         lineNum,
			VersionSpan:  verSpan,
			Manager:      faberv1beta1.DependencyManagerGoMod,
			Datasource:   "gomod",
			PackageName:  m[1],
			CurrentValue: m[2],
			Versioning:   "semver",
			DepType:      "go-require",
		})
	}
	return out
}

func extractPackageJSON(rel string, data []byte) []Dependency {
	li := newLineIndex(data)
	section := ""
	var out []Dependency

	for lineNum := 1; lineNum <= len(li.offsets); lineNum++ {
		raw := strings.TrimRight(string(li.lineBytes(lineNum)), "\r\n")
		trimmed := strings.TrimSpace(raw)
		if strings.HasPrefix(trimmed, `"dependencies"`) && strings.Contains(trimmed, "{") {
			section = "dependencies"
			continue
		}
		if strings.HasPrefix(trimmed, `"devDependencies"`) && strings.Contains(trimmed, "{") {
			section = "devDependencies"
			continue
		}
		if section != "" && strings.HasPrefix(trimmed, "}") {
			section = ""
			continue
		}
		if section == "" {
			continue
		}
		m := npmDepLineRe.FindStringSubmatch(raw)
		if len(m) != 3 {
			continue
		}
		cleanVer := strings.TrimLeft(m[2], "^~")
		if cleanVer == "" {
			continue
		}
		verSpan, ok := li.findTokenSpan(lineNum, 1, cleanVer)
		if !ok {
			continue
		}
		out = append(out, Dependency{
			File:         rel,
			Line:         lineNum,
			VersionSpan:  verSpan,
			Manager:      faberv1beta1.DependencyManagerNPM,
			Datasource:   "npm",
			PackageName:  m[1],
			CurrentValue: cleanVer,
			Versioning:   "semver",
			DepType:      section,
		})
	}
	return out
}

func extractGitHubActions(rel string, data []byte) []Dependency {
	li := newLineIndex(data)
	var out []Dependency

	for lineNum := 1; lineNum <= len(li.offsets); lineNum++ {
		line := strings.TrimRight(string(li.lineBytes(lineNum)), "\r\n")
		m := ghActionUsesRe.FindStringSubmatch(line)
		if len(m) < 3 {
			continue
		}
		fullAction := m[1]
		ref := m[2]
		commentVer := ""
		if len(m) >= 4 {
			commentVer = strings.TrimSpace(m[3])
		}
		// Canonical owner/repo for GitHub releases/tags lookups (drop subpath like /codeql-action/init).
		parts := strings.Split(fullAction, "/")
		if len(parts) < 2 {
			continue
		}
		pkg := parts[0] + "/" + parts[1]

		if gitSHARe.MatchString(ref) {
			shaSpan, ok := li.findTokenSpan(lineNum, 1, ref)
			if !ok {
				continue
			}
			curVal := commentVer
			verSpan := shaSpan
			var digSpan *Span
			if commentVer != "" {
				if cSpan, cOK := li.findTokenSpan(lineNum, shaSpan.EndOffset-li.lineStart(lineNum)+1, commentVer); cOK {
					verSpan = cSpan
					digSpan = &shaSpan
				}
			} else {
				curVal = ref
				digSpan = &shaSpan
			}
			out = append(out, Dependency{
				File:          rel,
				Line:          lineNum,
				VersionSpan:   verSpan,
				DigestSpan:    digSpan,
				Manager:       faberv1beta1.DependencyManagerGitHubActions,
				Datasource:    "github-tags",
				PackageName:   pkg,
				CurrentValue:  curVal,
				CurrentDigest: ref,
				Versioning:    "semver-coerced",
				DepType:       "github-action-sha",
				Metadata: map[string]string{
					"actionRef": fullAction,
					"shaPinned": "true",
				},
			})
			continue
		}

		// Non-SHA tag ref (for example uses: actions/checkout@v4).
		verSpan, ok := li.findTokenSpan(lineNum, 1, ref)
		if !ok {
			continue
		}
		out = append(out, Dependency{
			File:         rel,
			Line:         lineNum,
			VersionSpan:  verSpan,
			Manager:      faberv1beta1.DependencyManagerGitHubActions,
			Datasource:   "github-tags",
			PackageName:  pkg,
			CurrentValue: ref,
			Versioning:   "semver-coerced",
			DepType:      "github-action-tag",
			Metadata: map[string]string{
				"actionRef": fullAction,
			},
		})
	}
	return out
}

func extractInlineAnnotations(rel string, data []byte, enabled map[faberv1beta1.DependencyManager]bool) []Dependency {
	li := newLineIndex(data)
	var out []Dependency

	for lineNum := 1; lineNum <= len(li.offsets); lineNum++ {
		line := strings.TrimRight(string(li.lineBytes(lineNum)), "\r\n")
		m := inlineAnnotationRe.FindStringSubmatch(line)
		if len(m) < 3 {
			continue
		}
		prefix := strings.ToLower(m[1])
		attrs := parseAnnotationAttrs(m[2])
		ds := normalizeAnnotationDatasource(attrs["datasource"])
		pkg := attrs["depName"]
		if pkg == "" {
			pkg = attrs["packageName"]
		}
		if ds == "" || pkg == "" {
			continue
		}

		mgr := faberv1beta1.DependencyManagerInlineAnnotations
		switch ds {
		case "grafana-dashboards":
			mgr = faberv1beta1.DependencyManagerGrafanaDashboard
		case "talos-factory":
			if enabled[faberv1beta1.DependencyManagerTalos] {
				mgr = faberv1beta1.DependencyManagerTalos
			}
		}
		if !enabled[mgr] && !enabled[faberv1beta1.DependencyManagerInlineAnnotations] {
			continue
		}

		// Locate the next non-empty, non-comment line holding the pinned value.
		targetLine := 0
		var targetText string
		for next := lineNum + 1; next <= len(li.offsets) && next <= lineNum+3; next++ {
			cand := strings.TrimRight(string(li.lineBytes(next)), "\r\n")
			trimmed := strings.TrimSpace(cand)
			if trimmed == "" || strings.HasPrefix(trimmed, "#") {
				continue
			}
			targetLine = next
			targetText = cand
			break
		}
		if targetLine == 0 {
			continue
		}

		versioning := attrs["versioning"]
		if versioning == "" {
			switch ds {
			case "grafana-dashboards":
				versioning = "integer"
			case "docker":
				versioning = "docker"
			default:
				versioning = "semver"
			}
		}

		curVal, curDigest := extractVersionFromTargetLine(targetText, versioning)
		if curVal == "" {
			continue
		}
		verSpan, ok := li.findTokenSpan(targetLine, 1, curVal)
		if !ok {
			continue
		}
		var digestSpan *Span
		if curDigest != "" {
			if sp, spOK := li.findTokenSpan(targetLine, 1, curDigest); spOK {
				digestSpan = &sp
			}
		}

		out = append(out, Dependency{
			File:           rel,
			Line:           targetLine,
			VersionSpan:    verSpan,
			DigestSpan:     digestSpan,
			Manager:        mgr,
			Datasource:     ds,
			PackageName:    pkg,
			RegistryURL:    attrs["registryUrl"],
			CurrentValue:   curVal,
			CurrentDigest:  curDigest,
			Versioning:     versioning,
			ExtractVersion: attrs["extractVersion"],
			DepType:        "inline-" + prefix,
			Metadata: map[string]string{
				"annotationPrefix": prefix,
			},
		})
	}
	return out
}

func parseAnnotationAttrs(raw string) map[string]string {
	attrs := make(map[string]string)
	for _, m := range annotationKVRe.FindAllStringSubmatch(raw, -1) {
		if len(m) == 3 {
			attrs[m[1]] = strings.Trim(m[2], `"'`)
		}
	}
	return attrs
}

func normalizeAnnotationDatasource(raw string) string {
	return NormalizeDatasource(raw)
}

func extractVersionFromTargetLine(line, versioning string) (version, digest string) {
	if versioning == "integer" || versioning == "revision" {
		if m := integerTokenRe.FindStringSubmatch(line); len(m) > 1 {
			return m[1], ""
		}
		// Fallback: standalone integer after ':' or '='.
		if _, after, ok := strings.Cut(line, ":"); ok {
			val := strings.Trim(strings.TrimSpace(strings.SplitN(after, "#", 2)[0]), `"'`)
			if val != "" {
				return val, ""
			}
		}
	}
	if m := versionTokenRe.FindStringSubmatch(line); len(m) >= 2 {
		ver := m[1]
		dig := ""
		if len(m) >= 3 {
			dig = m[2]
		}
		return ver, dig
	}
	return "", ""
}

func extractMiseFile(rel string, data []byte) []Dependency {
	li := newLineIndex(data)
	var out []Dependency
	inTools := false

	for lineNum := 1; lineNum <= len(li.offsets); lineNum++ {
		line := strings.TrimRight(string(li.lineBytes(lineNum)), "\r\n")
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if sm := miseSectionRe.FindStringSubmatch(trimmed); len(sm) == 2 {
			inTools = strings.TrimSpace(sm[1]) == "tools"
			continue
		}
		if !inTools {
			continue
		}
		m := miseKVRe.FindStringSubmatch(line)
		if len(m) < 5 {
			continue
		}
		toolName := m[1]
		if toolName == "" {
			toolName = m[2]
		}
		if toolName == "" {
			toolName = m[3]
		}
		rawVal := strings.TrimSpace(m[4])
		var ver string
		if sm := miseStrValRe.FindStringSubmatch(rawVal); len(sm) == 2 {
			ver = sm[1]
		} else if im := miseInlineVer.FindStringSubmatch(rawVal); len(im) == 2 {
			ver = im[1]
		}
		if ver == "" || ver == "latest" {
			continue
		}
		verSpan, ok := li.findTokenSpan(lineNum, 1, ver)
		if !ok {
			continue
		}
		ds := "github-releases"
		pkg := toolName
		switch {
		case strings.HasPrefix(toolName, "github:"):
			pkg = strings.TrimPrefix(toolName, "github:")
		case strings.HasPrefix(toolName, "aqua:"):
			pkg = strings.TrimPrefix(toolName, "aqua:")
		}
		out = append(out, Dependency{
			File:         rel,
			Line:         lineNum,
			VersionSpan:  verSpan,
			Manager:      faberv1beta1.DependencyManagerMise,
			Datasource:   ds,
			PackageName:  pkg,
			CurrentValue: ver,
			Versioning:   "semver-coerced",
			DepType:      "mise-tool",
		})
	}
	return out
}

func extractAquaFile(rel string, data []byte) []Dependency {
	li := newLineIndex(data)
	var out []Dependency

	for _, doc := range decodeYAMLDocs(data) {
		root := docMapping(doc)
		if root == nil {
			continue
		}
		pkgsNode := mappingNode(root, "packages")
		if pkgsNode == nil || pkgsNode.Kind != yaml.SequenceNode {
			continue
		}
		for _, item := range pkgsNode.Content {
			if item.Kind != yaml.MappingNode {
				continue
			}
			nameNode := mappingNode(item, "name")
			verNode := mappingNode(item, "version")
			if nameNode == nil || nameNode.Kind != yaml.ScalarNode {
				continue
			}
			rawName := strings.TrimSpace(nameNode.Value)
			if rawName == "" {
				continue
			}

			var pkg, ver string
			var spanNode *yaml.Node
			if before, after, hasAt := strings.Cut(rawName, "@"); hasAt {
				pkg = before
				ver = after
				spanNode = nameNode
			} else if verNode != nil && verNode.Kind == yaml.ScalarNode && strings.TrimSpace(verNode.Value) != "" {
				pkg = rawName
				ver = strings.TrimSpace(verNode.Value)
				spanNode = verNode
			} else {
				continue
			}
			verSpan, ok := li.findTokenSpan(spanNode.Line, spanNode.Column, ver)
			if !ok {
				continue
			}
			out = append(out, Dependency{
				File:         rel,
				Line:         spanNode.Line,
				VersionSpan:  verSpan,
				Manager:      faberv1beta1.DependencyManagerAqua,
				Datasource:   "github-releases",
				PackageName:  pkg,
				CurrentValue: ver,
				Versioning:   "semver",
				DepType:      "aqua-package",
			})
		}
	}
	return out
}
