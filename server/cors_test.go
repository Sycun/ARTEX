package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestCorsOnlyAllowsSameOrigin(t *testing.T) {
	reached := false
	h := (&Server{}).cors(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		reached = true
		w.WriteHeader(200)
	}))

	cases := []struct {
		name      string
		origin    string
		fetchSite string
		wantAllow string
	}{
		{"same origin", "http://example.com", "", "http://example.com"},
		{"same origin with default port", "http://EXAMPLE.com:80", "", "http://EXAMPLE.com:80"},
		{"foreign origin", "https://evil.example", "", ""},
		{"foreign origin with spoofed Sec-Fetch-Site", "https://evil.example", "same-origin", ""},
		{"no origin but same-site fetch", "", "same-origin", ""},
		{"no origin", "", "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reached = false
			r := httptest.NewRequest(http.MethodOptions, "/api/tasks", nil)
			if tc.origin != "" {
				r.Header.Set("Origin", tc.origin)
			}
			if tc.fetchSite != "" {
				r.Header.Set("Sec-Fetch-Site", tc.fetchSite)
			}
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)

			if got := w.Header().Get("Access-Control-Allow-Origin"); got != tc.wantAllow {
				t.Fatalf("Allow-Origin = %q, want %q", got, tc.wantAllow)
			}
			if tc.wantAllow != "" && !strings.Contains(w.Header().Get("Vary"), "Origin") {
				t.Errorf("Vary = %q, want Origin", w.Header().Get("Vary"))
			}
			if tc.wantAllow != "" {
				if w.Code != http.StatusNoContent {
					t.Errorf("preflight status = %d, want 204", w.Code)
				}
				if reached {
					t.Error("preflight was forwarded to the API handler")
				}
			} else if w.Code == http.StatusNoContent {
				t.Error("foreign preflight was answered without auth")
			}
		})
	}
}

func TestCorsAllowsLoopbackDevOrigin(t *testing.T) {
	h := (&Server{}).cors(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(200)
	}))
	cases := []struct {
		name    string
		target  string
		origin  string
		allowed bool
	}{
		{"dev console on another port", "http://localhost:8787/api/tasks", "http://localhost:3000", true},
		{"dev console on another loopback name", "http://127.0.0.1:8787/api/tasks", "http://localhost:3000", true},
		{"remote origin against loopback", "http://localhost:8787/api/tasks", "https://evil.example", false},
		{"loopback origin against remote host", "https://example.com/api/tasks", "http://localhost:3000", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodOptions, tc.target, nil)
			r.Header.Set("Origin", tc.origin)
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			got := w.Header().Get("Access-Control-Allow-Origin")
			if tc.allowed {
				if got != tc.origin {
					t.Fatalf("Allow-Origin = %q, want %q", got, tc.origin)
				}
				if w.Code != http.StatusNoContent {
					t.Fatalf("preflight status = %d, want 204", w.Code)
				}
				return
			}
			if got != "" {
				t.Fatalf("Allow-Origin = %q, want empty", got)
			}
		})
	}
}

func TestSSEBearerPreflight(t *testing.T) {
	r := httptest.NewRequest(http.MethodOptions, "http://example.com/api/logs/stream", nil)
	r.Header.Set("Origin", "http://example.com")
	r.Header.Set("Access-Control-Request-Headers", "authorization,last-event-id")
	w := httptest.NewRecorder()
	(&Server{}).cors(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Fatal("preflight reached handler") })).ServeHTTP(w, r)
	if w.Code != http.StatusNoContent {
		t.Fatalf("same-origin preflight status=%d", w.Code)
	}
	if got := w.Header().Get("Access-Control-Allow-Headers"); got != "Content-Type, Authorization, Last-Event-ID, X-Artex-Locale" {
		t.Fatalf("SSE credential/cursor headers not allowed: %q", got)
	}
}
