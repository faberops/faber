package sandbox

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"strings"
	"testing"
)

func TestPrepareRepoBundlePacksReadOnlyContextFilesSeparately(t *testing.T) {
	t.Parallel()

	prepared, err := PrepareRepoBundle(&RepoBundle{
		Files: map[string][]byte{
			"kubernetes/apps/app/helmrelease.yaml": []byte("kind: HelmRelease\n"),
		},
		ReadOnlyContextFiles: map[string][]byte{
			"release-notes.md": []byte("# Release notes\n> Untrusted upstream text.\n"),
		},
	})
	if err != nil {
		t.Fatalf("PrepareRepoBundle: %v", err)
	}
	if _, leaked := prepared.BaseFiles[".faber-context/release-notes.md"]; leaked {
		t.Fatal("read-only context file must not appear in BaseFiles")
	}
	if len(prepared.ContextTarGz) == 0 {
		t.Fatal("expected non-empty ContextTarGz for ReadOnlyContextFiles")
	}

	gz, err := gzip.NewReader(bytes.NewReader(prepared.ContextTarGz))
	if err != nil {
		t.Fatalf("open ContextTarGz: %v", err)
	}
	defer func() {
		if closeErr := gz.Close(); closeErr != nil {
			t.Errorf("close gzip reader: %v", closeErr)
		}
	}()

	tr := tar.NewReader(gz)
	found := false
	for {
		hdr, nextErr := tr.Next()
		if nextErr == io.EOF {
			break
		}
		if nextErr != nil {
			t.Fatalf("read ContextTarGz: %v", nextErr)
		}
		if hdr.Name == ".faber-context/release-notes.md" {
			found = true
			if hdr.Mode != 0o444 {
				t.Fatalf("context file mode = %#o, want 0444", hdr.Mode)
			}
			body, readErr := io.ReadAll(tr)
			if readErr != nil {
				t.Fatalf("read context entry: %v", readErr)
			}
			if !strings.Contains(string(body), "Untrusted upstream text") {
				t.Fatalf("unexpected context body: %q", string(body))
			}
		}
	}
	if !found {
		t.Fatal("expected .faber-context/release-notes.md inside ContextTarGz")
	}
}

type mockContextSandboxClient struct {
	files   map[string][]byte
	entries []FileEntry
}

func (m *mockContextSandboxClient) Health(context.Context) error { return nil }
func (m *mockContextSandboxClient) ReadFile(_ context.Context, p string) ([]byte, error) {
	return append([]byte(nil), m.files[p]...), nil
}
func (m *mockContextSandboxClient) WriteFile(context.Context, string, []byte) error { return nil }
func (m *mockContextSandboxClient) DeleteFile(context.Context, string) error        { return nil }
func (m *mockContextSandboxClient) ListFiles(context.Context, string, bool) ([]FileEntry, error) {
	return m.entries, nil
}
func (m *mockContextSandboxClient) ExtractTar(context.Context, string, []byte) error { return nil }
func (m *mockContextSandboxClient) Exec(context.Context, ExecRequest) (*ExecResult, error) {
	return &ExecResult{ExitCode: 0}, nil
}
func (m *mockContextSandboxClient) Close() error { return nil }

func TestExtractDiffExcludesFaberContextFiles(t *testing.T) {
	t.Parallel()

	mockClient := &mockContextSandboxClient{
		files: map[string][]byte{
			"/workspace/app.yaml":                        []byte("kind: ConfigMap\n"),
			"/workspace/.faber-context/release-notes.md": []byte("# Release notes\n"),
		},
		entries: []FileEntry{
			{Name: "app.yaml", Type: "file"},
			{Name: ".faber-context/release-notes.md", Type: "file"},
		},
	}

	sess := &Session{
		workspaceDir: "/workspace",
		client:       mockClient,
		baseFiles: map[string][]byte{
			"app.yaml": []byte("kind: ConfigMap\n"),
		},
	}

	diff, err := sess.ExtractDiff(context.Background())
	if err != nil {
		t.Fatalf("ExtractDiff: %v", err)
	}
	if diff.ChangedFiles != 0 || len(diff.Additions) != 0 || len(diff.Deletions) != 0 {
		t.Fatalf("expected .faber-context/release-notes.md to be excluded from diff, got %+v", diff)
	}
}
