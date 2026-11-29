package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestStaticCacheAndGzip(t *testing.T) {
	html := httptest.NewRecorder()
	writeStaticBody(html, httptest.NewRequest(http.MethodGet, "/", nil), "enterprise/p/_/index.html", []byte("<html>ok</html>"))
	if got := html.Header().Get("Cache-Control"); got != "no-cache" {
		t.Fatalf("html cache = %q", got)
	}

	body := []byte(strings.Repeat("a", staticGzipMinBytes+10))
	req := httptest.NewRequest(http.MethodGet, "/_next/static/app.js", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	js := httptest.NewRecorder()
	writeStaticBody(js, req, "_next/static/app.js", body)
	if got := js.Header().Get("Cache-Control"); !strings.Contains(got, "immutable") {
		t.Fatalf("static cache = %q", got)
	}
	if js.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("expected gzip, headers=%v", js.Header())
	}

	png := httptest.NewRecorder()
	writeStaticBody(png, req, "_next/static/a.png", body)
	if png.Header().Get("Content-Encoding") != "" {
		t.Fatal("compressed image was gzipped again")
	}
}
