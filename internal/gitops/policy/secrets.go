package policy

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/faberops/faber/internal/engine/sandbox"
	"github.com/faberops/faber/internal/observability"
)

type secretRule struct {
	name string
	re   *regexp.Regexp
}

var secretRules = []secretRule{
	{
		name: "PEM private key",
		re:   regexp.MustCompile(`-----BEGIN (?:RSA |EC |DSA |OPENSSH |PGP |ENCRYPTED )?PRIVATE KEY-----`),
	},
	{
		name: "GitHub classic or installation token",
		re:   regexp.MustCompile(`\b(?:ghp|ghs|gho|ghu)_[A-Za-z0-9]{20,}\b`),
	},
	{
		name: "GitHub fine-grained personal access token",
		re:   regexp.MustCompile(`\bgithub_pat_[A-Za-z0-9_]{20,}\b`),
	},
	{
		name: "AWS access key ID",
		re:   regexp.MustCompile(`\b(?:AKIA|ASIA)[0-9A-Z]{16}\b`),
	},
	{
		name: "AWS secret access key assignment",
		re:   regexp.MustCompile(`(?i)aws_secret_access_key\s*[:=]\s*['"]?[A-Za-z0-9/+=]{30,}['"]?`),
	},
	{
		name: "1Password service or connect token",
		re:   regexp.MustCompile(`\bops_[A-Za-z0-9_\-=]{20,}\b`),
	},
	{
		name: "sk- API key",
		re:   regexp.MustCompile(`\bsk-(?:proj-|ant-|live-|test-)?[A-Za-z0-9_-]{20,}\b`),
	},
}

func scanDiffForSecrets(diff *sandbox.DiffResult) []Violation {
	var violations []Violation
	flaggedPaths := make(map[string]struct{})

	for _, add := range diff.Additions {
		if add.IsSymlink || len(add.Content) == 0 {
			continue
		}
		if ruleName := matchSecretPattern(string(add.Content)); ruleName != "" {
			violations = append(violations, Violation{
				Reason:  observability.DenialReasonSecretDetected,
				Path:    add.Path,
				Message: fmt.Sprintf("detected %s in modified file", ruleName),
			})
			flaggedPaths[add.Path] = struct{}{}
			continue
		}
		if isManifestPath(add.Path) {
			if k8sMsg := checkK8sSecretManifest(add.Content); k8sMsg != "" {
				violations = append(violations, Violation{
					Reason:  observability.DenialReasonSecretDetected,
					Path:    add.Path,
					Message: k8sMsg,
				})
				flaggedPaths[add.Path] = struct{}{}
			}
		}
	}

	// Also scan added lines in UnifiedDiff directly in case a caller invokes
	// Evaluate with UnifiedDiff alone or with partial Additions.
	if diff.UnifiedDiff != "" && len(flaggedPaths) == 0 {
		var addedLines strings.Builder
		for _, line := range strings.Split(diff.UnifiedDiff, "\n") {
			if strings.HasPrefix(line, "+") && !strings.HasPrefix(line, "+++") {
				addedLines.WriteString(line[1:])
				addedLines.WriteByte('\n')
			}
		}
		if ruleName := matchSecretPattern(addedLines.String()); ruleName != "" {
			violations = append(violations, Violation{
				Reason:  observability.DenialReasonSecretDetected,
				Message: fmt.Sprintf("detected %s in added diff lines", ruleName),
			})
		}
	}

	return violations
}

func matchSecretPattern(text string) string {
	for _, r := range secretRules {
		if r.re.MatchString(text) {
			return r.name
		}
	}
	return ""
}

// checkK8sSecretManifest detects Kubernetes v1 Secret documents carrying inline
// stringData or data fields across YAML and JSON manifests (including kind: List
// wrappers and multi-document YAML streams containing non-map documents), while
// permitting ExternalSecret and SealedSecret CRs.
func checkK8sSecretManifest(raw []byte) string {
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	for {
		var rawDoc any
		err := dec.Decode(&rawDoc)
		if errors.Is(err, io.EOF) {
			return ""
		}
		if err != nil {
			// If one document in a multi-document stream fails to parse, inspect
			// remaining document chunks independently so a malformed prefix cannot
			// blind the scanner to a later Secret document.
			return checkK8sSecretManifestChunks(raw)
		}
		if msg := checkK8sSecretNode(rawDoc); msg != "" {
			return msg
		}
	}
}

func checkK8sSecretManifestChunks(raw []byte) string {
	for _, chunk := range splitYAMLDocuments(raw) {
		var rawDoc any
		if err := yaml.Unmarshal(chunk, &rawDoc); err != nil {
			continue
		}
		if msg := checkK8sSecretNode(rawDoc); msg != "" {
			return msg
		}
	}
	return ""
}

func splitYAMLDocuments(raw []byte) [][]byte {
	lines := bytes.Split(raw, []byte("\n"))
	var (
		docs [][]byte
		cur  [][]byte
	)
	for _, line := range lines {
		if bytes.Equal(bytes.TrimSpace(line), []byte("---")) {
			if len(cur) > 0 {
				docs = append(docs, bytes.Join(cur, []byte("\n")))
				cur = nil
			}
			continue
		}
		cur = append(cur, line)
	}
	if len(cur) > 0 {
		docs = append(docs, bytes.Join(cur, []byte("\n")))
	}
	return docs
}

func checkK8sSecretNode(node any) string {
	switch v := node.(type) {
	case map[string]any:
		kind := strings.TrimSpace(asString(v["kind"]))
		apiVersion := strings.TrimSpace(asString(v["apiVersion"]))
		if strings.EqualFold(kind, "Secret") && (apiVersion == "" || apiVersion == "v1") {
			if m, ok := v["stringData"].(map[string]any); ok && len(m) > 0 {
				return "Kubernetes Secret manifest contains inline stringData"
			}
			if m, ok := v["data"].(map[string]any); ok && len(m) > 0 {
				return "Kubernetes Secret manifest contains inline data"
			}
		}
		if strings.EqualFold(kind, "List") || strings.HasSuffix(strings.ToLower(kind), "list") {
			if items, ok := v["items"].([]any); ok {
				for _, item := range items {
					if msg := checkK8sSecretNode(item); msg != "" {
						return msg
					}
				}
			}
		}
	case []any:
		for _, item := range v {
			if msg := checkK8sSecretNode(item); msg != "" {
				return msg
			}
		}
	}
	return ""
}

func isManifestPath(p string) bool {
	lower := strings.ToLower(p)
	return strings.HasSuffix(lower, ".yaml") || strings.HasSuffix(lower, ".yml") || strings.HasSuffix(lower, ".json")
}
