package traffic

import (
	"context"
	"testing"
	"time"
)

func TestCountAnnualStats(t *testing.T) {
	dir := t.TempDir()
	tr, err := Open(dir, "127.0.0.1:0")
	if err != nil {
		t.Fatalf("Open traffic: %v", err)
	}
	defer tr.Close()

	inYear := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC).Unix()
	prevYear := time.Date(2025, 12, 31, 23, 59, 0, 0, time.UTC).Unix()
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).Unix()
	end := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC).Unix()

	if _, err := tr.DB().Exec(`INSERT INTO exchanges(id,ts,host,method,url_template,url,status,content_type,req_len,resp_len,path)
VALUES ('ex-1', ?, 'example.com', 'GET', '/', 'http://example.com/', 200, 'text/html', 10, 20, ''),
       ('ex-2', ?, 'example.com', 'GET', '/old', 'http://example.com/old', 200, 'text/html', 10, 20, '')`, inYear, prevYear); err != nil {
		t.Fatalf("insert exchanges: %v", err)
	}
	if _, err := tr.DB().Exec(`INSERT INTO raw_tcp_streams(id,protocol,host,port,started_at,ended_at,duration_ms)
VALUES ('nf-1', 'tcp', 'example.com', 443, ?, ?, 1), ('nf-2', 'tcp', 'example.com', 80, ?, ?, 1)`,
		inYear, inYear, inYear, inYear); err != nil {
		t.Fatalf("insert raw tcp: %v", err)
	}

	httpCnt, nfCnt, dnsCnt, ok := tr.CountAnnualStats(context.Background(), start, end)
	if !ok {
		t.Fatalf("CountAnnualStats ok = false, want true")
	}
	if httpCnt != 1 || nfCnt != 2 || dnsCnt != 0 {
		t.Fatalf("CountAnnualStats = (%d, %d, %d), want (1, 2, 0)", httpCnt, nfCnt, dnsCnt)
	}

	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, _, ok := tr.CountAnnualStats(canceled, start, end); ok {
		t.Fatalf("expected ok=false on canceled context")
	}
}
