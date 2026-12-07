package server

import (
	"bytes"
	"compress/gzip"
	"mime"
	"net/http"
	"path"
	"strconv"
	"strings"
)

const staticGzipMinBytes = 1024

// dynamicExportShell maps a real project id in a static export onto the "_" placeholder page.
func dynamicExportShell(p string) string {
	parts := strings.Split(strings.Trim(p, "/"), "/")
	if len(parts) == 3 && parts[0] == "enterprise" && parts[1] == "conclusions" {
		return "enterprise/conclusions/_/index.html"
	}
	if len(parts) >= 3 && (parts[0] == "enterprise" || parts[0] == "workbench") && parts[1] == "p" {
		parts[2] = "_"
		if parts[0] == "enterprise" && len(parts) == 5 && (parts[3] == "findings" || parts[3] == "reports" || parts[3] == "tasks") {
			parts[4] = "_"
		}
		return strings.Join(parts, "/") + "/index.html"
	}
	return ""
}

func setStaticCacheHeaders(w http.ResponseWriter, name string) {
	switch {
	case strings.HasPrefix(name, "_next/static/"):
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	case name == "index.html" || strings.HasSuffix(name, ".html"):
		w.Header().Set("Cache-Control", "no-cache")
	}
}

func acceptsGzip(header string) bool {
	var gzipQ *float64
	var starQ *float64
	for _, part := range strings.Split(header, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		segments := strings.Split(part, ";")
		coding := strings.ToLower(strings.TrimSpace(segments[0]))
		q := 1.0
		for _, seg := range segments[1:] {
			seg = strings.TrimSpace(seg)
			if strings.HasPrefix(strings.ToLower(seg), "q=") {
				if parsed, err := strconv.ParseFloat(strings.TrimSpace(seg[2:]), 64); err == nil {
					q = parsed
				}
			}
		}
		switch coding {
		case "gzip":
			val := q
			gzipQ = &val
		case "*":
			val := q
			starQ = &val
		}
	}
	if gzipQ != nil {
		return *gzipQ > 0
	}
	if starQ != nil {
		return *starQ > 0
	}
	return false
}

func staticGzipAllowed(name string, body []byte, r *http.Request) bool {
	if len(body) < staticGzipMinBytes || !acceptsGzip(r.Header.Get("Accept-Encoding")) {
		return false
	}
	switch strings.ToLower(path.Ext(name)) {
	case ".png", ".jpg", ".jpeg", ".gif", ".webp", ".ico", ".woff", ".woff2", ".mp4", ".gz", ".br":
		return false
	default:
		return true
	}
}

func staticContentType(name string) string {
	ext := strings.ToLower(path.Ext(name))
	switch ext {
	case ".html":
		return "text/html; charset=utf-8"
	case ".css":
		return "text/css; charset=utf-8"
	case ".js", ".mjs":
		return "application/javascript; charset=utf-8"
	case ".json":
		return "application/json; charset=utf-8"
	case ".svg":
		return "image/svg+xml"
	case ".ico":
		return "image/x-icon"
	case ".webp":
		return "image/webp"
	case ".woff2":
		return "font/woff2"
	case ".wasm":
		return "application/wasm"
	}
	return mime.TypeByExtension(ext)
}

func writeStaticBody(w http.ResponseWriter, r *http.Request, name string, body []byte) {
	setStaticCacheHeaders(w, name)
	if ctype := staticContentType(name); ctype != "" {
		w.Header().Set("Content-Type", ctype)
	}
	w.Header().Add("Vary", "Accept-Encoding")
	if !staticGzipAllowed(name, body, r) {
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		if r.Method == http.MethodHead {
			return
		}
		_, _ = w.Write(body)
		return
	}
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(body); err != nil {
		_ = zw.Close()
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		if r.Method == http.MethodHead {
			return
		}
		_, _ = w.Write(body)
		return
	}
	if err := zw.Close(); err != nil {
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		if r.Method == http.MethodHead {
			return
		}
		_, _ = w.Write(body)
		return
	}
	w.Header().Set("Content-Encoding", "gzip")
	w.Header().Set("Content-Length", strconv.Itoa(buf.Len()))
	if r.Method == http.MethodHead {
		return
	}
	_, _ = w.Write(buf.Bytes())
}
