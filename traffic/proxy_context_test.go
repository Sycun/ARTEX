package traffic

import (
	"encoding/base64"
	"net/http"
	"net/url"
	"testing"

	"github.com/Autumn-27/artex/egress"
)

func TestFormatAndParseProxyContextURL(t *testing.T) {
	tagged := FormatProxyContextURL("http://127.0.0.1:18080", SourceIdentity{
		Scope:     "task",
		OwnerID:   "42",
		SessionID: "conv-7",
		IntentID:  9,
	})
	u, err := url.Parse(tagged)
	if err != nil || u.User == nil {
		t.Fatalf("expected userinfo in tagged URL %q, err=%v", tagged, err)
	}
	pwd, _ := u.User.Password()
	hdr := make(http.Header)
	hdr.Set("Proxy-Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(u.User.Username()+":"+pwd)))

	got, paced, ok := parseAndStripProxyContext(hdr)
	if !ok || paced {
		t.Fatalf("parseAndStripProxyContext ok=%v paced=%v", ok, paced)
	}
	if got.Scope != "task" || got.OwnerID != "42" || got.SessionID != "conv-7" || got.IntentID != 9 {
		t.Fatalf("unexpected parsed identity: %+v", got)
	}
	if hdr.Get("Proxy-Authorization") != "" {
		t.Fatalf("expected Proxy-Authorization stripped, got %q", hdr.Get("Proxy-Authorization"))
	}

	// Paced URL preserves pace marker while carrying source context.
	pacedURL := FormatProxyContextURL(egress.MarkProxyURL("http://127.0.0.1:18080"), SourceIdentity{
		Scope:   "session",
		OwnerID: "conv-3",
	})
	pu, err := url.Parse(pacedURL)
	if err != nil || pu.User == nil {
		t.Fatalf("parse paced tagged URL: %v", err)
	}
	ppwd, _ := pu.User.Password()
	hdr.Set("Proxy-Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(pu.User.Username()+":"+ppwd)))
	got2, paced2, ok2 := parseAndStripProxyContext(hdr)
	if !ok2 || !paced2 || got2.Scope != "session" || got2.OwnerID != "conv-3" {
		t.Fatalf("expected paced session identity, got ok=%v paced=%v id=%+v", ok2, paced2, got2)
	}

	// Pre-existing external proxy credentials must not be overwritten.
	ext := "http://alice:secret@proxy.example.com:8080"
	if gotExt := FormatProxyContextURL(ext, SourceIdentity{Scope: "task", OwnerID: "1"}); gotExt != ext {
		t.Fatalf("expected external auth URL preserved, got %q", gotExt)
	}
}
