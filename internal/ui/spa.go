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

	if ct := mime.TypeByExtension(filepath.Ext(name)); ct != "" {
		w.Header().Set("Content-Type", ct)
	} else if name == "index.html" {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
	}
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if immutable {
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	} else {
		w.Header().Set("Cache-Control", "no-cache")
	}

	http.ServeContent(w, r, name, time.Time{}, bytes.NewReader(data))
}
