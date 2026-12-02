package sandbox

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"path"
	"sort"
	"strings"
)

const (
	maxArchiveEntries = 50000
	maxArchiveBytes   = 128 * 1024 * 1024 // 128 MiB uncompressed cap
	// FaberContextDir is the workspace-relative directory for controller-mounted
	// read-only evidence files (for example /workspace/.faber-context/release-notes.md).
	FaberContextDir = ".faber-context"
)

// CommitHistoryEntry represents one recent repository commit injected into the
// offline sandbox so Layer 2 git log works with zero credentials or network egress.
type CommitHistoryEntry struct {
	SHA     string
	Author  string
	Date    string
	Message string
	Files   []string
}

// RepoBundle holds the operator-fetched repository snapshot and recent commit
// metadata injected into /workspace without passing credentials to the sandbox.
type RepoBundle struct {
	// Archive is a tar or tar.gz archive of the repository tree.
	Archive []byte
	// Files optionally supplies a direct path-to-content map (used in tests or
	// synthetic snapshots when Archive is empty).
	Files map[string][]byte
	// BaseCommitSHA is the base commit OID of the snapshot.
	BaseCommitSHA string
	// DefaultBranch is the base branch name (for example "main").
	DefaultBranch string
	// RecentCommits provides historical commits (newest or oldest first) for
	// offline Layer 2 git log inspection.
	RecentCommits []CommitHistoryEntry
	// ReadOnlyContextFiles supplies operator-fetched read-only evidence files
	// mounted under /workspace/.faber-context/ (for example release-notes.md).
	// They are extracted with 0444 permissions and excluded from diff extraction
	// and offline git commits so they never leak into proposed PR diffs.
	ReadOnlyContextFiles map[string][]byte
}

// PreparedBundle holds the normalized tar.gz ready for PUT /v1/files/workspace?extract=tar
// plus the operator-side baseline file map for diffing and protected-pod checks.
type PreparedBundle struct {
	TarGz        []byte
	ContextTarGz []byte
	BaseFiles    map[string][]byte
	HasGitDir    bool
}

// PrepareRepoBundle unpacks and validates a RepoBundle, strips GitHub's single
// top-level tarball prefix when present, records baseline file contents on the
// operator side and emits a clean tar.gz archive for sandbox injection.
func PrepareRepoBundle(bundle *RepoBundle) (*PreparedBundle, error) {
	if bundle == nil {
		return &PreparedBundle{BaseFiles: map[string][]byte{}}, nil
	}

	rawFiles := make(map[string][]byte)
	hasGitDir := false

	switch {
	case len(bundle.Archive) > 0:
		extracted, gitFound, err := unpackArchive(bundle.Archive)
		if err != nil {
			return nil, err
		}
		rawFiles = extracted
		hasGitDir = gitFound
	case len(bundle.Files) > 0:
		for rel, content := range bundle.Files {
			clean, err := sanitizeRepoRelPath(rel)
			if err != nil {
				return nil, fmt.Errorf("sandbox: invalid bundle file path %q: %w", rel, err)
			}
			if clean == ".git" || strings.HasPrefix(clean, ".git/") {
				hasGitDir = true
			}
			rawFiles[clean] = append([]byte(nil), content...)
		}
	}

	var tarGz []byte
	if len(rawFiles) > 0 {
		var err error
		tarGz, err = packTarGz(rawFiles)
		if err != nil {
			return nil, err
		}
	}

	var contextTarGz []byte
	if len(bundle.ReadOnlyContextFiles) > 0 {
		ctxFiles := make(map[string][]byte, len(bundle.ReadOnlyContextFiles))
		for rel, content := range bundle.ReadOnlyContextFiles {
			trimmed := strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(rel), "/"), "./")
			trimmed = strings.TrimPrefix(trimmed, FaberContextDir+"/")
			clean, err := sanitizeRepoRelPath(trimmed)
			if err != nil {
				return nil, fmt.Errorf("sandbox: invalid read-only context file path %q: %w", rel, err)
			}
			ctxFiles[FaberContextDir+"/"+clean] = append([]byte(nil), content...)
		}
		var err error
		contextTarGz, err = packTarGzWithMode(ctxFiles, 0o444)
		if err != nil {
			return nil, err
		}
	}

	baseFiles := make(map[string][]byte, len(rawFiles))
	for k, v := range rawFiles {
		if k == ".git" || strings.HasPrefix(k, ".git/") || k == FaberContextDir || strings.HasPrefix(k, FaberContextDir+"/") {
			continue
		}
		baseFiles[k] = v
	}

	return &PreparedBundle{
		TarGz:        tarGz,
		ContextTarGz: contextTarGz,
		BaseFiles:    baseFiles,
		HasGitDir:    hasGitDir,
	}, nil
}

type archiveEntry struct {
	name string
	body []byte
}

func unpackArchive(data []byte) (files map[string][]byte, hasGitDir bool, err error) {
	var r io.Reader = bytes.NewReader(data)
	if len(data) >= 2 && data[0] == 0x1f && data[1] == 0x8b {
		gz, gzErr := gzip.NewReader(bytes.NewReader(data))
		if gzErr != nil {
			return nil, false, fmt.Errorf("sandbox: open gzip archive: %w", gzErr)
		}
		defer func() {
			err = errors.Join(err, gz.Close())
		}()
		r = gz
	}

	tr := tar.NewReader(r)
	var entries []archiveEntry
	var totalBytes int64

	for {
		hdr, nextErr := tr.Next()
		if errors.Is(nextErr, io.EOF) {
			break
		}
		if nextErr != nil {
			return nil, false, fmt.Errorf("sandbox: read tar archive: %w", nextErr)
		}
		if hdr.Typeflag == tar.TypeXGlobalHeader || hdr.Typeflag == tar.TypeXHeader || hdr.Typeflag == tar.TypeDir {
			continue
		}
		if hdr.Typeflag != tar.TypeReg {
			// Skip symlinks or special files during archive ingestion to keep
			// baseline snapshots free of symlink escapes.
			continue
		}
		if len(entries) >= maxArchiveEntries {
			return nil, false, fmt.Errorf("sandbox: archive exceeds maximum %d file entries", maxArchiveEntries)
		}
		body, readErr := io.ReadAll(io.LimitReader(tr, maxArchiveBytes-totalBytes+1))
		if readErr != nil {
			return nil, false, fmt.Errorf("sandbox: read tar entry %q: %w", hdr.Name, readErr)
		}
		totalBytes += int64(len(body))
		if totalBytes > maxArchiveBytes {
			return nil, false, fmt.Errorf("sandbox: archive exceeds maximum %d uncompressed bytes", maxArchiveBytes)
		}
		entries = append(entries, archiveEntry{name: hdr.Name, body: body})
	}

	stripPrefix := detectSingleRootPrefix(entries)
	files = make(map[string][]byte, len(entries))
	for _, e := range entries {
		name := strings.TrimPrefix(e.name, "./")
		name = strings.TrimPrefix(name, "/")
		if stripPrefix != "" {
			name = strings.TrimPrefix(name, stripPrefix)
		}
		if name == "" {
			continue
		}
		clean, cleanErr := sanitizeRepoRelPath(name)
		if cleanErr != nil {
			return nil, false, fmt.Errorf("sandbox: archive entry %q: %w", e.name, cleanErr)
		}
		if clean == ".git" || strings.HasPrefix(clean, ".git/") {
			hasGitDir = true
		}
		files[clean] = e.body
	}
	return files, hasGitDir, nil
}

func detectSingleRootPrefix(entries []archiveEntry) string {
	if len(entries) == 0 {
		return ""
	}
	var prefix string
	for _, e := range entries {
		n := strings.TrimPrefix(strings.TrimPrefix(e.name, "./"), "/")
		idx := strings.IndexByte(n, '/')
		if idx <= 0 {
			return ""
		}
		root := n[:idx+1]
		// Do not strip common repo top-level directories like kubernetes/ or .git/.
		if root == ".git/" || root == "kubernetes/" || root == ".github/" || root == "flux/" || root == "talos/" {
			return ""
		}
		if prefix == "" {
			prefix = root
		} else if prefix != root {
			return ""
		}
	}
	return prefix
}

// packTarGz creates a deterministic gzip-compressed tar archive from files.
func packTarGz(files map[string][]byte) ([]byte, error) {
	return packTarGzWithMode(files, 0o644)
}

func packTarGzWithMode(files map[string][]byte, mode int64) ([]byte, error) {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)

	keys := make([]string, 0, len(files))
	for k := range files {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	for _, k := range keys {
		data := files[k]
		hdr := &tar.Header{
			Name:     k,
			Mode:     mode,
			Size:     int64(len(data)),
			Typeflag: tar.TypeReg,
		}
		if err := tw.WriteHeader(hdr); err != nil {
			return nil, errors.Join(fmt.Errorf("sandbox: write tar header %q: %w", k, err), tw.Close(), gz.Close())
		}
		if _, err := tw.Write(data); err != nil {
			return nil, errors.Join(fmt.Errorf("sandbox: write tar body %q: %w", k, err), tw.Close(), gz.Close())
		}
	}
	if err := tw.Close(); err != nil {
		return nil, errors.Join(fmt.Errorf("sandbox: close tar writer: %w", err), gz.Close())
	}
	if err := gz.Close(); err != nil {
		return nil, fmt.Errorf("sandbox: close gzip writer: %w", err)
	}
	return buf.Bytes(), nil
}

// sanitizeRepoRelPath validates and cleans a repository-relative POSIX path,
// rejecting absolute paths, backslashes, NUL bytes and parent directory escapes.
func sanitizeRepoRelPath(raw string) (string, error) {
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
