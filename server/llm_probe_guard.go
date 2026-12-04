package server

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/intercept"
	"github.com/Autumn-27/artex/llmhttp"
)

const llmProbeRedirectLimit = 5

// applyLLMProbeGuard refuses a connection test whose URL, redirect or proxy
// dials a non-public address. ARTEX_LLM_PRIVATE_ENDPOINTS=1 keeps the existing
// private-endpoint switch (RFC1918 and loopback) and still refuses metadata,
// link-local, unspecified and 0.0.0.0/8. The code-owned Ollama default
// 127.0.0.1:11434 stays reachable without that switch. SOCKS proxies are
// refused because the dialer cannot see the destination behind them.
func (s *Server) applyLLMProbeGuard(cfg *agent.Config) error {
	if err := refuseLLMSocks(cfg.Proxy); err != nil {
		return err
	}
	if err := s.guardLLMProbeURL(context.Background(), cfg.BaseURL); err != nil {
		return err
	}
	if err := s.guardLLMProbeURL(context.Background(), cfg.Proxy); err != nil {
		return err
	}
	cfg.Probe = &agent.ProbeDial{
		Control:       s.llmProbeDialControl(),
		CheckRedirect: s.sameOriginLLMProbeRedirect(),
	}
	return nil
}

func (s *Server) sameOriginLLMProbeRedirect() func(*http.Request, []*http.Request) error {
	return func(req *http.Request, via []*http.Request) error {
		if len(via) > 0 {
			origin := via[0].URL
			if !strings.EqualFold(req.URL.Scheme, origin.Scheme) || !strings.EqualFold(req.URL.Host, origin.Host) {
				return http.ErrUseLastResponse
			}
		}
		if len(via) >= llmProbeRedirectLimit {
			return errors.New("重定向次数过多")
		}
		return s.guardLLMProbeURL(req.Context(), req.URL.String())
	}
}

func isBuiltInOllamaDefault(format, baseURL string) bool {
	base := strings.TrimSpace(baseURL)
	return strings.EqualFold(strings.TrimSpace(format), "ollama") &&
		(base == "" || base == agent.DefaultOllamaBaseURL || strings.TrimRight(base, "/") == strings.TrimRight(agent.DefaultOllamaBaseURL, "/"))
}

// checkLLMProfileRoute validates a model profile's BaseURL and Proxy before it
// is persisted, matching the connection test's policy.
func (s *Server) checkLLMProfileRoute(ctx context.Context, format, baseURL, proxy string) error {
	if err := refuseLLMSocks(proxy); err != nil {
		return err
	}
	if err := s.guardLLMProbeURL(ctx, proxy); err != nil {
		return err
	}
	if isBuiltInOllamaDefault(format, baseURL) || strings.TrimSpace(baseURL) == "" {
		return nil
	}
	return s.guardLLMProbeURL(ctx, baseURL)
}

// guardRuntimeLLMConfig returns a copy of cfg whose HTTP client validates the
// proxy, every outgoing request URL, every dialled address, and every redirect
// against the model URL guard.
func (s *Server) guardRuntimeLLMConfig(cfg agent.Config) agent.Config {
	proxy := strings.TrimSpace(cfg.Proxy)
	defaultOllama := isBuiltInOllamaDefault(cfg.Provider(), cfg.BaseURL)
	guarded := cfg
	// Clear SOCKS proxies on the underlying builder so llmhttp.NewClient builds a
	// plain *http.Transport that InstallDialGuard can attach to; BeforeRequest
	// refuses every call with the SOCKS error so nothing leaves unguarded.
	socksErr := refuseLLMSocks(proxy)
	if socksErr != nil {
		guarded.Proxy = ""
	}
	guarded.Probe = &agent.ProbeDial{
		BeforeRequest: func(req *http.Request) error {
			if socksErr != nil {
				return socksErr
			}
			if proxy != "" {
				if err := s.guardLLMProbeURL(req.Context(), proxy); err != nil {
					return err
				}
			}
			if !defaultOllama {
				if err := s.guardLLMProbeURL(req.Context(), req.URL.String()); err != nil {
					return err
				}
			}
			return nil
		},
		Control:       s.llmProbeDialControl(),
		CheckRedirect: s.sameOriginLLMProbeRedirect(),
	}
	return guarded
}

func (s *Server) llmProbeHTTPClient(proxy string) (*http.Client, error) {
	if err := refuseLLMSocks(proxy); err != nil {
		return nil, err
	}
	if err := s.guardLLMProbeURL(context.Background(), proxy); err != nil {
		return nil, err
	}
	client, err := llmhttp.NewClient(proxy)
	if err != nil {
		return nil, err
	}
	if err := llmhttp.InstallDialGuard(client, s.llmProbeDialControl()); err != nil {
		return nil, err
	}
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= llmProbeRedirectLimit {
			return errors.New("重定向次数过多")
		}
		return s.guardLLMProbeURL(req.Context(), req.URL.String())
	}
	return client, nil
}

func refuseLLMSocks(proxy string) error {
	u, err := url.Parse(strings.TrimSpace(proxy))
	if err != nil || u == nil {
		return nil
	}
	if strings.EqualFold(u.Scheme, "socks5") || strings.EqualFold(u.Scheme, "socks5h") {
		return errors.New("连接测试不接受 SOCKS 代理，拨号时看不到真实目标")
	}
	return nil
}

func (s *Server) guardLLMProbeURL(ctx context.Context, raw string) error {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		if u != nil && (u.Scheme == "http" || u.Scheme == "https") && u.Hostname() == "" {
			return errors.New("目标地址不允许")
		}
		// A proxy or base URL that is not an http(s) URL is rejected by the
		// client builder. Hostless values are not probed.
		if u == nil || u.Scheme == "" || u.Hostname() == "" {
			return nil
		}
		return errors.New("目标地址不允许")
	}
	port, ok := llmProbePort(u)
	if !ok {
		return errors.New("目标地址不允许")
	}
	host := u.Hostname()
	if ip, err := netip.ParseAddr(host); err == nil {
		if !s.llmProbeAllows(ip, port) {
			return errors.New("目标地址不允许")
		}
		return nil
	}
	lower := strings.ToLower(strings.TrimSuffix(host, "."))
	if lower == "localhost" || strings.HasSuffix(lower, ".localhost") {
		if !s.llmProbeAllows(netip.MustParseAddr("127.0.0.1"), port) {
			return errors.New("目标地址不允许")
		}
		return nil
	}
	lookupCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	addrs, err := net.DefaultResolver.LookupNetIP(lookupCtx, "ip", host)
	if err != nil || len(addrs) == 0 {
		return errors.New("无法解析目标主机")
	}
	for _, addr := range addrs {
		if !s.llmProbeAllows(addr, port) {
			return errors.New("目标地址不允许")
		}
	}
	return nil
}

func llmProbePort(u *url.URL) (int, bool) {
	if p := u.Port(); p != "" {
		n, err := strconv.Atoi(p)
		if err != nil || n < 1 || n > 65535 {
			return 0, false
		}
		return n, true
	}
	switch strings.ToLower(u.Scheme) {
	case "http":
		return 80, true
	case "https":
		return 443, true
	default:
		return 0, false
	}
}

func (s *Server) llmProbeAllows(addr netip.Addr, port int) bool {
	if !addr.IsValid() {
		return false
	}
	addr = addr.Unmap().WithZone("")
	if s != nil && s.allowLoopbackModels && addr.IsLoopback() {
		return true
	}
	if addr.String() == "127.0.0.1" && port == 11434 {
		return true
	}
	if !intercept.IsNonPublicAddr(addr) {
		return true
	}
	if !allowPrivateLLMEndpoints() {
		return false
	}
	if addr.IsLoopback() {
		return true
	}
	return addr.IsPrivate() && intercept.ValidateExemptionHost(addr.String()) == nil
}

func (s *Server) llmProbeDialControl() func(string, string, syscall.RawConn) error {
	return func(_, address string, _ syscall.RawConn) error {
		host, portStr, err := net.SplitHostPort(address)
		if err != nil {
			return errors.New("目标地址不允许")
		}
		port, err := strconv.Atoi(portStr)
		if err != nil {
			return errors.New("目标地址不允许")
		}
		addr, err := netip.ParseAddr(host)
		if err != nil || !s.llmProbeAllows(addr, port) {
			return errors.New("目标地址不允许")
		}
		return nil
	}
}
