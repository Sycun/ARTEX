package traffic

import (
	"encoding/base64"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/Autumn-27/artex/egress"
	mproxy "github.com/lqqyt2423/go-mitmproxy/proxy"
)

// SourceIdentity identifies which task / session / intent originated a proxied request.
type SourceIdentity struct {
	Scope       string `json:"sandbox_scope,omitempty"`
	OwnerID     string `json:"sandbox_owner_id,omitempty"`
	ContainerID string `json:"container_id,omitempty"`
	SessionID   string `json:"session_id,omitempty"`
	IntentID    int64  `json:"intent_id,omitempty"`
	SrcIP       string `json:"src_ip,omitempty"`
}

// UpstreamResolver overrides the global upstream proxy for a specific traffic
// source (task / session). Returning (nil, true) forces a direct connection;
// returning (u, true) routes through u; returning (_, false) inherits the
// global upstream proxy.
type UpstreamResolver func(src SourceIdentity) (*url.URL, bool)

const proxyContextUserPrefix = "artexctx_"

// FormatProxyContextURL embeds a per-scope observability/routing tag
// (scope, owner_id, session_id, intent_id) as HTTP Basic Proxy-Authorization
// userinfo. The recording proxy parses and strips this header before forwarding
// upstream so it never reaches target servers or recorded exchanges.
func FormatProxyContextURL(baseProxyURL string, id SourceIdentity) string {
	baseProxyURL = strings.TrimSpace(baseProxyURL)
	if baseProxyURL == "" {
		return ""
	}
	u, err := url.Parse(baseProxyURL)
	if err != nil || u.Host == "" {
		return baseProxyURL
	}
	pwd := "x"
	if u.User != nil {
		if u.User.Username() == egress.PaceUser {
			pwd = egress.PaceUser
		} else {
			// Preserve real external proxy credentials untouched.
			return baseProxyURL
		}
	}
	q := url.Values{}
	if id.Scope != "" {
		q.Set("sc", id.Scope)
	}
	if id.OwnerID != "" {
		q.Set("ow", id.OwnerID)
	}
	if id.SessionID != "" {
		q.Set("sid", id.SessionID)
	}
	if id.IntentID > 0 {
		q.Set("iid", strconv.FormatInt(id.IntentID, 10))
	}
	if len(q) == 0 {
		return baseProxyURL
	}
	u.User = url.UserPassword(proxyContextUserPrefix+q.Encode(), pwd)
	return u.String()
}

// parseAndStripProxyContext extracts our internal Proxy-Authorization context
// tag (if present) and deletes the header so it is never forwarded to targets.
func parseAndStripProxyContext(h http.Header) (SourceIdentity, bool, bool) {
	if h == nil {
		return SourceIdentity{}, false, false
	}
	raw := strings.TrimSpace(h.Get("Proxy-Authorization"))
	if raw == "" {
		return SourceIdentity{}, false, false
	}
	scheme, enc, ok := strings.Cut(raw, " ")
	if !ok || !strings.EqualFold(scheme, "Basic") {
		return SourceIdentity{}, false, false
	}
	dec, err := base64.StdEncoding.DecodeString(strings.TrimSpace(enc))
	if err != nil {
		return SourceIdentity{}, false, false
	}
	user, pwd, ok := strings.Cut(string(dec), ":")
	if !ok || !strings.HasPrefix(user, proxyContextUserPrefix) {
		return SourceIdentity{}, false, false
	}
	h.Del("Proxy-Authorization")
	vals, err := url.ParseQuery(strings.TrimPrefix(user, proxyContextUserPrefix))
	if err != nil {
		return SourceIdentity{}, pwd == egress.PaceUser, false
	}
	var id SourceIdentity
	id.Scope = strings.TrimSpace(vals.Get("sc"))
	id.OwnerID = strings.TrimSpace(vals.Get("ow"))
	id.ContainerID = strings.TrimSpace(vals.Get("cid"))
	id.SessionID = strings.TrimSpace(vals.Get("sid"))
	if rawIID := strings.TrimSpace(vals.Get("iid")); rawIID != "" {
		if n, err := strconv.ParseInt(rawIID, 10, 64); err == nil && n > 0 {
			id.IntentID = n
		}
	}
	return id, pwd == egress.PaceUser, true
}

// SetUpstreamResolver installs an optional per-source upstream proxy resolver.
func (t *Traffic) SetUpstreamResolver(fn UpstreamResolver) {
	if t == nil {
		return
	}
	t.attrMu.Lock()
	t.upstreamResolver = fn
	t.attrMu.Unlock()
}

func (t *Traffic) resolveUpstreamForSource(src SourceIdentity) *url.URL {
	if t == nil {
		return nil
	}
	t.attrMu.RLock()
	fn := t.upstreamResolver
	t.attrMu.RUnlock()
	if fn != nil {
		if u, override := fn(src); override {
			return u
		}
	}
	return t.upstream.Load()
}

type connSourceEntry struct {
	src   SourceIdentity
	paced bool
}

func (t *Traffic) resolveSourceForConn(remoteAddr string, h http.Header) (SourceIdentity, bool) {
	if id, paced, ok := parseAndStripProxyContext(h); ok {
		if t != nil && remoteAddr != "" {
			t.connAttr.Store(remoteAddr, connSourceEntry{src: id, paced: paced})
		}
		return id, paced
	}
	if t != nil && remoteAddr != "" {
		if v, ok := t.connAttr.Load(remoteAddr); ok {
			if entry, ok := v.(connSourceEntry); ok {
				return entry.src, entry.paced
			}
		}
	}
	return SourceIdentity{}, false
}

func flowClientAddr(f *mproxy.Flow) string {
	if f == nil || f.ConnContext == nil || f.ConnContext.ClientConn == nil || f.ConnContext.ClientConn.Conn == nil || f.ConnContext.ClientConn.Conn.RemoteAddr() == nil {
		return ""
	}
	return f.ConnContext.ClientConn.Conn.RemoteAddr().String()
}
