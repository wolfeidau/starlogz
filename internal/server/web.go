package server

import (
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"net/http"
	"strings"
)

// all: embeds ui/dist when it exists, which a fresh clone lacks.
//
//go:embed pages/index.html all:ui
var webFiles embed.FS

var pageTemplate = template.Must(template.ParseFS(webFiles, "pages/index.html"))

type assetManifest struct {
	Script string   `json:"script"`
	Styles []string `json:"styles"`
}

type pageData struct {
	Title string
	assetManifest
}

type webAssets struct {
	manifest    *assetManifest
	dist        fs.FS
	placeholder []byte
}

func loadWebAssets(fsys fs.FS) (*webAssets, error) {
	if fsys == nil {
		fsys = webFiles
	}

	data, err := fs.ReadFile(fsys, "ui/dist/manifest.json")
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("failed to read dashboard asset manifest: %w", err)
		}
		placeholder, pErr := fs.ReadFile(fsys, "ui/placeholder/index.html")
		if pErr != nil {
			return nil, fmt.Errorf("failed to read dashboard placeholder page: %w", pErr)
		}
		return &webAssets{placeholder: placeholder}, nil
	}

	var m assetManifest
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, fmt.Errorf("dashboard asset manifest invalid; run `mise exec -- bun run build`: %w", err)
	}
	if m.Script == "" {
		return nil, fmt.Errorf("dashboard asset manifest missing script; run `mise exec -- bun run build`")
	}
	dist, err := fs.Sub(fsys, "ui/dist")
	if err != nil {
		return nil, fmt.Errorf("failed to open dashboard assets: %w", err)
	}
	return &webAssets{manifest: &m, dist: dist}, nil
}

func (a *webAssets) pageHandler(title string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		if a.manifest == nil {
			_, _ = w.Write(a.placeholder)
			return
		}
		_ = pageTemplate.ExecuteTemplate(w, "index.html", pageData{Title: title, assetManifest: *a.manifest})
	}
}

func (a *webAssets) publicHandler() http.Handler {
	if a.dist == nil {
		return http.NotFoundHandler()
	}
	files := http.StripPrefix("/public/", http.FileServerFS(a.dist))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Filenames are content-hashed, so only the manifest that names them must revalidate.
		if r.URL.Path == "/public/manifest.json" {
			w.Header().Set("Cache-Control", "no-cache")
		} else if rel := strings.TrimPrefix(r.URL.Path, "/public/"); rel != "" {
			if info, err := fs.Stat(a.dist, rel); err == nil && !info.IsDir() {
				w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
			}
		}
		files.ServeHTTP(w, r)
	})
}
