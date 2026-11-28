package ui

import (
	"bytes"
	"io/fs"
	"mime"
	"net/http"
	"path"
	"path/filepath"
	"strings"
	"time"
)

func newSPAHandler(webFS fs.FS) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, http.StatusText(http.StatusMethodNotAllowed), http.StatusMethodNotAllowed)
			return
		}

		cleaned := path.Clean("/" + r.URL.Path)
		rel := strings.TrimPrefix(cleaned, "/")
		if rel == "" || rel == "." {
			serveEmbeddedFile(w, r, webFS, "index.html", false)
			return
		}

		if info, err := fs.Stat(webFS, rel); err == nil && !info.IsDir() {
			immutable := strings.HasPrefix(rel, "assets/")
			serveEmbeddedFile(w, r, webFS, rel, immutable)
			return
		}

		// Do not serve index.html for missing hashed static assets.
		if strings.HasPrefix(rel, "assets/") || strings.Contains(path.Base(rel), ".") {
			http.NotFound(w, r)
			return
		}

		serveEmbeddedFile(w, r, webFS, "index.html", false)
	})
}

func serveEmbeddedFile(w http.ResponseWriter, r *http.Request, webFS fs.FS, name string, immutable bool) {
	data, err := fs.ReadFile(webFS, name)
	if err != nil {
		http.NotFound(w, r)
		return
	}

	if ct := staticContentType(name); ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if immutable {
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	} else {
		w.Header().Set("Cache-Control", "no-cache")
	}

	http.ServeContent(w, r, name, time.Time{}, bytes.NewReader(data))
}

func staticContentType(name string) string {
	ext := strings.ToLower(filepath.Ext(name))
	switch ext {
	case ".woff2":
		return "font/woff2"
	case ".woff":
		return "font/woff"
	case ".js", ".mjs":
		return "text/javascript; charset=utf-8"
	case ".css":
		return "text/css; charset=utf-8"
	case ".svg":
		return "image/svg+xml"
	case ".html":
		return "text/html; charset=utf-8"
	case ".txt":
		return "text/plain; charset=utf-8"
	}
	if ct := mime.TypeByExtension(ext); ct != "" {
		return ct
	}
	if name == "index.html" {
		return "text/html; charset=utf-8"
	}
	return ""
}
