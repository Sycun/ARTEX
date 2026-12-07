package storage

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestS3PutUsesSingleRequestBelowThreshold(t *testing.T) {
	var mu sync.Mutex
	var methods []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		methods = append(methods, r.Method+" "+r.URL.RawQuery)
		mu.Unlock()
		if r.Header.Get("Authorization") == "" {
			t.Error("missing SigV4 authorization")
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	store := testS3(t, srv.URL)
	store.multipartThreshold = 32
	if err := store.Put(context.Background(), "small.bin", bytes.Repeat([]byte("a"), 16)); err != nil {
		t.Fatal(err)
	}
	if len(methods) != 1 || !strings.HasPrefix(methods[0], "PUT") || strings.Contains(methods[0], "uploads") {
		t.Fatalf("requests = %v, want one PUT", methods)
	}
}

func TestS3PutMultipartAndAbort(t *testing.T) {
	var mu sync.Mutex
	var log []string
	failPart := true
	completion := `<CompleteMultipartUploadResult><ETag>"final"</ETag></CompleteMultipartUploadResult>`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		log = append(log, r.Method+" "+r.URL.RawQuery)
		mu.Unlock()
		switch {
		case r.Method == http.MethodPost && r.URL.Query().Has("uploads"):
			w.Header().Set("Content-Type", "application/xml")
			_, _ = w.Write([]byte(`<InitiateMultipartUploadResult><UploadId>up-1</UploadId></InitiateMultipartUploadResult>`))
		case r.Method == http.MethodPut && r.URL.Query().Get("partNumber") == "2" && failPart:
			w.WriteHeader(http.StatusInternalServerError)
		case r.Method == http.MethodPut:
			w.Header().Set("ETag", `"part-etag"`)
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodDelete && r.URL.Query().Get("uploadId") == "up-1":
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPost && r.URL.Query().Get("uploadId") == "up-1":
			_, _ = w.Write([]byte(completion))
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer srv.Close()
	store := testS3(t, srv.URL)
	store.multipartThreshold = 8
	store.multipartPartSize = 8
	err := store.Put(context.Background(), "big.bin", bytes.Repeat([]byte("b"), 20))
	if err == nil {
		t.Fatal("expected the second part to fail")
	}
	if !containsRequest(log, "DELETE uploadId=up-1") {
		t.Fatalf("missing abort, requests=%v", log)
	}

	failPart = false
	log = nil
	if err := store.PutReader(context.Background(), "big.bin", bytes.NewReader(bytes.Repeat([]byte("c"), 20))); err != nil {
		t.Fatal(err)
	}
	if !containsRequest(log, "POST uploads=") || !containsRequest(log, "PUT partNumber=1&uploadId=up-1") || !containsRequest(log, "POST uploadId=up-1") {
		t.Fatalf("multipart sequence = %v", log)
	}
	if containsRequest(log, "DELETE") {
		t.Fatalf("successful upload aborted: %v", log)
	}
	for _, response := range []string{`<Error><Code>InternalError</Code></Error>`, "", "<broken", "<CompleteMultipartUploadResult/>"} {
		completion = response
		log = nil
		if err := store.Put(context.Background(), "big.bin", bytes.Repeat([]byte("b"), 20)); err == nil || !containsRequest(log, "DELETE uploadId=up-1") {
			t.Fatalf("completion %q: err=%v requests=%v", response, err, log)
		}
	}
}

func TestS3MultipartAbortsWhenContextCanceled(t *testing.T) {
	started := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Query().Has("uploads") {
			_, _ = w.Write([]byte(`<InitiateMultipartUploadResult><UploadId>up-2</UploadId></InitiateMultipartUploadResult>`))
			return
		}
		if r.Method == http.MethodDelete {
			w.WriteHeader(http.StatusNoContent)
			select {
			case <-started:
			default:
				close(started)
			}
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	store := testS3(t, srv.URL)
	store.multipartThreshold = 4
	store.multipartPartSize = 4
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := store.Put(ctx, "canceled.bin", bytes.Repeat([]byte("d"), 12))
	if err == nil {
		t.Fatal("expected cancellation")
	}
}

type countingReadSeeker struct {
	*bytes.Reader
	bytesRead int64
}

func (c *countingReadSeeker) Read(p []byte) (int, error) {
	n, err := c.Reader.Read(p)
	c.bytesRead += int64(n)
	return n, err
}

func TestS3PutReaderMultipartSinglePass(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Query().Has("uploads") {
			_, _ = w.Write([]byte(`<InitiateMultipartUploadResult><UploadId>up-single</UploadId></InitiateMultipartUploadResult>`))
			return
		}
		if r.Method == http.MethodPut {
			w.Header().Set("ETag", `"etag"`)
		}
		if r.Method == http.MethodPost && r.URL.Query().Has("uploadId") {
			_, _ = w.Write([]byte(`<CompleteMultipartUploadResult><ETag>"final"</ETag></CompleteMultipartUploadResult>`))
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	store := testS3(t, srv.URL)
	store.multipartThreshold = 4
	store.multipartPartSize = 4
	payload := bytes.Repeat([]byte("x"), 10)
	src := &countingReadSeeker{Reader: bytes.NewReader(payload)}
	if err := store.PutReader(context.Background(), "single-pass.bin", src); err != nil {
		t.Fatal(err)
	}
	if src.bytesRead != int64(len(payload)) {
		t.Fatalf("expected single read pass of %d bytes, got %d", len(payload), src.bytesRead)
	}
}

func TestS3OpenStreamIdleTimeout(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("head"))
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	defer srv.Close()
	defer close(release)

	store := testS3(t, srv.URL)
	store.streamIdleTimeout = 40 * time.Millisecond
	rc, err := store.Open(context.Background(), "cold.tar.zst")
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()
	if _, err := io.ReadAll(rc); err == nil || !strings.Contains(err.Error(), "stream stalled") {
		t.Fatalf("expected stream stalled error, got %v", err)
	}
}

func testS3(t *testing.T, endpoint string) *S3Store {
	t.Helper()
	store, err := NewS3Store(S3Config{Endpoint: endpoint, Bucket: "bucket", Region: "us-east-1", AccessKey: "AKIA", SecretKey: "secret"})
	if err != nil {
		t.Fatal(err)
	}
	return store
}

func containsRequest(log []string, part string) bool {
	for _, item := range log {
		if strings.Contains(item, part) {
			return true
		}
	}
	return false
}
