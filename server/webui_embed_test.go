//go:build embedui

package server

import (
	"bytes"
	"net/http/httptest"
	"testing"
)

func TestEmbeddedUIDeepLink(t *testing.T) {
	want, err := webuiDist.ReadFile("webui/dist/index.html")
	if err != nil || len(want) == 0 {
		t.Fatalf("read embedded index: bytes=%d err=%v", len(want), err)
	}
	// A client-only path with no exported HTML should return the embedded shell.
	w := httptest.NewRecorder()
	new(Server).webuiHandler().ServeHTTP(w, httptest.NewRequest("GET", "/ui-smoke/deep-link?tab=history", nil))
	if w.Code != 200 || w.Header().Get("Cache-Control") != "no-cache" || !bytes.Equal(w.Body.Bytes(), want) {
		t.Fatalf("status=%d cache=%q bytes=%d", w.Code, w.Header().Get("Cache-Control"), w.Body.Len())
	}
}
