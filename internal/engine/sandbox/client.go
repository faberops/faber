package sandbox

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/faberops/faber/internal/engine/sandbox/processv1"
)

const (
	// DefaultHTTPPort is sandboxd's REST FilesystemService port.
	DefaultHTTPPort = 8080
	// DefaultGRPCPort is sandboxd's gRPC ProcessService port.
	DefaultGRPCPort = 9090
	// DefaultWorkspaceDir is empty because sandboxd v1.0.12 confines all /v1/files
	// and ProcessService paths directly under --root-dir (/workspace by default).
	DefaultWorkspaceDir = ""
)

// FileEntry mirrors sandboxd's /v1/files DirectoryListing FileEntry schema.
type FileEntry struct {
	Name       string `json:"name"`
	Size       int64  `json:"size"`
	Type       string `json:"type"`
	ModifiedAt string `json:"modified_at,omitempty"`
	Mode       string `json:"mode,omitempty"`
}

// DirectoryListing mirrors sandboxd's /v1/files directory response schema.
type DirectoryListing struct {
	Path    string      `json:"path"`
	Entries []FileEntry `json:"entries"`
}

// ExecRequest configures one process execution inside a sandbox.
type ExecRequest struct {
	Command []string
	Cwd     string
	Env     map[string]string
	Timeout time.Duration
}

// ExecResult holds captured process stdout, stderr and exit code.
type ExecResult struct {
	ExitCode int
	Stdout   string
	Stderr   string
	Duration time.Duration
}

// SandboxClient is the narrow transport interface to a running sandboxd instance
// (HTTP :8080 FilesystemService plus gRPC :9090 process.v1.ProcessService).
//
//nolint:revive // SandboxClient is the canonical exported interface name.
type SandboxClient interface {
	Health(ctx context.Context) error
	ReadFile(ctx context.Context, path string) ([]byte, error)
	WriteFile(ctx context.Context, path string, data []byte) error
	DeleteFile(ctx context.Context, path string) error
	ListFiles(ctx context.Context, path string, recursive bool) ([]FileEntry, error)
	ExtractTar(ctx context.Context, destDir string, tarData []byte) error
	Exec(ctx context.Context, req ExecRequest) (*ExecResult, error)
	Close() error
}

// SandboxdClientConfig configures direct in-cluster connectivity to sandboxd.
type SandboxdClientConfig struct {
	HTTPBaseURL string
	GRPCTarget  string
	BearerToken string
	HTTPClient  *http.Client
	DialOptions []grpc.DialOption
}

// SandboxdClient implements SandboxClient over HTTP REST (:8080) and gRPC (:9090).
type SandboxdClient struct {
	httpBaseURL string
	bearerToken string
	httpClient  *http.Client
	grpcConn    *grpc.ClientConn
	procClient  processv1.ProcessServiceClient
}

// NewSandboxdClient dials sandboxd directly over its in-cluster Service endpoints.
func NewSandboxdClient(cfg SandboxdClientConfig) (*SandboxdClient, error) {
	httpBase := strings.TrimRight(strings.TrimSpace(cfg.HTTPBaseURL), "/")
	if httpBase == "" {
		return nil, errors.New("sandbox: HTTPBaseURL is required")
	}
	grpcTarget := strings.TrimSpace(cfg.GRPCTarget)
	if grpcTarget == "" {
		return nil, errors.New("sandbox: GRPCTarget is required")
	}

	hc := cfg.HTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: 60 * time.Second}
	}

	dialOpts := make([]grpc.DialOption, 0, len(cfg.DialOptions)+1)
	dialOpts = append(dialOpts, grpc.WithTransportCredentials(insecure.NewCredentials()))
	dialOpts = append(dialOpts, cfg.DialOptions...)

	conn, err := grpc.NewClient(grpcTarget, dialOpts...)
	if err != nil {
		return nil, fmt.Errorf("sandbox: dial sandboxd gRPC %q: %w", grpcTarget, err)
	}

	return &SandboxdClient{
		httpBaseURL: httpBase,
		bearerToken: cfg.BearerToken,
		httpClient:  hc,
		grpcConn:    conn,
		procClient:  processv1.NewProcessServiceClient(conn),
	}, nil
}

// Close closes the underlying gRPC connection.
func (c *SandboxdClient) Close() error {
	if c.grpcConn == nil {
		return nil
	}
	return c.grpcConn.Close()
}

// Health calls GET /v1/health and verifies status == "ok".
func (c *SandboxdClient) Health(ctx context.Context) (err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.httpBaseURL+"/v1/health", nil)
	if err != nil {
		return fmt.Errorf("sandbox: build health request: %w", err)
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("sandbox: health request: %w", err)
	}
	defer func() {
		err = errors.Join(err, resp.Body.Close())
	}()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 16*1024))
	if err != nil {
		return fmt.Errorf("sandbox: read health response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("sandbox: health check returned HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var payload struct {
		Status string `json:"status"`
	}
	if len(body) > 0 && json.Unmarshal(body, &payload) == nil && payload.Status != "" && payload.Status != "ok" {
		return fmt.Errorf("sandbox: unhealthy status %q", payload.Status)
	}
	return nil
}

// ReadFile calls GET /v1/files/{path}?type=file and returns raw file bytes.
func (c *SandboxdClient) ReadFile(ctx context.Context, path string) (data []byte, err error) {
	u := c.filesURL(path) + "?type=file"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, fmt.Errorf("sandbox: build read request: %w", err)
	}
	c.applyAuth(req)
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("sandbox: read %q: %w", path, err)
	}
	defer func() {
		err = errors.Join(err, resp.Body.Close())
	}()

	data, err = io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("sandbox: read body %q: %w", path, err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("sandbox: read %q returned HTTP %d: %s", path, resp.StatusCode, strings.TrimSpace(string(data)))
	}
	return data, nil
}

// WriteFile calls PUT /v1/files/{path} to atomically write file bytes.
func (c *SandboxdClient) WriteFile(ctx context.Context, path string, data []byte) (err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, c.filesURL(path), bytes.NewReader(data))
	if err != nil {
		return fmt.Errorf("sandbox: build write request: %w", err)
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	c.applyAuth(req)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("sandbox: write %q: %w", path, err)
	}
	defer func() {
		err = errors.Join(err, resp.Body.Close())
	}()

	body, readErr := io.ReadAll(io.LimitReader(resp.Body, 8*1024))
	if readErr != nil {
		return fmt.Errorf("sandbox: read write response for %q: %w", path, readErr)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("sandbox: write %q returned HTTP %d: %s", path, resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return nil
}

// DeleteFile calls DELETE /v1/files/{path}.
func (c *SandboxdClient) DeleteFile(ctx context.Context, path string) (err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, c.filesURL(path), nil)
	if err != nil {
		return fmt.Errorf("sandbox: build delete request: %w", err)
	}
	c.applyAuth(req)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("sandbox: delete %q: %w", path, err)
	}
	defer func() {
		err = errors.Join(err, resp.Body.Close())
	}()

	body, readErr := io.ReadAll(io.LimitReader(resp.Body, 8*1024))
	if readErr != nil {
		return fmt.Errorf("sandbox: read delete response for %q: %w", path, readErr)
	}
	if resp.StatusCode != http.StatusNoContent && resp.StatusCode != http.StatusOK {
		return fmt.Errorf("sandbox: delete %q returned HTTP %d: %s", path, resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return nil
}

// ListFiles calls GET /v1/files/{path}?type=directory and decodes DirectoryListing.
func (c *SandboxdClient) ListFiles(ctx context.Context, path string, recursive bool) (entries []FileEntry, err error) {
	q := url.Values{}
	q.Set("type", "directory")
	if recursive {
		q.Set("recursive", "true")
	}
	u := c.filesURL(path) + "?" + q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, fmt.Errorf("sandbox: build list request: %w", err)
	}
	c.applyAuth(req)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("sandbox: list %q: %w", path, err)
	}
	defer func() {
		err = errors.Join(err, resp.Body.Close())
	}()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("sandbox: read list body %q: %w", path, err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("sandbox: list %q returned HTTP %d: %s", path, resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var listing DirectoryListing
	if err := json.Unmarshal(body, &listing); err != nil {
		return nil, fmt.Errorf("sandbox: decode directory listing for %q: %w", path, err)
	}
	return listing.Entries, nil
}

// ExtractTar calls PUT /v1/files/{destDir}?extract=tar to unpack a tar or tar.gz
// archive directly into destDir inside the sandbox.
func (c *SandboxdClient) ExtractTar(ctx context.Context, destDir string, tarData []byte) (err error) {
	u := c.filesURL(destDir) + "?extract=tar"
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, u, bytes.NewReader(tarData))
	if err != nil {
		return fmt.Errorf("sandbox: build extract tar request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-tar")
	c.applyAuth(req)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("sandbox: extract tar into %q: %w", destDir, err)
	}
	defer func() {
		err = errors.Join(err, resp.Body.Close())
	}()

	body, readErr := io.ReadAll(io.LimitReader(resp.Body, 8*1024))
	if readErr != nil {
		return fmt.Errorf("sandbox: read extract tar response for %q: %w", destDir, readErr)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("sandbox: extract tar into %q returned HTTP %d: %s", destDir, resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return nil
}

// Exec executes a command via gRPC process.v1.ProcessService/Start streaming RPC,
// collecting stdout, stderr and the terminal exit code.
func (c *SandboxdClient) Exec(ctx context.Context, req ExecRequest) (*ExecResult, error) {
	if len(req.Command) == 0 {
		return nil, errors.New("sandbox: command is required")
	}

	execCtx := ctx
	var cancel context.CancelFunc
	if req.Timeout > 0 {
		execCtx, cancel = context.WithTimeout(ctx, req.Timeout)
		defer cancel()
	}

	start := time.Now()
	stream, err := c.procClient.Start(execCtx, processv1.NewStartRequest(&processv1.ProcessConfig{
		Command: req.Command,
		EnvVars: req.Env,
		Cwd:     req.Cwd,
	}))
	if err != nil {
		return nil, fmt.Errorf("sandbox: start process %q: %w", req.Command[0], err)
	}

	var (
		stdout    bytes.Buffer
		stderr    bytes.Buffer
		processID int32
		exitSeen  bool
		exitCode  int
	)

	for {
		msg, recvErr := stream.Recv()
		if errors.Is(recvErr, io.EOF) {
			if !exitSeen {
				return nil, fmt.Errorf("sandbox: process stream ended without exit event: %w", io.ErrUnexpectedEOF)
			}
			return &ExecResult{
				ExitCode: exitCode,
				Stdout:   stdout.String(),
				Stderr:   stderr.String(),
				Duration: time.Since(start),
			}, nil
		}
		if recvErr != nil {
			if processID > 0 && execCtx.Err() != nil {
				sigCtx, sigCancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
				_, sigErr := c.procClient.SendSignal(sigCtx, processv1.NewSendSignalRequest(processID, processv1.SignalSIGTERM))
				sigCancel()
				if sigErr != nil {
					return nil, errors.Join(fmt.Errorf("sandbox: recv process stream: %w", recvErr), sigErr)
				}
			}
			return nil, fmt.Errorf("sandbox: recv process stream: %w", recvErr)
		}

		switch msg.EventKind() {
		case processv1.StartEventInit:
			processID = msg.GetProcessID()
		case processv1.StartEventStdout:
			_, _ = stdout.Write(msg.GetStdout())
		case processv1.StartEventStderr:
			_, _ = stderr.Write(msg.GetStderr())
		case processv1.StartEventExit:
			exitSeen = true
			exitCode = int(msg.GetExitCode())
		}
	}
}

func (c *SandboxdClient) applyAuth(req *http.Request) {
	if c.bearerToken != "" {
		req.Header.Set("Authorization", "Bearer "+c.bearerToken)
	}
}

func (c *SandboxdClient) filesURL(p string) string {
	trimmed := strings.TrimPrefix(strings.TrimSpace(p), "/")
	if trimmed == "" {
		return c.httpBaseURL + "/v1/files/"
	}
	parts := strings.Split(trimmed, "/")
	for i, seg := range parts {
		parts[i] = url.PathEscape(seg)
	}
	return c.httpBaseURL + "/v1/files/" + strings.Join(parts, "/")
}
