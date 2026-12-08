//go:build !embedui

package server

import "net/http"

// HasEmbeddedUI reports whether the static SPA bundle is embedded in this binary.
const HasEmbeddedUI = false

// webuiHandler is the no-embed stub (default build). The frontend is NOT bundled
// into this binary — run it separately with `cd web && npm run dev` during
// development. Build the bundled single-binary with:
//
//	cd web && npm run build:static     # produces web/out
//	mkdir -p server/webui/dist && cp -R web/out/. server/webui/dist/
//	go build -tags embedui ./cmd/artex
func (s *Server) webuiHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "前端未内嵌到此二进制（开发用 vite dev；发布用 -tags embedui 构建）", http.StatusNotFound)
	})
}
