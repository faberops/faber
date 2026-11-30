// Package sandboxtest provides an in-process mock sandboxd server implementing
// both the HTTP /v1/health + /v1/files FilesystemService and the gRPC
// process.v1.ProcessService streaming exec API backed by a temporary directory.
package sandboxtest

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/faberops/faber/internal/engine/sandbox"
	"github.com/faberops/faber/internal/engine/sandbox/processv1"
)

// MockSandboxd serves the sandboxd HTTP REST FilesystemService and gRPC
// process.v1.ProcessService against an isolated local root directory.
type MockSandboxd struct {
	RootDir    string
	HTTPServer *httptest.Server
	GRPCServer *grpc.Server
	GRPCAddr   string

	listener  net.Listener
	healthy   atomic.Bool
	nextPID   atomic.Int32
	mu        sync.Mutex
	execCalls [][]string
}

// NewMockSandboxd starts a mock sandboxd HTTP + gRPC pair rooted at rootDir
// (mirroring real sandboxd v1.0.12 where --root-dir is /workspace directly).
func NewMockSandboxd(rootDir string) (*MockSandboxd, error) {
	if err := os.MkdirAll(rootDir, 0o750); err != nil {
		return nil, fmt.Errorf("create mock sandbox root: %w", err)
	}

	m := &MockSandboxd{RootDir: rootDir}
	m.healthy.Store(true)

	m.HTTPServer = httptest.NewServer(http.HandlerFunc(m.handleHTTP))

	lis, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		m.HTTPServer.Close()
		return nil, fmt.Errorf("listen mock gRPC: %w", err)
	}
	m.listener = lis
	m.GRPCAddr = lis.Addr().String()
	m.GRPCServer = grpc.NewServer()
	processv1.RegisterProcessServiceServer(m.GRPCServer, m)

	go func() {
		if serveErr := m.GRPCServer.Serve(lis); serveErr != nil && !errors.Is(serveErr, grpc.ErrServerStopped) {
			_ = serveErr
		}
	}()

	return m, nil
}

// Close stops both the HTTP and gRPC servers.
func (m *MockSandboxd) Close() {
	if m.GRPCServer != nil {
		m.GRPCServer.Stop()
	}
	if m.listener != nil {
		if err := m.listener.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			_ = err
		}
	}
	if m.HTTPServer != nil {
		m.HTTPServer.Close()
	}
}

// SetHealthy toggles the HTTP /v1/health response.
func (m *MockSandboxd) SetHealthy(ok bool) {
	m.healthy.Store(ok)
}

// EndpointResolver returns an EndpointResolver targeting this MockSandboxd.
func (m *MockSandboxd) EndpointResolver() sandbox.EndpointResolver {
	return func(_ string, _, _ int) (string, string) {
		return m.HTTPServer.URL, m.GRPCAddr
	}
}

// ExecCalls returns a copy of all commands received by ProcessService.
func (m *MockSandboxd) ExecCalls() [][]string {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([][]string, len(m.execCalls))
	for i, c := range m.execCalls {
		out[i] = append([]string(nil), c...)
	}
	return out
}

func (m *MockSandboxd) handleHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/v1/health" {
		if !m.healthy.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			writeBestEffort(w, []byte(`{"code":"UNAVAILABLE","message":"starting"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		writeBestEffort(w, []byte(`{"status":"ok","uptime_seconds":1}`))
		return
	}

	if !strings.HasPrefix(r.URL.Path, "/v1/files/") {
		http.NotFound(w, r)
		return
	}
	rawRel := strings.TrimPrefix(r.URL.Path, "/v1/files/")
	decoded, err := url.PathUnescape(rawRel)
	if err != nil {
		http.Error(w, "invalid path", http.StatusBadRequest)
		return
	}

	target, err := m.resolveInsideRoot(decoded)
	if err != nil {
		http.Error(w, err.Error(), http.StatusForbidden)
		return
	}

	switch r.Method {
	case http.MethodGet:
		m.handleGetFile(w, r, target, "/"+strings.TrimPrefix(decoded, "/"))
	case http.MethodPut:
		m.handlePutFile(w, r, target)
	case http.MethodDelete:
		m.handleDeleteFile(w, target)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (m *MockSandboxd) handleGetFile(w http.ResponseWriter, r *http.Request, target, displayPath string) {
	info, err := os.Stat(target)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	wantType := r.URL.Query().Get("type")
	if info.IsDir() {
		if wantType == "file" {
			http.Error(w, "path is directory", http.StatusConflict)
			return
		}
		recursive := r.URL.Query().Get("recursive") == "true"
		entries, listErr := listDirEntries(target, recursive)
		if listErr != nil {
			http.Error(w, listErr.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if encErr := json.NewEncoder(w).Encode(sandbox.DirectoryListing{
			Path:    displayPath,
			Entries: entries,
		}); encErr != nil {
			http.Error(w, encErr.Error(), http.StatusInternalServerError)
		}
		return
	}

	if wantType == "directory" {
		http.Error(w, "path is file", http.StatusConflict)
		return
	}
	data, err := os.ReadFile(target) // #nosec G304 -- path confined by resolveInsideRoot
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	writeBestEffort(w, data)
}

func writeBestEffort(w http.ResponseWriter, data []byte) {
	if _, err := w.Write(data); err != nil {
		return
	}
}

func (m *MockSandboxd) handlePutFile(w http.ResponseWriter, r *http.Request, target string) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if r.URL.Query().Get("extract") == "tar" {
		if err := extractTarToDir(body, target); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}

	if err := os.MkdirAll(filepath.Dir(target), 0o750); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if err := os.WriteFile(target, body, 0o600); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (m *MockSandboxd) handleDeleteFile(w http.ResponseWriter, target string) {
	if _, err := os.Lstat(target); errors.Is(err, os.ErrNotExist) {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	if err := os.RemoveAll(target); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (m *MockSandboxd) resolveInsideRoot(rel string) (string, error) {
	clean := filepath.Clean("/" + rel)
	full := filepath.Join(m.RootDir, clean)
	absRoot, err := filepath.Abs(m.RootDir)
	if err != nil {
		return "", err
	}
	absFull, err := filepath.Abs(full)
	if err != nil {
		return "", err
	}
	if absFull != absRoot && !strings.HasPrefix(absFull, absRoot+string(filepath.Separator)) {
		return "", errors.New("path escapes sandbox root")
	}
	return absFull, nil
}

// Start implements processv1.ProcessServiceServer streaming exec.
func (m *MockSandboxd) Start(req *processv1.StartRequest, stream grpc.ServerStreamingServer[processv1.StartResponse]) error {
	cfg := req.GetConfig()
	if cfg == nil || len(cfg.Command) == 0 {
		return status.Error(codes.InvalidArgument, "command is required")
	}
	m.mu.Lock()
	m.execCalls = append(m.execCalls, append([]string(nil), cfg.Command...))
	m.mu.Unlock()

	pid := m.nextPID.Add(1)
	if err := stream.Send(processv1.NewStartResponseInit(pid)); err != nil {
		return err
	}

	exitCode, stdout, stderr := m.runLocalCommand(stream.Context(), cfg)
	if len(stdout) > 0 {
		if err := stream.Send(processv1.NewStartResponseStdout(stdout)); err != nil {
			return err
		}
	}
	if len(stderr) > 0 {
		if err := stream.Send(processv1.NewStartResponseStderr(stderr)); err != nil {
			return err
		}
	}
	return stream.Send(processv1.NewStartResponseExit(int32(exitCode))) // #nosec G115 -- exit code fits int32
}

// Execute implements processv1.ProcessServiceServer synchronous exec.
func (m *MockSandboxd) Execute(ctx context.Context, req *processv1.ExecuteRequest) (*processv1.ExecuteResponse, error) {
	cfg := req.GetConfig()
	if cfg == nil || len(cfg.Command) == 0 {
		return nil, status.Error(codes.InvalidArgument, "command is required")
	}
	exitCode, stdout, stderr := m.runLocalCommand(ctx, cfg)
	return processv1.NewExecuteResponse(int32(exitCode), stdout, stderr), nil // #nosec G115 -- exit code fits int32
}

// SendSignal implements processv1.ProcessServiceServer.
func (m *MockSandboxd) SendSignal(_ context.Context, _ *processv1.SendSignalRequest) (*processv1.SendSignalResponse, error) {
	return &processv1.SendSignalResponse{}, nil
}

func (m *MockSandboxd) runLocalCommand(ctx context.Context, cfg *processv1.ProcessConfig) (int, []byte, []byte) {
	cwd := m.RootDir
	if cfg.Cwd != "" {
		resolved, err := m.resolveInsideRoot(cfg.Cwd)
		if err != nil {
			return 1, nil, []byte(err.Error())
		}
		cwd = resolved
	}

	cmd := exec.CommandContext(ctx, cfg.Command[0], cfg.Command[1:]...) // #nosec G204 -- local test mock server
	cmd.Dir = cwd
	env := []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + m.RootDir,
	}
	for k, v := range cfg.EnvVars {
		env = append(env, k+"="+v)
	}
	cmd.Env = env

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return exitErr.ExitCode(), stdout.Bytes(), stderr.Bytes()
		}
		return 1, stdout.Bytes(), append(stderr.Bytes(), []byte(err.Error())...)
	}
	return 0, stdout.Bytes(), stderr.Bytes()
}

func listDirEntries(dir string, recursive bool) ([]sandbox.FileEntry, error) {
	var out []sandbox.FileEntry
	if !recursive {
		items, err := os.ReadDir(dir)
		if err != nil {
			return nil, err
		}
		for _, item := range items {
			info, err := item.Info()
			if err != nil {
				continue
			}
			kind := "file"
			if info.IsDir() {
				kind = "directory"
			}
			out = append(out, sandbox.FileEntry{
				Name:       item.Name(),
				Size:       info.Size(),
				Type:       kind,
				ModifiedAt: info.ModTime().UTC().Format(time.RFC3339Nano),
				Mode:       fmt.Sprintf("%04o", info.Mode().Perm()),
			})
		}
		sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
		return out, nil
	}

	err := filepath.WalkDir(dir, func(p string, d os.DirEntry, walkErr error) error {
		if walkErr != nil || p == dir {
			return walkErr
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		kind := "file"
		if info.IsDir() {
			kind = "directory"
		}
		out = append(out, sandbox.FileEntry{
			Name:       filepath.ToSlash(rel),
			Size:       info.Size(),
			Type:       kind,
			ModifiedAt: info.ModTime().UTC().Format(time.RFC3339Nano),
			Mode:       fmt.Sprintf("%04o", info.Mode().Perm()),
		})
		return nil
	})
	return out, err
}

func extractTarToDir(data []byte, destDir string) (err error) {
	if err := os.MkdirAll(destDir, 0o750); err != nil {
		return err
	}
	var r io.Reader = bytes.NewReader(data)
	if len(data) >= 2 && data[0] == 0x1f && data[1] == 0x8b {
		gz, gzErr := gzip.NewReader(bytes.NewReader(data))
		if gzErr != nil {
			return gzErr
		}
		defer func() {
			err = errors.Join(err, gz.Close())
		}()
		r = gz
	}
	tr := tar.NewReader(r)
	absDest, err := filepath.Abs(destDir)
	if err != nil {
		return err
	}
	for {
		hdr, nextErr := tr.Next()
		if errors.Is(nextErr, io.EOF) {
			return nil
		}
		if nextErr != nil {
			return nextErr
		}
		clean := filepath.Clean(hdr.Name)
		if clean == "." || strings.HasPrefix(clean, "..") || filepath.IsAbs(clean) {
			return fmt.Errorf("invalid tar path %q", hdr.Name)
		}
		target := filepath.Join(absDest, clean)
		if !strings.HasPrefix(target, absDest+string(filepath.Separator)) {
			return fmt.Errorf("tar path escapes target %q", hdr.Name)
		}
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o750); err != nil {
				return err
			}
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(target), 0o750); err != nil {
				return err
			}
			body, err := io.ReadAll(tr)
			if err != nil {
				return err
			}
			if err := os.WriteFile(target, body, 0o600); err != nil {
				return err
			}
		}
	}
}
