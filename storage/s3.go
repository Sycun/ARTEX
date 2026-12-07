package storage

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

const s3RequestTimeout = 30 * time.Second
const s3StreamIdleTimeout = 60 * time.Second

// multipartThreshold is the size above which Put switches to S3 multipart
// upload so one 30s request timeout cannot cover a cold archive or evidence pack.
const multipartThreshold int64 = 16 << 20

// multipartPartSize is the part size for that upload. Tests may lower the
// threshold on the store; the part size stays large enough for the mock.
const multipartPartSize int64 = 8 << 20

type S3Config struct {
	Endpoint  string
	Bucket    string
	Region    string
	AccessKey string
	SecretKey string
}

// S3Store uses path-style requests for S3 and S3-compatible endpoints.
type S3Store struct {
	endpoint           url.URL
	config             S3Config
	client             http.Client
	multipartThreshold int64
	multipartPartSize  int64
	streamIdleTimeout  time.Duration
}

func NewS3Store(cfg S3Config) (*S3Store, error) {
	endpoint, err := url.Parse(cfg.Endpoint)
	if err != nil || (endpoint.Scheme != "http" && endpoint.Scheme != "https") ||
		endpoint.Hostname() == "" || endpoint.User != nil || endpoint.RawQuery != "" ||
		endpoint.ForceQuery || endpoint.Fragment != "" {
		return nil, fmt.Errorf("ARTEX_S3_ENDPOINT must be an HTTP(S) URL without credentials, query, or fragment")
	}
	if cfg.Bucket == "" || strings.Contains(cfg.Bucket, "/") || validateKey(cfg.Bucket) != nil {
		return nil, fmt.Errorf("ARTEX_S3_BUCKET must be a bucket name")
	}
	if cfg.AccessKey == "" || cfg.SecretKey == "" {
		return nil, fmt.Errorf("ARTEX_S3_ACCESS_KEY and ARTEX_S3_SECRET_KEY are required")
	}
	if cfg.Region == "" {
		cfg.Region = "us-east-1"
	}
	var transport http.RoundTripper
	if base, ok := http.DefaultTransport.(*http.Transport); ok {
		cloned := base.Clone()
		cloned.ResponseHeaderTimeout = s3RequestTimeout
		cloned.IdleConnTimeout = 90 * time.Second
		transport = cloned
	}
	return &S3Store{
		endpoint: *endpoint,
		config:   cfg,
		client: http.Client{
			Transport: transport,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}, nil
}

func (s *S3Store) Put(ctx context.Context, key string, data []byte) error {
	if int64(len(data)) > s.partThreshold() {
		return s.putMultipart(ctx, key, bytes.NewReader(data), int64(len(data)))
	}
	ctx, cancel := context.WithTimeout(ctx, s3RequestTimeout)
	defer cancel()
	return s.put(ctx, key, bytes.NewReader(data), int64(len(data)), fmt.Sprintf("%x", sha256.Sum256(data)))
}

func (s *S3Store) PutReader(ctx context.Context, key string, data io.ReadSeeker) error {
	offset, err := data.Seek(0, io.SeekCurrent)
	if err != nil {
		return err
	}
	end, err := data.Seek(0, io.SeekEnd)
	if err != nil {
		return err
	}
	if _, err := data.Seek(offset, io.SeekStart); err != nil {
		return err
	}
	size := end - offset
	if size < 0 {
		size = 0
	}
	if size > s.partThreshold() {
		return s.putMultipart(ctx, key, io.LimitReader(data, size), size)
	}
	hash := sha256.New()
	if _, err := io.Copy(hash, io.LimitReader(contextReader{ctx, data}, size)); err != nil {
		return err
	}
	if _, err := data.Seek(offset, io.SeekStart); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, s3RequestTimeout)
	defer cancel()
	// Keep ownership of the seekable source with the caller.
	return s.put(ctx, key, io.LimitReader(data, size), size, fmt.Sprintf("%x", hash.Sum(nil)))
}

func (s *S3Store) partThreshold() int64 {
	if s.multipartThreshold > 0 {
		return s.multipartThreshold
	}
	return multipartThreshold
}

func (s *S3Store) partSize() int64 {
	if s.multipartPartSize > 0 {
		return s.multipartPartSize
	}
	return multipartPartSize
}

func (s *S3Store) put(ctx context.Context, key string, data io.Reader, size int64, payloadHash string) error {
	resp, err := s.request(ctx, http.MethodPut, key, nil, data, size, payloadHash)
	if err != nil {
		return err
	}
	return resp.Body.Close()
}

type s3UploadedPart struct {
	Number int
	ETag   string
}

func (s *S3Store) putMultipart(ctx context.Context, key string, data io.Reader, size int64) error {
	uploadID, err := s.createMultipart(ctx, key)
	if err != nil {
		return err
	}
	abort := func() {
		abortCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), s3RequestTimeout)
		defer cancel()
		_ = s.abortMultipart(abortCtx, key, uploadID)
	}
	var parts []s3UploadedPart
	var sent int64
	for number := 1; sent < size; number++ {
		if err := ctx.Err(); err != nil {
			abort()
			return err
		}
		n := s.partSize()
		if remain := size - sent; remain < n {
			n = remain
		}
		chunk := make([]byte, n)
		if _, err := io.ReadFull(data, chunk); err != nil {
			abort()
			return err
		}
		etag, err := s.uploadPart(ctx, key, uploadID, number, chunk)
		if err != nil {
			abort()
			return err
		}
		parts = append(parts, s3UploadedPart{Number: number, ETag: etag})
		sent += n
	}
	if err := s.completeMultipart(ctx, key, uploadID, parts); err != nil {
		abort()
		return err
	}
	return nil
}

func (s *S3Store) createMultipart(ctx context.Context, key string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, s3RequestTimeout)
	defer cancel()
	resp, err := s.request(ctx, http.MethodPost, key, url.Values{"uploads": {""}}, nil, 0, emptySHA256)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	var out struct {
		UploadID string `xml:"UploadId"`
	}
	if err := xml.NewDecoder(resp.Body).Decode(&out); err != nil || out.UploadID == "" {
		return "", fmt.Errorf("S3 CreateMultipartUpload %q: missing upload id", key)
	}
	return out.UploadID, nil
}

func (s *S3Store) uploadPart(ctx context.Context, key, uploadID string, number int, chunk []byte) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, s3RequestTimeout)
	defer cancel()
	hash := fmt.Sprintf("%x", sha256.Sum256(chunk))
	resp, err := s.request(ctx, http.MethodPut, key, url.Values{
		"partNumber": {strconv.Itoa(number)},
		"uploadId":   {uploadID},
	}, bytes.NewReader(chunk), int64(len(chunk)), hash)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	etag := resp.Header.Get("ETag")
	if etag == "" {
		return "", fmt.Errorf("S3 UploadPart %d for %q: missing ETag", number, key)
	}
	return etag, nil
}

func (s *S3Store) completeMultipart(ctx context.Context, key, uploadID string, parts []s3UploadedPart) error {
	// S3 can take several minutes to assemble a large object after sending headers.
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	var body bytes.Buffer
	body.WriteString("<CompleteMultipartUpload>")
	for _, part := range parts {
		fmt.Fprintf(&body, "<Part><PartNumber>%d</PartNumber><ETag>%s</ETag></Part>", part.Number, xmlEscape(part.ETag))
	}
	body.WriteString("</CompleteMultipartUpload>")
	raw := body.Bytes()
	resp, err := s.request(ctx, http.MethodPost, key, url.Values{"uploadId": {uploadID}}, bytes.NewReader(raw), int64(len(raw)), fmt.Sprintf("%x", sha256.Sum256(raw)))
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	// S3 can send the 200 header before assembling the object, then return
	// an Error document if assembly fails.
	var result struct {
		XMLName xml.Name
		ETag    string
		Code    string
	}
	if err := xml.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&result); err != nil {
		return fmt.Errorf("S3 CompleteMultipartUpload %q: %w", key, err)
	}
	if result.XMLName.Local == "Error" {
		return fmt.Errorf("S3 CompleteMultipartUpload %q: %s", key, result.Code)
	}
	if result.XMLName.Local != "CompleteMultipartUploadResult" || strings.TrimSpace(result.ETag) == "" {
		return fmt.Errorf("S3 CompleteMultipartUpload %q: missing completion result or ETag", key)
	}
	return nil
}

func (s *S3Store) abortMultipart(ctx context.Context, key, uploadID string) error {
	resp, err := s.request(ctx, http.MethodDelete, key, url.Values{"uploadId": {uploadID}}, nil, 0, emptySHA256)
	if err != nil {
		return err
	}
	return resp.Body.Close()
}

func xmlEscape(s string) string {
	var b bytes.Buffer
	_ = xml.EscapeText(&b, []byte(s))
	return b.String()
}

func (s *S3Store) Get(ctx context.Context, key string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, s3RequestTimeout)
	defer cancel()
	body, err := s.Open(ctx, key)
	if err != nil {
		return nil, err
	}
	data, readErr := io.ReadAll(body)
	if err := errors.Join(readErr, body.Close()); err != nil {
		return nil, err
	}
	return data, nil
}

func (s *S3Store) idleTimeout() time.Duration {
	if s.streamIdleTimeout > 0 {
		return s.streamIdleTimeout
	}
	return s3StreamIdleTimeout
}

func (s *S3Store) Open(ctx context.Context, key string) (io.ReadCloser, error) {
	idle := s.idleTimeout()
	streamCtx, cancel := context.WithCancelCause(ctx)
	timer := time.AfterFunc(idle, func() {
		cancel(fmt.Errorf("S3 GET %q stream stalled for %s", key, idle))
	})
	resp, err := s.request(streamCtx, http.MethodGet, key, nil, nil, 0, emptySHA256)
	if err != nil {
		timer.Stop()
		if streamCtx.Err() != nil && ctx.Err() == nil {
			err = context.Cause(streamCtx)
		}
		cancel(nil)
		return nil, err
	}
	timer.Reset(idle)
	return &s3IdleReadCloser{
		body:      resp.Body,
		timer:     timer,
		idle:      idle,
		parentCtx: ctx,
		streamCtx: streamCtx,
		cancel:    cancel,
	}, nil
}

type s3IdleReadCloser struct {
	body      io.ReadCloser
	timer     *time.Timer
	idle      time.Duration
	parentCtx context.Context
	streamCtx context.Context
	cancel    context.CancelCauseFunc
}

func (r *s3IdleReadCloser) Read(p []byte) (int, error) {
	r.timer.Reset(r.idle)
	n, err := r.body.Read(p)
	if n > 0 {
		r.timer.Reset(r.idle)
	}
	if err != nil && err != io.EOF && r.streamCtx.Err() != nil && r.parentCtx.Err() == nil {
		return n, context.Cause(r.streamCtx)
	}
	return n, err
}

func (r *s3IdleReadCloser) Close() error {
	r.timer.Stop()
	err := r.body.Close()
	r.cancel(nil)
	return err
}

func (s *S3Store) Delete(ctx context.Context, key string) error {
	ctx, cancel := context.WithTimeout(ctx, s3RequestTimeout)
	defer cancel()
	resp, err := s.request(ctx, http.MethodDelete, key, nil, nil, 0, emptySHA256)
	if err != nil {
		return err
	}
	return resp.Body.Close()
}

func (s *S3Store) Stat(ctx context.Context, key string) (BlobInfo, error) {
	ctx, cancel := context.WithTimeout(ctx, s3RequestTimeout)
	defer cancel()
	resp, err := s.request(ctx, http.MethodHead, key, nil, nil, 0, emptySHA256)
	if err != nil {
		return BlobInfo{}, err
	}
	if err := resp.Body.Close(); err != nil {
		return BlobInfo{}, err
	}
	modTime, err := http.ParseTime(resp.Header.Get("Last-Modified"))
	if err != nil {
		return BlobInfo{}, fmt.Errorf("S3 HEAD %q: invalid Last-Modified: %w", key, err)
	}
	if resp.ContentLength < 0 {
		return BlobInfo{}, fmt.Errorf("S3 HEAD %q: missing Content-Length", key)
	}
	return BlobInfo{Size: resp.ContentLength, ModTime: modTime}, nil
}

const emptySHA256 = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"

func (s *S3Store) request(ctx context.Context, method, key string, query url.Values, data io.Reader, size int64, payloadHash string) (*http.Response, error) {
	if err := validateKey(key); err != nil {
		return nil, err
	}
	target := s.endpoint
	target.Path = strings.TrimRight(target.Path, "/") + "/" + s.config.Bucket + "/" + key
	parts := strings.Split(target.Path, "/")
	for i, part := range parts {
		parts[i] = strings.ReplaceAll(url.QueryEscape(part), "+", "%20")
	}
	target.RawPath = strings.Join(parts, "/")
	target.RawQuery = canonicalQuery(query)
	if size == 0 {
		data = nil
	}
	req, err := http.NewRequestWithContext(ctx, method, target.String(), data)
	if err != nil {
		return nil, err
	}
	req.ContentLength = size
	req.Header.Set("Accept-Encoding", "identity")
	s.sign(req, payloadHash, time.Now().UTC())
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= http.StatusOK && resp.StatusCode < http.StatusMultipleChoices {
		return resp, nil
	}
	if err := resp.Body.Close(); err != nil {
		return nil, fmt.Errorf("S3 %s %q returned HTTP %d: %w", method, key, resp.StatusCode, err)
	}
	if resp.StatusCode == http.StatusNotFound && (method == http.MethodGet || method == http.MethodHead) {
		return nil, fmt.Errorf("S3 %s %q: %w", method, key, fs.ErrNotExist)
	}
	return nil, fmt.Errorf("S3 %s %q returned HTTP %d", method, key, resp.StatusCode)
}

func (s *S3Store) sign(req *http.Request, payloadHash string, now time.Time) {
	date := now.Format("20060102")
	stamp := now.Format("20060102T150405Z")
	req.Header.Set("X-Amz-Date", stamp)
	req.Header.Set("X-Amz-Content-Sha256", payloadHash)
	const signedHeaders = "host;x-amz-content-sha256;x-amz-date"
	canonical := strings.Join([]string{
		req.Method, req.URL.EscapedPath(), req.URL.RawQuery,
		"host:" + req.Host,
		"x-amz-content-sha256:" + payloadHash,
		"x-amz-date:" + stamp, "",
		signedHeaders, payloadHash,
	}, "\n")
	scope := date + "/" + s.config.Region + "/s3/aws4_request"
	toSign := fmt.Sprintf("AWS4-HMAC-SHA256\n%s\n%s\n%x", stamp, scope, sha256.Sum256([]byte(canonical)))
	key := s3HMAC([]byte("AWS4"+s.config.SecretKey), date)
	key = s3HMAC(key, s.config.Region)
	key = s3HMAC(key, "s3")
	key = s3HMAC(key, "aws4_request")
	req.Header.Set("Authorization", fmt.Sprintf(
		"AWS4-HMAC-SHA256 Credential=%s/%s,SignedHeaders=%s,Signature=%x",
		s.config.AccessKey, scope, signedHeaders, s3HMAC(key, toSign)))
}

func canonicalQuery(query url.Values) string {
	if len(query) == 0 {
		return ""
	}
	keys := make([]string, 0, len(query))
	for key := range query {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	var parts []string
	for _, key := range keys {
		values := append([]string(nil), query[key]...)
		sort.Strings(values)
		for _, value := range values {
			parts = append(parts, awsQueryEscape(key)+"="+awsQueryEscape(value))
		}
	}
	return strings.Join(parts, "&")
}

func awsQueryEscape(s string) string {
	return strings.ReplaceAll(url.QueryEscape(s), "+", "%20")
}

func s3HMAC(key []byte, value string) []byte {
	h := hmac.New(sha256.New, key)
	h.Write([]byte(value))
	return h.Sum(nil)
}
