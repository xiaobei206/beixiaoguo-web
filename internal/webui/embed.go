package webui

import (
	"embed"
	"io/fs"
	"net/http"
	"strconv"
)

//go:embed index.html manifest.webmanifest assets/*
var embedded embed.FS

// Handler returns the embedded, same-origin web application.
func Handler() http.Handler {
	root, err := fs.Sub(embedded, ".")
	if err != nil {
		panic(err)
	}
	files := http.FileServer(http.FS(root))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/favicon.ico" && (r.Method == http.MethodGet || r.Method == http.MethodHead) {
			if icon, err := embedded.ReadFile("assets/icon-192.png"); err == nil {
				w.Header().Set("Content-Type", "image/png")
				w.Header().Set("Cache-Control", "public, max-age=604800")
				w.Header().Set("Content-Length", strconv.Itoa(len(icon)))
				w.WriteHeader(http.StatusOK)
				if r.Method == http.MethodGet {
					_, _ = w.Write(icon)
				}
				return
			}
		}
		if r.URL.Path == "/manifest.webmanifest" {
			w.Header().Set("Content-Type", "application/manifest+json")
			w.Header().Set("Cache-Control", "no-cache")
		}
		files.ServeHTTP(w, r)
	})
}
