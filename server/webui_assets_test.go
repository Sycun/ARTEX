package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestDynamicExportShell(t *testing.T) {
	if got := dynamicExportShell("workbench/p/proj-1/tasks/detail"); got != "workbench/p/_/tasks/detail/index.html" {
		t.Fatalf("workbench shell = %s", got)
	}
	if got := dynamicExportShell("enterprise/p/proj-1/tasks/15"); got != "enterprise/p/_/tasks/_/index.html" {
		t.Fatalf("enterprise task shell = %s", got)
	}
	if got := dynamicExportShell("function/tasks"); got != "" {
		t.Fatalf("community path mapped to %s", got)
	}
}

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

	qZeroReq := httptest.NewRequest(http.MethodGet, "/_next/static/app.js", nil)
	qZeroReq.Header.Set("Accept-Encoding", "gzip;q=0")
	qZero := httptest.NewRecorder()
	writeStaticBody(qZero, qZeroReq, "_next/static/app.js", body)
	if qZero.Header().Get("Content-Encoding") != "" {
		t.Fatal("gzip;q=0 must not compress response")
	}

	headReq := httptest.NewRequest(http.MethodHead, "/_next/static/app.js", nil)
	headReq.Header.Set("Accept-Encoding", "gzip")
	headRes := httptest.NewRecorder()
	writeStaticBody(headRes, headReq, "_next/static/app.js", body)
	if headRes.Body.Len() != 0 {
		t.Fatalf("HEAD response must have empty body, got %d bytes", headRes.Body.Len())
	}
	if headRes.Header().Get("Content-Encoding") != "gzip" {
		t.Fatal("HEAD response should advertise gzip Content-Encoding")
	}
}
