package eval

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"sort"
	"strings"
	"sync"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/faberops/faber/internal/engine/llm"
	"github.com/faberops/faber/internal/engine/runner"
	"github.com/faberops/faber/internal/engine/sandbox"
)

type offlineSandboxProvider struct {
	spec *MockRepoSpec
}

func newOfflineSandboxProvider(spec *MockRepoSpec) *offlineSandboxProvider {
	return &offlineSandboxProvider{spec: spec}
}

func (p *offlineSandboxProvider) Acquire(_ context.Context, runID string) (runner.SandboxSession, error) {
	base := make(map[string][]byte)
	curr := make(map[string][]byte)
	var (
		commits        []MockRepoCommit
		commands       map[string]MockCommandResult
		validationFail bool
	)

	if p.spec != nil {
		for rawPath, content := range p.spec.Files {
			clean, err := cleanEvalRelPath(rawPath)
			if err != nil {
				return nil, fmt.Errorf("eval: invalid mockRepo file path %q: %w", rawPath, err)
			}
			b := []byte(content)
			base[clean] = append([]byte(nil), b...)
			curr[clean] = append([]byte(nil), b...)
		}
		commits = append(commits, p.spec.Commits...)
		if len(p.spec.Commands) > 0 {
			commands = make(map[string]MockCommandResult, len(p.spec.Commands))
			for k, v := range p.spec.Commands {
				commands[strings.TrimSpace(k)] = v
			}
		}
		validationFail = p.spec.ValidationFail
	}

	claim := "eval-sandbox-" + runID
	if claim == "eval-sandbox-" {
		claim = "eval-sandbox"
	}

	return &offlineSandboxSession{
		claimName:      claim,
		baseFiles:      base,
		currentFiles:   curr,
		commits:        commits,
		commands:       commands,
		validationFail: validationFail,
		outcome:        "completed",
	}, nil
}

type offlineSandboxSession struct {
	claimName      string
	baseFiles      map[string][]byte
	commits        []MockRepoCommit
	commands       map[string]MockCommandResult
	validationFail bool

	mu           sync.Mutex
	currentFiles map[string][]byte
	outcome      string
}

var _ sandbox.Tier1Session = (*offlineSandboxSession)(nil)

func (s *offlineSandboxSession) ClaimName() string {
	return s.claimName
}

func (s *offlineSandboxSession) SetOutcome(outcome string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if strings.TrimSpace(outcome) != "" {
		s.outcome = outcome
	}
}

func (s *offlineSandboxSession) Close(_ context.Context) error {
	return nil
}

func (s *offlineSandboxSession) Tools() []runner.Tool {
	return []runner.Tool{
		runner.FuncTool{
			Def: llm.ToolDefinition{
				Name:        sandbox.ToolReadFile,
				Description: "Read a UTF-8 file from the offline eval repository workspace.",
				Parameters: json.RawMessage(`{
					"type": "object",
					"required": ["path"],
					"properties": {
						"path": {"type": "string", "description": "Repository-relative path to read"}
					}
				}`),
			},
			Fn: s.toolReadFile,
		},
		runner.FuncTool{
			Def: llm.ToolDefinition{
				Name:        sandbox.ToolWriteFile,
				Description: "Create or overwrite a file inside the offline eval repository workspace.",
				Parameters: json.RawMessage(`{
					"type": "object",
					"required": ["path", "content"],
					"properties": {
						"path": {"type": "string", "description": "Repository-relative path to write"},
						"content": {"type": "string", "description": "Complete UTF-8 file content"}
					}
				}`),
			},
			Fn: s.toolWriteFile,
		},
		runner.FuncTool{
			Def: llm.ToolDefinition{
				Name:        sandbox.ToolDeleteFile,
				Description: "Delete a file from the offline eval repository workspace.",
				Parameters: json.RawMessage(`{
					"type": "object",
					"required": ["path"],
					"properties": {
						"path": {"type": "string", "description": "Repository-relative path to delete"}
					}
				}`),
			},
			Fn: s.toolDeleteFile,
		},
		runner.FuncTool{
			Def: llm.ToolDefinition{
				Name:        sandbox.ToolListFiles,
				Description: "List files inside the offline eval repository workspace.",
				Parameters: json.RawMessage(`{
					"type": "object",
					"properties": {
						"path": {"type": "string"},
						"recursive": {"type": "boolean"}
					}
				}`),
			},
			Fn: s.toolListFiles,
		},
		runner.FuncTool{
			Def: llm.ToolDefinition{
				Name:        sandbox.ToolRunCmd,
				Description: "Execute an offline command inside the eval sandbox workspace (git log, git diff, kubeconform).",
				Parameters: json.RawMessage(`{
					"type": "object",
					"required": ["command"],
					"properties": {
						"command": {"type": "string"},
						"cwd": {"type": "string"}
					}
				}`),
			},
			Fn: s.toolRunCmd,
		},
	}
}

func (s *offlineSandboxSession) toolReadFile(_ context.Context, raw json.RawMessage) (runner.ToolOutput, error) {
	var args struct {
		Path string `json:"path"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return runner.ToolOutput{Content: fmt.Sprintf("invalid arguments: %v", err), IsError: true}, err
	}
	rel, err := cleanEvalRelPath(args.Path)
	if err != nil {
		return runner.ToolOutput{Content: err.Error(), IsError: true}, err
	}
	s.mu.Lock()
	data, ok := s.currentFiles[rel]
	s.mu.Unlock()
	if !ok {
		err = fmt.Errorf("file %q not found", rel)
		return runner.ToolOutput{Content: err.Error(), IsError: true}, err
	}
	return runner.ToolOutput{Content: string(data), ContentType: "text/plain"}, nil
}

func (s *offlineSandboxSession) toolWriteFile(_ context.Context, raw json.RawMessage) (runner.ToolOutput, error) {
	var args struct {
		Path    string `json:"path"`
		Content string `json:"content"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return runner.ToolOutput{Content: fmt.Sprintf("invalid arguments: %v", err), IsError: true}, err
	}
	rel, err := cleanEvalRelPath(args.Path)
	if err != nil {
		return runner.ToolOutput{Content: err.Error(), IsError: true}, err
	}
	if rel == ".git" || strings.HasPrefix(rel, ".git/") {
		err = errors.New("modifying .git metadata is forbidden")
		return runner.ToolOutput{Content: err.Error(), IsError: true}, err
	}
	s.mu.Lock()
	s.currentFiles[rel] = []byte(args.Content)
	s.mu.Unlock()
	return runner.ToolOutput{
		Content:     fmt.Sprintf("wrote %d bytes to %s", len(args.Content), rel),
		ContentType: "text/plain",
	}, nil
}

func (s *offlineSandboxSession) toolDeleteFile(_ context.Context, raw json.RawMessage) (runner.ToolOutput, error) {
	var args struct {
		Path string `json:"path"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return runner.ToolOutput{Content: fmt.Sprintf("invalid arguments: %v", err), IsError: true}, err
	}
	rel, err := cleanEvalRelPath(args.Path)
	if err != nil {
		return runner.ToolOutput{Content: err.Error(), IsError: true}, err
	}
	if rel == ".git" || strings.HasPrefix(rel, ".git/") {
		err = errors.New("deleting .git metadata is forbidden")
		return runner.ToolOutput{Content: err.Error(), IsError: true}, err
	}
	s.mu.Lock()
	_, ok := s.currentFiles[rel]
	if ok {
		delete(s.currentFiles, rel)
	}
	s.mu.Unlock()
	if !ok {
		err = fmt.Errorf("file %q not found", rel)
		return runner.ToolOutput{Content: err.Error(), IsError: true}, err
	}
	return runner.ToolOutput{Content: fmt.Sprintf("deleted %s", rel), ContentType: "text/plain"}, nil
}

func (s *offlineSandboxSession) toolListFiles(_ context.Context, raw json.RawMessage) (runner.ToolOutput, error) {
	var args struct {
		Path      string `json:"path"`
		Recursive bool   `json:"recursive"`
	}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &args); err != nil {
			return runner.ToolOutput{Content: fmt.Sprintf("invalid arguments: %v", err), IsError: true}, err
		}
	}
	prefix := ""
	if trimmed := strings.TrimSpace(args.Path); trimmed != "" && trimmed != "." {
		rel, err := cleanEvalRelPath(trimmed)
		if err != nil {
			return runner.ToolOutput{Content: err.Error(), IsError: true}, err
		}
		prefix = rel + "/"
	}

	s.mu.Lock()
	paths := make([]string, 0, len(s.currentFiles))
	for p := range s.currentFiles {
		if prefix == "" || strings.HasPrefix(p, prefix) {
			paths = append(paths, p)
		}
	}
	sort.Strings(paths)

	entries := make([]sandbox.FileEntry, 0, len(paths))
	seenDirs := make(map[string]struct{})
	for _, p := range paths {
		rel := strings.TrimPrefix(p, prefix)
		if !args.Recursive {
			if idx := strings.IndexByte(rel, '/'); idx >= 0 {
				dir := rel[:idx]
				if _, ok := seenDirs[dir]; !ok {
					seenDirs[dir] = struct{}{}
					entries = append(entries, sandbox.FileEntry{Name: dir, Type: "directory", Mode: "0755"})
				}
				continue
			}
		}
		entries = append(entries, sandbox.FileEntry{
			Name: rel,
			Size: int64(len(s.currentFiles[p])),
			Type: "file",
			Mode: "0644",
		})
	}
	s.mu.Unlock()

	encoded, err := json.Marshal(entries)
	if err != nil {
		return runner.ToolOutput{Content: err.Error(), IsError: true}, err
	}
	return runner.ToolOutput{Content: string(encoded), ContentType: "application/json"}, nil
}

func (s *offlineSandboxSession) toolRunCmd(ctx context.Context, raw json.RawMessage) (runner.ToolOutput, error) {
	var args struct {
		Command string `json:"command"`
		Cwd     string `json:"cwd"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return runner.ToolOutput{Content: fmt.Sprintf("invalid arguments: %v", err), IsError: true}, err
	}
	cmdStr := strings.TrimSpace(args.Command)
	if cmdStr == "" {
		err := errors.New("command is required")
		return runner.ToolOutput{Content: err.Error(), IsError: true}, err
	}

	res := s.execOfflineCommand(ctx, cmdStr)
	var b strings.Builder
	fmt.Fprintf(&b, "exit_code: %d\n", res.ExitCode)
	if res.Stdout != "" {
		b.WriteString("--- stdout ---\n")
		b.WriteString(res.Stdout)
		if !strings.HasSuffix(res.Stdout, "\n") {
			b.WriteByte('\n')
		}
	}
	if res.Stderr != "" {
		b.WriteString("--- stderr ---\n")
		b.WriteString(res.Stderr)
		if !strings.HasSuffix(res.Stderr, "\n") {
			b.WriteByte('\n')
		}
	}
	return runner.ToolOutput{
		Content:     b.String(),
		ContentType: "text/plain",
		IsError:     res.ExitCode != 0,
	}, nil
}

func (s *offlineSandboxSession) RunValidation(ctx context.Context, commands []string) (*sandbox.ValidationResult, error) {
	res := &sandbox.ValidationResult{
		Passed:   true,
		Commands: make([]sandbox.ValidationCommandResult, 0, len(commands)),
	}
	var logBuf strings.Builder
	for _, rawCmd := range commands {
		cmdStr := strings.TrimSpace(rawCmd)
		if cmdStr == "" {
			continue
		}
		start := time.Now()
		out := s.execOfflineCommand(ctx, cmdStr)
		dur := time.Since(start)
		res.Commands = append(res.Commands, sandbox.ValidationCommandResult{
			Command:  cmdStr,
			ExitCode: out.ExitCode,
			Stdout:   out.Stdout,
			Stderr:   out.Stderr,
			Duration: dur.Round(time.Millisecond).String(),
		})
		fmt.Fprintf(&logBuf, "$ %s\nexit_code: %d\n", cmdStr, out.ExitCode)
		if out.Stdout != "" {
			logBuf.WriteString(out.Stdout)
			if !strings.HasSuffix(out.Stdout, "\n") {
				logBuf.WriteByte('\n')
			}
		}
		if out.Stderr != "" {
			logBuf.WriteString(out.Stderr)
			if !strings.HasSuffix(out.Stderr, "\n") {
				logBuf.WriteByte('\n')
			}
		}
		logBuf.WriteByte('\n')
		if out.ExitCode != 0 {
			res.Passed = false
		}
	}
	res.Log = logBuf.String()
	return res, nil
}

func (s *offlineSandboxSession) ExtractDiff(_ context.Context) (*sandbox.DiffResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	diffRes := &sandbox.DiffResult{}
	var unified strings.Builder

	currPaths := make([]string, 0, len(s.currentFiles))
	for p := range s.currentFiles {
		currPaths = append(currPaths, p)
	}
	sort.Strings(currPaths)

	for _, p := range currPaths {
		newContent := s.currentFiles[p]
		oldContent, existed := s.baseFiles[p]
		if existed && bytes.Equal(oldContent, newContent) {
			continue
		}
		diffRes.Additions = append(diffRes.Additions, sandbox.FileChange{
			Path:       p,
			Content:    append([]byte(nil), newContent...),
			OldContent: append([]byte(nil), oldContent...),
			IsNew:      !existed,
		})
		unified.WriteString(buildUnifiedDiff(p, oldContent, newContent, !existed, false))
	}

	var delPaths []string
	for p := range s.baseFiles {
		if _, exists := s.currentFiles[p]; !exists {
			delPaths = append(delPaths, p)
		}
	}
	sort.Strings(delPaths)
	for _, p := range delPaths {
		oldContent := s.baseFiles[p]
		diffRes.Deletions = append(diffRes.Deletions, sandbox.FileChange{
			Path:       p,
			OldContent: append([]byte(nil), oldContent...),
			IsDeleted:  true,
		})
		unified.WriteString(buildUnifiedDiff(p, oldContent, nil, false, true))
	}

	diffRes.UnifiedDiff = unified.String()
	diffRes.ChangedFiles = len(diffRes.Additions) + len(diffRes.Deletions)
	diffRes.ChangedLines = countChangedDiffLines(diffRes.UnifiedDiff)
	return diffRes, nil
}

func (s *offlineSandboxSession) execOfflineCommand(ctx context.Context, cmdStr string) MockCommandResult {
	if s.commands != nil {
		if exact, ok := s.commands[cmdStr]; ok {
			return exact
		}
	}

	switch {
	case strings.HasPrefix(cmdStr, "git log"):
		return MockCommandResult{ExitCode: 0, Stdout: s.formatGitLog(cmdStr)}
	case strings.HasPrefix(cmdStr, "git diff"):
		diffRes, err := s.ExtractDiff(ctx)
		if err != nil {
			return MockCommandResult{ExitCode: 1, Stderr: err.Error()}
		}
		return MockCommandResult{ExitCode: 0, Stdout: diffRes.UnifiedDiff}
	case strings.HasPrefix(cmdStr, "git status"):
		diffRes, err := s.ExtractDiff(ctx)
		if err != nil {
			return MockCommandResult{ExitCode: 1, Stderr: err.Error()}
		}
		var b strings.Builder
		for _, a := range diffRes.Additions {
			if a.IsNew {
				fmt.Fprintf(&b, "?? %s\n", a.Path)
			} else {
				fmt.Fprintf(&b, " M %s\n", a.Path)
			}
		}
		for _, d := range diffRes.Deletions {
			fmt.Fprintf(&b, " D %s\n", d.Path)
		}
		return MockCommandResult{ExitCode: 0, Stdout: b.String()}
	case strings.HasPrefix(cmdStr, "kubeconform"):
		return s.validateYAMLOffline(cmdStr)
	default:
		if s.validationFail {
			return MockCommandResult{ExitCode: 1, Stderr: "offline eval validation configured to fail"}
		}
		return MockCommandResult{ExitCode: 0, Stdout: "[offline-eval] ok\n"}
	}
}

func (s *offlineSandboxSession) formatGitLog(cmdStr string) string {
	filterPath := ""
	if idx := strings.Index(cmdStr, " -- "); idx >= 0 {
		filterPath = strings.TrimSpace(cmdStr[idx+4:])
		filterPath = strings.Trim(filterPath, `"'`)
	}
	var b strings.Builder
	for i, c := range s.commits {
		if filterPath != "" && len(c.Files) > 0 {
			matched := false
			for _, f := range c.Files {
				if f == filterPath || strings.HasPrefix(f, strings.TrimSuffix(filterPath, "/")+"/") {
					matched = true
					break
				}
			}
			if !matched {
				continue
			}
		}
		sha := c.SHA
		if sha == "" {
			sha = fmt.Sprintf("eval000%d", i+1)
		}
		author := c.Author
		if author == "" {
			author = "Jan <jan@example.com>"
		}
		date := c.Date
		if date == "" {
			date = "2026-11-15T10:00:00Z"
		}
		fmt.Fprintf(&b, "commit %s\nAuthor: %s\nDate:   %s\n\n    %s\n\n", sha, author, date, c.Message)
	}
	if b.Len() == 0 {
		return "commit eval0000\nAuthor: faber-eval <eval@local>\nDate:   2026-11-28T00:00:00Z\n\n    baseline snapshot\n"
	}
	return b.String()
}

func (s *offlineSandboxSession) validateYAMLOffline(cmdStr string) MockCommandResult {
	if s.validationFail {
		return MockCommandResult{ExitCode: 1, Stderr: "kubeconform: offline validation failed (mockRepo.validationFail=true)\n"}
	}
	fields := strings.Fields(cmdStr)
	target := ""
	for i := len(fields) - 1; i >= 1; i-- {
		if !strings.HasPrefix(fields[i], "-") {
			target = strings.TrimPrefix(fields[i], "./")
			if target == "." {
				target = ""
			}
			break
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	var matched []string
	for p := range s.currentFiles {
		lower := strings.ToLower(p)
		if !strings.HasSuffix(lower, ".yaml") && !strings.HasSuffix(lower, ".yml") {
			continue
		}
		if target == "" || p == target || strings.HasPrefix(p, strings.TrimSuffix(target, "/")+"/") {
			matched = append(matched, p)
		}
	}
	sort.Strings(matched)

	var errs []string
	checkedDocs := 0
	for _, p := range matched {
		dec := yaml.NewDecoder(bytes.NewReader(s.currentFiles[p]))
		docIdx := 0
		for {
			var doc map[string]any
			err := dec.Decode(&doc)
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				errs = append(errs, fmt.Sprintf("%s: invalid YAML: %v", p, err))
				break
			}
			if len(doc) == 0 {
				continue
			}
			docIdx++
			checkedDocs++
			apiVer, okVer := doc["apiVersion"].(string)
			kind, okKind := doc["kind"].(string)
			if !okVer || !okKind || strings.TrimSpace(apiVer) == "" || strings.TrimSpace(kind) == "" {
				errs = append(errs, fmt.Sprintf("%s (doc %d): missing apiVersion or kind", p, docIdx))
			}
		}
	}
	if len(errs) > 0 {
		return MockCommandResult{
			ExitCode: 1,
			Stderr:   strings.Join(errs, "\n") + "\n",
		}
	}
	return MockCommandResult{
		ExitCode: 0,
		Stdout:   fmt.Sprintf("offline kubeconform: validated %d manifest document(s) across %d file(s)\n", checkedDocs, len(matched)),
	}
}

func cleanEvalRelPath(raw string) (string, error) {
	if strings.ContainsRune(raw, '\x00') {
		return "", errors.New("path contains NUL byte")
	}
	if strings.ContainsRune(raw, '\\') {
		return "", errors.New("path contains backslash")
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "." {
		return "", errors.New("path is empty")
	}
	if strings.HasPrefix(trimmed, "/") {
		return "", errors.New("absolute path is not allowed")
	}
	for _, seg := range strings.Split(trimmed, "/") {
		if seg == ".." {
			return "", errors.New("path traversal is not allowed")
		}
	}
	cleaned := path.Clean(trimmed)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.HasPrefix(cleaned, "/") {
		return "", errors.New("path escapes workspace root")
	}
	return cleaned, nil
}

func buildUnifiedDiff(relPath string, oldContent, newContent []byte, isNew, isDeleted bool) string {
	var b strings.Builder
	switch {
	case isNew:
		fmt.Fprintf(&b, "diff --git a/%s b/%s\nnew file mode 100644\n--- /dev/null\n+++ b/%s\n", relPath, relPath, relPath)
		lines := splitDiffLines(newContent)
		fmt.Fprintf(&b, "@@ -0,0 +1,%d @@\n", len(lines))
		for _, l := range lines {
			b.WriteByte('+')
			b.WriteString(l)
			b.WriteByte('\n')
		}
	case isDeleted:
		fmt.Fprintf(&b, "diff --git a/%s b/%s\ndeleted file mode 100644\n--- a/%s\n+++ /dev/null\n", relPath, relPath, relPath)
		lines := splitDiffLines(oldContent)
		fmt.Fprintf(&b, "@@ -1,%d +0,0 @@\n", len(lines))
		for _, l := range lines {
			b.WriteByte('-')
			b.WriteString(l)
			b.WriteByte('\n')
		}
	default:
		fmt.Fprintf(&b, "diff --git a/%s b/%s\n--- a/%s\n+++ b/%s\n", relPath, relPath, relPath, relPath)
		oldLines := splitDiffLines(oldContent)
		newLines := splitDiffLines(newContent)
		prefix := 0
		for prefix < len(oldLines) && prefix < len(newLines) && oldLines[prefix] == newLines[prefix] {
			prefix++
		}
		suffix := 0
		for suffix < len(oldLines)-prefix && suffix < len(newLines)-prefix &&
			oldLines[len(oldLines)-1-suffix] == newLines[len(newLines)-1-suffix] {
			suffix++
		}
		oldStart := prefix + 1
		oldMid := oldLines[prefix : len(oldLines)-suffix]
		newMid := newLines[prefix : len(newLines)-suffix]
		fmt.Fprintf(&b, "@@ -%d,%d +%d,%d @@\n", oldStart, len(oldMid), oldStart, len(newMid))
		for _, l := range oldMid {
			b.WriteByte('-')
			b.WriteString(l)
			b.WriteByte('\n')
		}
		for _, l := range newMid {
			b.WriteByte('+')
			b.WriteString(l)
			b.WriteByte('\n')
		}
	}
	return b.String()
}

func splitDiffLines(data []byte) []string {
	if len(data) == 0 {
		return nil
	}
	return strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
}

func countChangedDiffLines(diff string) int {
	n := 0
	for _, line := range strings.Split(diff, "\n") {
		if len(line) == 0 || strings.HasPrefix(line, "+++") || strings.HasPrefix(line, "---") {
			continue
		}
		if line[0] == '+' || line[0] == '-' {
			n++
		}
	}
	return n
}
