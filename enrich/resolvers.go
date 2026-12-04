package enrich

import (
	"fmt"
	"log"
	"net"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/miekg/dns"
	"github.com/projectdiscovery/dnsx/libs/dnsx"
)

// dnsResolversEnv selects the resolvers DNS enrichment may query. DNS leaves
// the panel directly, not through the recording proxy, so it is a separate
// egress boundary.
//
//	unset   use the deployment's own resolvers (/etc/resolv.conf)
//	off     disable DNS enrichment (fail closed)
//	list    comma-separated IP, IP:port or host:port entries
//
// Public resolvers are not hardcoded. A host with no usable resolver keeps
// enrichment disabled instead of falling back to one.
const dnsResolversEnv = "ARTEX_DNS_RESOLVERS"

const resolvConfPath = "/etc/resolv.conf"

func newResolver(setting string, readFile func(string) ([]byte, error)) *dnsx.DNSX {
	resolvers, disabled, err := resolveResolverList(setting, readFile)
	switch {
	case disabled:
		log.Printf("[enrich] DNS 富集已由 %s 关闭", dnsResolversEnv)
		return nil
	case err != nil:
		log.Printf("[enrich] DNS 富集已关闭：%s 无效：%v", dnsResolversEnv, err)
		return nil
	case len(resolvers) == 0:
		log.Printf("[enrich] DNS 富集已关闭：没有可用解析器；设置 %s 或提供 %s", dnsResolversEnv, resolvConfPath)
		return nil
	}
	resolv, err := dnsx.New(dnsx.Options{
		BaseResolvers: resolvers,
		MaxRetries:    3,
		QuestionTypes: []uint16{dns.TypeA, dns.TypeAAAA, dns.TypeCNAME},
		Timeout:       4 * time.Second,
	})
	if err != nil {
		log.Printf("[enrich] dnsx 初始化失败，DNS 解析停用：%v", err)
		return nil
	}
	log.Printf("[enrich] DNS 富集解析器：%s", strings.Join(resolvers, ","))
	return resolv
}

// resolveResolverList parses the setting. disabled reports the explicit off
// switch; otherwise the returned list is what enrichment may query.
func resolveResolverList(setting string, readFile func(string) ([]byte, error)) (resolvers []string, disabled bool, err error) {
	raw := strings.TrimSpace(setting)
	switch strings.ToLower(raw) {
	case "off", "none", "disabled":
		return nil, true, nil
	case "":
		return systemResolvers(readFile), false, nil
	}
	for _, part := range strings.Split(raw, ",") {
		if strings.TrimSpace(part) == "" {
			continue
		}
		r, err := normalizeResolver(part)
		if err != nil {
			return nil, false, err
		}
		if !containsString(resolvers, r) {
			resolvers = append(resolvers, r)
		}
	}
	return resolvers, false, nil
}

// systemResolvers reads the deployment's configured nameservers. A missing or
// unreadable file yields no resolvers, which disables enrichment.
func systemResolvers(readFile func(string) ([]byte, error)) []string {
	raw, err := readFile(resolvConfPath)
	if err != nil {
		return nil
	}
	var out []string
	for _, line := range strings.Split(string(raw), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 || fields[0] != "nameserver" {
			continue
		}
		r, err := normalizeResolver(fields[1])
		if err != nil || containsString(out, r) {
			continue
		}
		out = append(out, r)
	}
	return out
}

// normalizeResolver accepts an IP, IP:port, host:port, or a dnsx-style
// udp:host:port entry and returns the udp:[[host]]:port form dnsx expects.
func normalizeResolver(entry string) (string, error) {
	s := strings.TrimSpace(entry)
	for _, prefix := range []string{"udp:", "tcp:"} {
		if strings.HasPrefix(s, prefix) {
			if prefix == "tcp:" {
				return "", fmt.Errorf("%q: only UDP resolvers are supported", entry)
			}
			s = strings.TrimPrefix(s, prefix)
		}
	}
	if s == "" {
		return "", fmt.Errorf("empty resolver")
	}
	if strings.Contains(s, "://") {
		return "", fmt.Errorf("%q: want host:port, not a URL", entry)
	}
	if ip, err := netip.ParseAddr(s); err == nil {
		return "udp:" + net.JoinHostPort(ip.String(), "53"), nil
	}
	host, port, err := net.SplitHostPort(s)
	if err != nil || host == "" || port == "" {
		return "", fmt.Errorf("%q: want an IP, IP:port or host:port", entry)
	}
	if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
		return "", fmt.Errorf("%q: invalid port %q", entry, port)
	}
	return "udp:" + net.JoinHostPort(host, port), nil
}

func containsString(list []string, want string) bool {
	for _, v := range list {
		if v == want {
			return true
		}
	}
	return false
}

func resolverFromEnv() *dnsx.DNSX {
	return newResolver(os.Getenv(dnsResolversEnv), os.ReadFile)
}
