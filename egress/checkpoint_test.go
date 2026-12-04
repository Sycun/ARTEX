package egress

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestBotCheckpointIsNotRetried(t *testing.T) {
	g := New(open)
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cf-Mitigated", "challenge")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte("checking your browser"))
	}))
	t.Cleanup(s.Close)
	req, _ := http.NewRequest(http.MethodGet, s.URL, nil)
	resp, err := (&http.Client{Transport: g.Transport("test", nil)}).Do(req)
	if resp != nil {
		resp.Body.Close()
	}
	var cp BotCheckpoint
	if !errors.As(err, &cp) || cp.Provider != "cloudflare" {
		t.Fatalf("err = %v, want a cloudflare checkpoint", err)
	}
}

func TestOrdinaryRateLimitIsNotACheckpoint(t *testing.T) {
	if _, ok := DetectBotCheckpoint(http.StatusTooManyRequests, http.Header{"Retry-After": {"1"}}, "slow down"); ok {
		t.Fatal("Retry-After alone was treated as a JS checkpoint")
	}
	if _, ok := DetectBotCheckpoint(http.StatusOK, http.Header{"Cf-Mitigated": {"challenge"}}, ""); ok {
		t.Fatal("a challenge header on 200 was treated as a checkpoint")
	}
}
