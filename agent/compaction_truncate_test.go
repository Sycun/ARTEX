package agent

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Autumn-27/norma/llm"
)

func TestCompactorCompressRejectsTruncatedStopReason(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"msg_3","type":"message","role":"assistant","content":[{"type":"text","text":"Partial digest cut off mid-"}],"stop_reason":"max_tokens","usage":{"input_tokens":10,"output_tokens":1500}}`))
	}))
	defer srv.Close()

	prov, err := llm.NewProvider(llm.Config{
		Format:  llm.FormatAnthropic,
		BaseURL: srv.URL,
		APIKey:  "test-key",
		Model:   "claude-opus-4-8",
	})
	if err != nil {
		t.Fatal(err)
	}

	c := NewCompactor(prov, "claude-opus-4-8")
	if _, err := c.compress(context.Background(), &coldGraph{}, block{}, nil); err == nil || !strings.Contains(err.Error(), "truncated") {
		t.Fatalf("expected truncated compaction error, got %v", err)
	}
}
