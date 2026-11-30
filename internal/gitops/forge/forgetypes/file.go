package forgetypes

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"net/url"
	"path"
	"strings"

	"github.com/faberops/faber/internal/engine/sandbox"
)

// MaxSingleFileBytes bounds single repository file reads (for example .faber/rules.md).
const MaxSingleFileBytes = 1 << 20 // 1 MiB

// CleanRepoPath validates and normalizes a repository-relative file path.
func CleanRepoPath(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", errors.New("forge: file path is required")
	}
	if strings.HasPrefix(trimmed, "/") || strings.Contains(trimmed, `\`) {
		return "", fmt.Errorf("forge: file path %q must be relative without leading slash or backslash", raw)
	}
	cleaned := path.Clean(trimmed)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.Contains(cleaned, "/../") {
		return "", fmt.Errorf("forge: file path %q must not contain path traversal", raw)
	}
	return cleaned, nil
}

// EscapeRepoPath percent-encodes each path segment while preserving "/" separators.
func EscapeRepoPath(cleaned string) string {
	parts := strings.Split(cleaned, "/")
	for i, part := range parts {
		parts[i] = url.PathEscape(part)
	}
	return strings.Join(parts, "/")
}

// ExtractFileFromBundle extracts targetPath from bundle.Files or bundle.Archive
// (supporting both tar.gz and uncompressed tar). Missing files return (nil, false, nil).
func ExtractFileFromBundle(bundle *sandbox.RepoBundle, targetPath string) ([]byte, bool, error) {
	if bundle == nil {
		return nil, false, nil
	}
	cleaned, err := CleanRepoPath(targetPath)
	if err != nil {
		return nil, false, err
	}
	for k, v := range bundle.Files {
		entryPath := strings.TrimPrefix(path.Clean(strings.TrimPrefix(k, "./")), "/")
		if entryPath == cleaned {
			out := append([]byte(nil), v...)
			if len(out) > MaxSingleFileBytes {
				out = out[:MaxSingleFileBytes]
			}
			return out, true, nil
		}
	}
	if len(bundle.Archive) == 0 {
		return nil, false, nil
	}
	return ExtractFileFromTarGz(bundle.Archive, cleaned)
}

// ExtractFileFromTarGz scans a tar.gz or uncompressed tar repository archive (matching either exact
// relative path or <topdir>/<path>) and returns up to MaxSingleFileBytes of the
// matching regular file. Missing files return (nil, false, nil).
func ExtractFileFromTarGz(archive []byte, targetPath string) (data []byte, found bool, err error) {
	if len(archive) == 0 {
		return nil, false, nil
	}
	cleaned, err := CleanRepoPath(targetPath)
	if err != nil {
		return nil, false, err
	}

	var r io.Reader = bytes.NewReader(archive)
	if len(archive) >= 2 && archive[0] == 0x1f && archive[1] == 0x8b {
		gzr, gzErr := gzip.NewReader(bytes.NewReader(archive))
		if gzErr != nil {
			return nil, false, fmt.Errorf("forge: open repo archive gzip: %w", gzErr)
		}
		defer func() {
			err = errors.Join(err, gzr.Close())
		}()
		r = gzr
	}

	tr := tar.NewReader(r)
	for {
		hdr, nextErr := tr.Next()
		if errors.Is(nextErr, io.EOF) {
			return nil, false, nil
		}
		if nextErr != nil {
			return nil, false, fmt.Errorf("forge: read repo archive tar: %w", nextErr)
		}
		if hdr.Typeflag != tar.TypeReg {
			continue
		}
		entryPath := strings.TrimPrefix(path.Clean(strings.TrimPrefix(hdr.Name, "./")), "/")
		if matchesArchivePath(entryPath, cleaned) {
			raw, readErr := io.ReadAll(io.LimitReader(tr, MaxSingleFileBytes+1))
			if readErr != nil {
				return nil, false, fmt.Errorf("forge: read archive entry %q: %w", cleaned, readErr)
			}
			if len(raw) > MaxSingleFileBytes {
				raw = raw[:MaxSingleFileBytes]
			}
			return raw, true, nil
		}
	}
}

func matchesArchivePath(entryPath, cleanedTarget string) bool {
	if entryPath == cleanedTarget {
		return true
	}
	if idx := strings.IndexByte(entryPath, '/'); idx >= 0 && idx+1 < len(entryPath) {
		return entryPath[idx+1:] == cleanedTarget
	}
	return false
}
