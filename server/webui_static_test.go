package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"
)

func TestStaticUI(t *testing.T) {
	h := staticUI(fstest.MapFS{
		"index.html":          {Data: []byte("app shell")},
		"assets/main-abc.js":  {Data: []byte("javascript")},
		"logo.png":            {Data: []byte("logo")},
		"archived/index.html": {Data: []byte("directory export")},
		"settings.html":       {Data: []byte("file export")},
	})
	for _, tc := range []struct {
		method, url string
		status      int
		body, cache string
	}{
		{"GET", "/", 200, "app shell", "no-cache"},
		{"GET", "/function/tasks/detail?id=1&tab=intercept", 200, "app shell", "no-cache"},
		{"HEAD", "/function/tasks", 200, "", "no-cache"},
		{"GET", "/archived/", 200, "directory export", "no-cache"},
		{"GET", "/settings", 200, "file export", "no-cache"},
		{"GET", "/assets/main-abc.js", 200, "javascript", "public, max-age=31536000, immutable"},
		{"GET", "/logo.png", 200, "logo", ""},
		{"GET", "/assets/stale.js", 404, "404 page not found", ""},
		{"GET", "/missing.ico", 404, "404 page not found", ""},
		{"GET", "/_next/missing", 404, "404 page not found", ""},
		{"POST", "/function/tasks", 405, "Method Not Allowed", ""},
	} {
		t.Run(tc.method+" "+tc.url, func(t *testing.T) {
			w := httptest.NewRecorder()
			h.ServeHTTP(w, httptest.NewRequest(tc.method, tc.url, nil))
			if w.Code != tc.status || strings.TrimSpace(w.Body.String()) != tc.body || w.Header().Get("Cache-Control") != tc.cache {
				t.Fatalf("status=%d cache=%q body=%q", w.Code, w.Header().Get("Cache-Control"), w.Body.String())
			}
			if w.Code == http.StatusMethodNotAllowed && w.Header().Get("Allow") != "GET, HEAD" {
				t.Fatal("missing allowed methods")
			}
		})
	}
}
