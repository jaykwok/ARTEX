package server

import (
	"io/fs"
	"net/http"
	"path"
	"strings"
)

func staticUI(root fs.FS) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, http.StatusText(http.StatusMethodNotAllowed), http.StatusMethodNotAllowed)
			return
		}
		p := strings.TrimPrefix(path.Clean(r.URL.Path), "/")
		if p == "" {
			p = "index.html"
		}
		if strings.HasPrefix(p, "assets/") {
			if serveFileIfExists(w, r, root, p, "public, max-age=31536000, immutable") {
				return
			}
			http.NotFound(w, r)
			return
		}
		cacheControl := ""
		if strings.HasSuffix(p, ".html") {
			cacheControl = "no-cache"
		}
		if serveFileIfExists(w, r, root, p, cacheControl) {
			return
		}
		if path.Ext(p) != "" || p == "assets" || strings.HasPrefix(p, "_next/") {
			http.NotFound(w, r)
			return
		}
		// Older exported bundles have a separate HTML document for each route.
		for _, candidate := range []string{p + "/index.html", p + ".html"} {
			if serveFileIfExists(w, r, root, candidate, "no-cache") {
				return
			}
		}
		w.Header().Set("Cache-Control", "no-cache")
		http.ServeFileFS(w, r, root, "index.html")
	})
}

// serveFileIfExists serves name from fsys when it exists as a regular file.
func serveFileIfExists(w http.ResponseWriter, r *http.Request, fsys fs.FS, name, cacheControl string) bool {
	f, err := fsys.Open(name)
	if err != nil {
		return false
	}
	st, statErr := f.Stat()
	_ = f.Close()
	if statErr != nil || st.IsDir() {
		return false
	}
	if cacheControl != "" {
		w.Header().Set("Cache-Control", cacheControl)
	}
	http.ServeFileFS(w, r, fsys, name)
	return true
}
