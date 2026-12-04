package traffic

import (
	"context"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/Autumn-27/artex/egress"
	mproxy "github.com/lqqyt2423/go-mitmproxy/proxy"
)

// paceWaitMax bounds the pacing wait of one request. Past it the request is
// sent unpaced: pacing never blocks a command indefinitely.
const paceWaitMax = 30 * time.Second

// Requestheaders runs for every request the proxy sees: the CONNECT that opens
// a tunnel, each request inside an intercepted tunnel, and each plain-HTTP
// request. The recording proxy takes no credentials, so a Proxy-Authorization
// header is only ever meant for it (clients send the proxy URL's userinfo
// there): it is dropped here, before anything is forwarded, and never reaches
// the target or the recording. When it carries the pace marker
// (egress.PaceUser), the client connection is marked; every request on it,
// including those inside its tunnel, is then paced by the current noise
// profile before it goes upstream. Unmarked connections are not paced here.
func (s *sink) Requestheaders(f *mproxy.Flow) {
	if f == nil || f.Request == nil {
		return
	}
	if f.Request.Header == nil {
		f.Request.Header = make(http.Header)
	}
	// An explicit empty User-Agent suppresses net/http's automatic default.
	if _, present := f.Request.Header["User-Agent"]; !present {
		f.Request.Header.Set("User-Agent", "")
	}
	if f.ConnContext == nil || f.ConnContext.ClientConn == nil {
		return
	}
	id := f.ConnContext.ClientConn.Id
	if egress.IsPaceMarker(f.Request.Header.Get("Proxy-Authorization")) {
		s.paced.Store(id, struct{}{})
	} else if s.t != nil {
		if _, paced := s.t.resolveSourceForConn(flowClientAddr(f), f.Request.Header); paced {
			s.paced.Store(id, struct{}{})
		}
	}
	f.Request.Header.Del("Proxy-Authorization")
	if f.Request.Method == http.MethodConnect || f.Request.URL == nil {
		return
	}
	if otherUpstream(f) {
		f.UseSeparateClient = true
	}
	if _, marked := s.paced.Load(id); marked {
		pace(f)
	}
}

func otherUpstream(f *mproxy.Flow) bool {
	cc := f.ConnContext
	if cc.ServerConn == nil || cc.ClientConn.Tls || !strings.EqualFold(f.Request.URL.Scheme, "http") {
		return false
	}
	port := f.Request.URL.Port()
	if port == "" {
		port = "80"
	}
	return !strings.EqualFold(net.JoinHostPort(f.Request.URL.Hostname(), port), cc.ServerConn.Address)
}

// ClientDisconnected forgets a closed connection's mark, and asks for a sweep
// of the request snapshots its flows may have left (rewrite_flow.go).
func (s *sink) ClientDisconnected(c *mproxy.ClientConn) {
	if c != nil {
		s.paced.Delete(c.Id)
		if s.t != nil && c.Conn != nil && c.Conn.RemoteAddr() != nil {
			s.t.connAttr.Delete(c.Conn.RemoteAddr().String())
		}
	}
	if s.t != nil && s.t.snaps != nil {
		s.t.snaps.requestSweep()
	}
}

// pace waits for the request's host under the current noise profile, bounded
// by paceWaitMax and by the request's own context. Off returns at once.
func pace(f *mproxy.Flow) {
	ctx := context.Background()
	if raw := f.Request.Raw(); raw != nil {
		ctx = raw.Context()
	}
	ctx, cancel := context.WithTimeout(ctx, paceWaitMax)
	defer cancel()
	host := egress.HostKey(f.Request.URL)
	if err := egress.Wait(ctx, host); err != nil {
		slog.Warn("[traffic] pacing request stopped waiting, sending unpaced", "host", host, "err", err)
	}
}
