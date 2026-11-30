package sandbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/faberops/faber/internal/engine/llm"
	"github.com/faberops/faber/internal/engine/runner"
)

const (
	// ToolReadFile reads a file relative to the sandbox workspace.
	ToolReadFile = "sandbox_read_file"
	// ToolWriteFile writes a file relative to the sandbox workspace.
	ToolWriteFile = "sandbox_write_file"
	// ToolDeleteFile deletes a file relative to the sandbox workspace.
	ToolDeleteFile = "sandbox_delete_file"
	// ToolListFiles lists directory contents relative to the sandbox workspace.
	ToolListFiles = "sandbox_list_files"
	// ToolRunCmd executes a command inside the sandbox workspace via ProcessService.
	ToolRunCmd = "sandbox_run_cmd"

	defaultCmdTimeout = 60 * time.Second
)

func (s *Session) buildTools() []runner.Tool {
	return []runner.Tool{
		runner.FuncTool{
			Def: llm.ToolDefinition{
				Name:        ToolReadFile,
				Description: "Read a UTF-8 file from the sandbox repository workspace.",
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
				Name:        ToolWriteFile,
				Description: "Create or overwrite a file inside the sandbox repository workspace.",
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
				Name:        ToolDeleteFile,
				Description: "Delete a file from the sandbox repository workspace.",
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
				Name:        ToolListFiles,
				Description: "List files and directories inside the sandbox repository workspace.",
				Parameters: json.RawMessage(`{
					"type": "object",
					"properties": {
						"path": {"type": "string", "description": "Optional repository-relative directory (defaults to workspace root)"},
						"recursive": {"type": "boolean", "description": "List subdirectories recursively"}
					}
				}`),
			},
			Fn: s.toolListFiles,
		},
		runner.FuncTool{
			Def: llm.ToolDefinition{
				Name:        ToolRunCmd,
				Description: "Execute a non-interactive command inside the offline gvisor sandbox workspace (for example git log, flate, helm template or kubeconform). Note that /workspace/.git is a synthetic baseline snapshot plus any injected recent commits rather than full repository history, so do not claim a file or repo has only one commit based on sandbox git log.",
				Parameters: json.RawMessage(`{
					"type": "object",
					"required": ["command"],
					"properties": {
						"command": {"type": "string", "description": "Shell command line to run in /workspace"},
						"cwd": {"type": "string", "description": "Optional repository-relative working directory"}
					}
				}`),
			},
			Fn: s.toolRunCmd,
		},
	}
}

func (s *Session) toolReadFile(ctx context.Context, raw json.RawMessage) (runner.ToolOutput, error) {
	var args struct {
		Path string `json:"path"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return runner.ToolOutput{Content: fmt.Sprintf("invalid arguments: %v", err), IsError: true}, err
	}
	rel, err := sanitizeRepoRelPath(args.Path)
	if err != nil {
		return runner.ToolOutput{Content: err.Error(), IsError: true}, err
	}
	data, err := s.client.ReadFile(ctx, s.workspacePath(rel))
	if err != nil {
		return runner.ToolOutput{Content: err.Error(), IsError: true}, err
	}
	return runner.ToolOutput{Content: string(data), ContentType: "text/plain"}, nil
}

func (s *Session) toolWriteFile(ctx context.Context, raw json.RawMessage) (runner.ToolOutput, error) {
	var args struct {
		Path    string `json:"path"`
		Content string `json:"content"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return runner.ToolOutput{Content: fmt.Sprintf("invalid arguments: %v", err), IsError: true}, err
	}
	rel, err := sanitizeRepoRelPath(args.Path)
	if err != nil {
		return runner.ToolOutput{Content: err.Error(), IsError: true}, err
	}
	if isGitInternalPath(rel) {
		err = errors.New("modifying .git metadata is forbidden")
		return runner.ToolOutput{Content: err.Error(), IsError: true}, err
	}
	if err := s.client.WriteFile(ctx, s.workspacePath(rel), []byte(args.Content)); err != nil {
		return runner.ToolOutput{Content: err.Error(), IsError: true}, err
	}
	return runner.ToolOutput{
		Content:     fmt.Sprintf("wrote %d bytes to %s", len(args.Content), rel),
		ContentType: "text/plain",
	}, nil
}

func (s *Session) toolDeleteFile(ctx context.Context, raw json.RawMessage) (runner.ToolOutput, error) {
	var args struct {
		Path string `json:"path"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return runner.ToolOutput{Content: fmt.Sprintf("invalid arguments: %v", err), IsError: true}, err
	}
	rel, err := sanitizeRepoRelPath(args.Path)
	if err != nil {
		return runner.ToolOutput{Content: err.Error(), IsError: true}, err
	}
	if isGitInternalPath(rel) {
		err = errors.New("deleting .git metadata is forbidden")
		return runner.ToolOutput{Content: err.Error(), IsError: true}, err
	}
	if err := s.client.DeleteFile(ctx, s.workspacePath(rel)); err != nil {
		return runner.ToolOutput{Content: err.Error(), IsError: true}, err
	}
	return runner.ToolOutput{
		Content:     fmt.Sprintf("deleted %s", rel),
		ContentType: "text/plain",
	}, nil
}

func (s *Session) toolListFiles(ctx context.Context, raw json.RawMessage) (runner.ToolOutput, error) {
	var args struct {
		Path      string `json:"path"`
		Recursive bool   `json:"recursive"`
	}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &args); err != nil {
			return runner.ToolOutput{Content: fmt.Sprintf("invalid arguments: %v", err), IsError: true}, err
		}
	}
	target := s.workspaceDir
	if strings.TrimSpace(args.Path) != "" && strings.TrimSpace(args.Path) != "." {
		rel, err := sanitizeRepoRelPath(args.Path)
		if err != nil {
			return runner.ToolOutput{Content: err.Error(), IsError: true}, err
		}
		target = s.workspacePath(rel)
	}
	entries, err := s.client.ListFiles(ctx, target, args.Recursive)
	if err != nil {
		return runner.ToolOutput{Content: err.Error(), IsError: true}, err
	}
	filtered := make([]FileEntry, 0, len(entries))
	for _, e := range entries {
		if e.Name == ".git" || strings.HasPrefix(e.Name, ".git/") {
			continue
		}
		filtered = append(filtered, e)
	}
	encoded, err := json.Marshal(filtered)
	if err != nil {
		return runner.ToolOutput{Content: err.Error(), IsError: true}, err
	}
	return runner.ToolOutput{Content: string(encoded), ContentType: "application/json"}, nil
}

func (s *Session) toolRunCmd(ctx context.Context, raw json.RawMessage) (runner.ToolOutput, error) {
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

	cwd := s.processCwd("")
	if strings.TrimSpace(args.Cwd) != "" && strings.TrimSpace(args.Cwd) != "." {
		rel, err := sanitizeRepoRelPath(args.Cwd)
		if err != nil {
			return runner.ToolOutput{Content: err.Error(), IsError: true}, err
		}
		cwd = s.processCwd(rel)
	}

	execCmd := []string{"sh", "-c", cmdStr}
	res, err := s.execAndRecord(ctx, ExecRequest{
		Command: execCmd,
		Cwd:     cwd,
		Timeout: defaultCmdTimeout,
	})
	if err != nil {
		return runner.ToolOutput{Content: err.Error(), IsError: true}, err
	}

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

func isGitInternalPath(rel string) bool {
	return rel == ".git" || strings.HasPrefix(rel, ".git/")
}
