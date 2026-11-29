package server

import (
	"bytes"
	"compress/gzip"
	"mime"
	"net/http"
	"path"
	"strings"
)

const staticGzipMinBytes = 1024

func setStaticCacheHeaders(w http.ResponseWriter, name string) {
	switch {
	case strings.HasPrefix(name, "_next/static/"):
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	case name == "index.html" || strings.HasSuffix(name, ".html"):
		w.Header().Set("Cache-Control", "no-cache")
	}
}

func staticGzipAllowed(name string, body []byte, r *http.Request) bool {
	if len(body) < staticGzipMinBytes || !strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
		return false
	}
	switch strings.ToLower(path.Ext(name)) {
	case ".png", ".jpg", ".jpeg", ".gif", ".webp", ".ico", ".woff", ".woff2", ".mp4", ".gz", ".br":
		return false
	default:
		return true
	}
}

func writeStaticBody(w http.ResponseWriter, r *http.Request, name string, body []byte) {
	setStaticCacheHeaders(w, name)
	if ctype := mime.TypeByExtension(path.Ext(name)); ctype != "" {
		w.Header().Set("Content-Type", ctype)
	}
	if !staticGzipAllowed(name, body, r) {
		_, _ = w.Write(body)
		return
	}
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(body); err != nil {
		_ = zw.Close()
		_, _ = w.Write(body)
		return
	}
	if err := zw.Close(); err != nil {
		_, _ = w.Write(body)
		return
	}
	w.Header().Set("Content-Encoding", "gzip")
	w.Header().Add("Vary", "Accept-Encoding")
	_, _ = w.Write(buf.Bytes())
}
