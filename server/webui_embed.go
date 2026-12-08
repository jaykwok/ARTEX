//go:build embedui

package server

import (
	"embed"
	"io/fs"
	"net/http"
)

// HasEmbeddedUI reports whether the static SPA bundle is embedded in this binary.
const HasEmbeddedUI = true

// webuiDist holds the Vite static SPA bundle (built with
// `cd web && npm run build:static`, then copied into server/webui/dist). Compiled
// into the binary only when building with `-tags embedui`.
//
//go:embed all:webui/dist
var webuiDist embed.FS

// webuiHandler serves the embedded SPA. Public (no JWT) — auth is enforced
// client-side and on /api. Serves exact static files and falls back to
// index.html for client-side React Router paths.
func (s *Server) webuiHandler() http.Handler {
	root, err := fs.Sub(webuiDist, "webui/dist")
	if err != nil {
		panic(err)
	}
	return staticUI(root)
}
