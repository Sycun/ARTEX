// Package enrich is the engine-side (non-AI) asset auto-completion layer described
// in docs/资产模型与自动关联设计.md §5: an async worker pool that resolves domains
// (dnsx) and probes web assets (HTTP, through the recording proxy) and writes the
// results back into the asset graph — creating IP/port nodes, resolves/exposes
// edges, and filling attrs.dns / attrs.http. A domain is resolved only when the
// target scope of the asking call approves the name; HTTP probing is gated
// by RoE (§5.2).
package enrich

import (
	"context"
	"crypto/tls"
	"fmt"
	"html"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/egress"
	"github.com/Autumn-27/artex/intercept"
	"github.com/Autumn-27/artex/internal/httpidentity"
	"github.com/Autumn-27/artex/sandbox"

	"github.com/projectdiscovery/dnsx/libs/dnsx"
)

type jobKind int

const (
	jobDNS  jobKind = iota // resolve a domain
	jobHTTP                // probe a web asset (site)
)

type job struct {
	kind jobKind
	id   int64  // asset id (domain for DNS, site for HTTP)
	arg  string // host (DNS) or url (HTTP)
	ctx  context.Context
}

// Engine owns the resolver, the proxy-routed HTTP client, and the worker pool.
type Engine struct {
	as     *db.AssetStore
	resolv *dnsx.DNSX
	client *http.Client

	// sandboxPolicy returns the task's egress policy while the panel runs in
	// ARTEX_SANDBOX=required mode, nil otherwise. It is set once, before jobs.
	sandboxPolicy func(context.Context) *sandbox.EgressPolicy

	jobs   chan job
	cool   sync.Map // dedup/cooldown: "kind:id" -> time.Time (last run)
	once   sync.Once
	closed chan struct{}
}

const (
	cooldown    = 5 * time.Minute
	httpTimeout = 12 * time.Second
	queueSize   = 1024
)

// New builds the engine. proxy() returns the recording-proxy address to route HTTP
// probes through (so they land in the traffic store), evaluated per request so the
// runtime traffic-capture toggle takes effect live; "" = direct. Returns a usable
// engine even if the resolver fails to init (DNS becomes a no-op).
func New(as *db.AssetStore, proxy func() string, workers int) *Engine {
	if workers <= 0 {
		workers = 4
	}
	resolv := resolverFromEnv()
	e := &Engine{
		as:     as,
		resolv: resolv,
		client: buildClient(proxy),
		jobs:   make(chan job, queueSize),
		closed: make(chan struct{}),
	}
	for i := 0; i < workers; i++ {
		go e.worker()
	}
	return e
}

// buildClient returns an HTTP client that dials via the recording proxy (resolved
// per-request via proxy(), so the traffic-capture toggle applies live) and skips
// TLS verification (the proxy re-signs with its MITM CA; targets are often
// self-signed — this is a pentest probe).
func buildClient(proxy func() string) *http.Client {
	tr := &http.Transport{
		TLSClientConfig:     &tls.Config{InsecureSkipVerify: true},
		DisableKeepAlives:   true,
		TLSHandshakeTimeout: httpTimeout,
		DialContext:         intercept.PinnedDialer("enrich", true),
	}
	if proxy != nil {
		tr.Proxy = func(req *http.Request) (*url.URL, error) {
			if intercept.GateOn(req.Context()) {
				return nil, nil // direct: the dialer decides on the target
			}
			p := proxy()
			if p == "" {
				return nil, nil // direct
			}
			return url.Parse(p)
		}
	}
	return &http.Client{
		Transport: egress.Dynamic("enrich", tr),
		Timeout:   httpTimeout,
		// cap redirects; keep them within scope by re-checking at probe time
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// SetSandboxPolicy installs the source of the task egress policy applied to
// panel-side HTTP probes while ARTEX_SANDBOX=required.
func (e *Engine) SetSandboxPolicy(policy func(context.Context) *sandbox.EgressPolicy) {
	e.sandboxPolicy = policy
}

func sandboxClient(policy *sandbox.EgressPolicy) *http.Client {
	gate := intercept.PinnedDialer("enrich", true)
	tr := &http.Transport{
		TLSClientConfig:     &tls.Config{InsecureSkipVerify: true},
		DisableKeepAlives:   true,
		TLSHandshakeTimeout: httpTimeout,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, portStr, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, fmt.Errorf("sandbox enrich blocked invalid target %q: %w", addr, err)
			}
			port, err := strconv.Atoi(portStr)
			if err != nil || port <= 0 || port > 65535 {
				return nil, fmt.Errorf("sandbox enrich blocked invalid port %q", portStr)
			}
			ip, err := policy.ResolveAndCheck(ctx, host)
			if err != nil {
				return nil, fmt.Errorf("sandbox enrich blocked: %w", err)
			}
			ctx = intercept.WithSandboxIdentity(ctx, host, ip)
			return gate(ctx, network, net.JoinHostPort(ip.String(), portStr))
		},
	}
	return &http.Client{
		Transport:     egress.Dynamic("enrich", tr),
		Timeout:       httpTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// ResolveDomain enqueues a DNS resolution for a domain asset. host is the FQDN.
// ctx carries the target scope of the call that asks for the lookup: the lookup
// runs only if that scope approves host when the job runs. No-op for an empty engine.
func (e *Engine) ResolveDomain(ctx context.Context, id int64, host string) {
	e.enqueue(job{jobDNS, id, host, context.WithoutCancel(ctx)})
}

// ProbeSite enqueues an HTTP probe for a web-asset (site). rawURL is the site URL.
func (e *Engine) ProbeSite(ctx context.Context, id int64, rawURL string) {
	e.enqueue(job{jobHTTP, id, rawURL, ctx})
}

func (e *Engine) enqueue(j job) {
	if e == nil || id0(j.id) || j.arg == "" {
		return
	}
	select {
	case e.jobs <- j:
	default: // queue full → drop (best-effort enrichment)
		log.Printf("[enrich] 队列已满，丢弃任务 kind=%d id=%d", j.kind, j.id)
	}
}

func id0(id int64) bool { return id <= 0 }

// Close stops the workers (idempotent).
func (e *Engine) Close() {
	if e == nil {
		return
	}
	e.once.Do(func() { close(e.closed) })
}

func (e *Engine) worker() {
	for {
		select {
		case <-e.closed:
			return
		case j := <-e.jobs:
			if e.onCooldown(j) {
				continue
			}
			switch j.kind {
			case jobDNS:
				if err := e.lookupAllowed(j.ctx, j.arg); err != nil {
					log.Printf("[enrich] DNS lookup refused host=%s err=%v", j.arg, err)
				} else {
					e.doDNS(j.id, j.arg)
				}
			case jobHTTP:
				e.doHTTP(j.ctx, j.id, j.arg)
			}
		}
	}
}

// onCooldown returns true (skip) if this (kind,id) ran within the cooldown window.
func (e *Engine) onCooldown(j job) bool {
	key := string(rune(j.kind)) + ":" + itoa(j.id)
	if v, ok := e.cool.Load(key); ok {
		if t, ok := v.(time.Time); ok && time.Since(t) < cooldown {
			return true
		}
	}
	e.cool.Store(key, time.Now())
	return false
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

// ---- DNS ----

// lookupAllowed decides, when a DNS job is about to run, whether the panel may
// resolve host. The target gate on the scope ctx carries refuses a name nothing
// approved, and while ARTEX_SANDBOX is required the task egress scope is
// checked on the name before anything is resolved.
func (e *Engine) lookupAllowed(ctx context.Context, host string) error {
	if err := intercept.LookupAllowed(ctx, host); err != nil {
		return err
	}
	if e.sandboxPolicy != nil {
		if policy := e.sandboxPolicy(ctx); policy != nil && !policy.AllowsDomain(host) {
			return fmt.Errorf("sandbox egress denied: domain %q is not in the task scope", host)
		}
	}
	return nil
}

func (e *Engine) doDNS(id int64, host string) {
	if e.resolv == nil {
		return
	}
	data, err := e.resolv.QueryMultiple(host)
	if err != nil || data == nil {
		return
	}
	ips := uniq(append(append([]string{}, data.A...), data.AAAA...))
	// Upsert resolved IPs into the asset store.
	for _, ip := range ips {
		_, _ = e.as.UpsertIP(db.UpsertIPReq{
			IP:           ip,
			BoundDomains: []string{host},
		})
	}
	// Record A records as subdomains if host looks like a subdomain.
	for _, a := range data.A {
		_, _ = e.as.UpsertSubdomain(db.UpsertSubdomainReq{
			Domain:      host,
			RecordType:  "A",
			RecordValue: []string{a},
		})
	}
	for _, aaaa := range data.AAAA {
		_, _ = e.as.UpsertSubdomain(db.UpsertSubdomainReq{
			Domain:      host,
			RecordType:  "AAAA",
			RecordValue: []string{aaaa},
		})
	}
	for _, cname := range data.CNAME {
		_, _ = e.as.UpsertSubdomain(db.UpsertSubdomainReq{
			Domain:      host,
			RecordType:  "CNAME",
			RecordValue: []string{cname},
		})
	}
}

// ---- HTTP probe ----

var reTitle = regexp.MustCompile(`(?is)<title[^>]*>(.*?)</title>`)

func (e *Engine) doHTTP(ctx context.Context, id int64, rawURL string) {
	if ctx == nil {
		ctx = context.Background()
	}
	host := hostOf(rawURL)
	if host == "" {
		return
	}
	req, err := http.NewRequestWithContext(ctx, "GET", rawURL, nil)
	if err != nil {
		return
	}
	httpidentity.Apply(req)
	client := e.client
	if e.sandboxPolicy != nil {
		if policy := e.sandboxPolicy(ctx); policy != nil {
			if err := policy.CheckURL(ctx, rawURL); err != nil {
				log.Printf("[enrich] HTTP probe blocked by sandbox egress policy url=%s err=%v", rawURL, err)
				return
			}
			client = sandboxClient(policy)
		}
	}
	resp, err := client.Do(req)
	if err != nil {
		return
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20)) // cap 1 MiB
	statusCode := resp.StatusCode
	bodyLen := int64(len(body))
	title := extractTitle(body)
	_, _ = e.as.UpsertHTTPService(db.UpsertHTTPServiceReq{
		URL:           rawURL,
		StatusCode:    &statusCode,
		ContentLength: &bodyLen,
		PageTitle:     title,
	})
}

func extractTitle(body []byte) string {
	m := reTitle.FindSubmatch(body)
	if m == nil {
		return ""
	}
	return strings.TrimSpace(html.UnescapeString(string(m[1])))
}

func hostOf(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return ""
	}
	return u.Hostname()
}

func isBlank(v any) bool {
	switch x := v.(type) {
	case nil:
		return true
	case string:
		return x == ""
	case float64:
		return x == 0
	case int:
		return x == 0
	}
	return false
}

func uniq(in []string) []string {
	seen := map[string]struct{}{}
	out := in[:0]
	for _, s := range in {
		if _, ok := seen[s]; ok {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	return out
}
