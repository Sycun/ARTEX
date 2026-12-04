package db

import (
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"strings"
	"unicode"

	"golang.org/x/net/idna"
)

func CanonicalInterceptDomain(s string) string {
	d, _ := canonicalInterceptDomain(s)
	return d
}

func canonicalInterceptDomain(s string) (d string, mapped bool) {
	d = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(s)), ".")
	if d == "" {
		return "", false
	}
	if ascii, err := idna.Lookup.ToASCII(d); err == nil && ascii != "" {
		return ascii, true
	}
	return d, false
}

func ValidInterceptDomain(s string) (string, error) {
	for _, r := range strings.TrimSpace(s) {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return "", fmt.Errorf("包含空白或控制字符")
		}
	}
	d, mapped := canonicalInterceptDomain(s)
	if d == "" {
		return "", fmt.Errorf("域名为空")
	}
	if _, err := netip.ParseAddr(d); err == nil {
		return "", fmt.Errorf("是 IP 地址（请使用 exact_ip 或 cidr）")
	}
	labels := strings.Split(d, ".")
	for _, l := range labels {
		if l == "" {
			return "", fmt.Errorf("存在空标签（前导、连续或多余结尾点号）")
		}
	}
	if len(labels) < 2 {
		return "", fmt.Errorf("至少包含两个标签（如 example.com）")
	}
	if strings.Trim(labels[len(labels)-1], "0123456789") == "" {
		return "", fmt.Errorf("末级标签全为数字（IP 请使用 exact_ip 或 cidr）")
	}
	if strings.ContainsAny(d, "*/:") {
		return "", fmt.Errorf("包含 URL 或通配符字符（*、/ 或 :）")
	}
	if !mapped {
		for _, r := range d {
			if r > unicode.MaxASCII {
				return "", fmt.Errorf("不是合法的国际化域名")
			}
		}
		for _, l := range labels {
			if strings.HasPrefix(l, "xn--") {
				return "", fmt.Errorf("包含无效的 punycode 标签：%s", l)
			}
		}
	}
	return d, nil
}

func ValidFuzzyDomainPattern(s string) (string, error) {
	t := strings.TrimSpace(s)
	for _, r := range t {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return "", fmt.Errorf("包含空白或控制字符")
		}
	}
	if strings.Contains(t, "..") {
		return "", fmt.Errorf("存在连续点号")
	}
	d := CanonicalInterceptDomain(t)
	if d == "" {
		return "", fmt.Errorf("域名为空")
	}
	if strings.Contains(d, "..") {
		return "", fmt.Errorf("存在连续点号")
	}
	return d, nil
}

func domainSuffixDomain(s string) string {
	d := strings.TrimSpace(s)
	if rest, ok := strings.CutPrefix(d, "*."); ok {
		return rest
	}
	return strings.TrimPrefix(d, ".")
}

func DomainSuffixPattern(s string) string {
	return CanonicalInterceptDomain(domainSuffixDomain(s))
}

func ValidDomainSuffixPattern(s string) (string, error) {
	return ValidInterceptDomain(domainSuffixDomain(s))
}

func CanonicalInterceptIP(s string) (string, bool) {
	a, err := netip.ParseAddr(strings.TrimSpace(s))
	if err != nil {
		return "", false
	}
	return a.Unmap().WithZone("").String(), true
}

// 资产拦截规则的匹配/执行层。asset_intercept.go 只负责规则存储，这里负责把
// 「目标资产」的域名/IP/URL 与启用中的规则做匹配。供 agent 工具（add_intent、
// insert_assets）在下发意图 / 插入资产前调用，命中则拒绝。

// AssetInterceptKindLabel 返回 kind 的中文标签，用于给 agent 的说明消息。
func AssetInterceptKindLabel(kind string) string {
	switch kind {
	case "exact_domain":
		return "域名(全等)"
	case "exact_ip":
		return "IP(全等)"
	case "exact_url":
		return "URL(全等)"
	case "domain_suffix":
		return "域名(后缀)"
	case "fuzzy_domain":
		return "域名(模糊)"
	case "fuzzy_ip":
		return "IP(模糊)"
	case "fuzzy_url":
		return "URL(模糊)"
	case "cidr":
		return "CIDR 网段"
	}
	return kind
}

// Reason 返回一条可读的命中原因，形如：命中资产拦截规则 [域名(模糊): .gov.cn]（备注）。
func (r AssetInterceptRule) Reason() string {
	s := fmt.Sprintf("命中资产拦截规则 [%s: %s]", AssetInterceptKindLabel(r.Kind), r.Pattern)
	if note := strings.TrimSpace(r.Note); note != "" {
		s += "（" + note + "）"
	}
	return s
}

// matchOne 判断单条启用规则是否命中给定的域名/IP/URL 候选串，返回命中的具体值。
func matchOne(r AssetInterceptRule, domains, ips, urls []string) (string, bool) {
	p := strings.TrimSpace(r.Pattern)
	if p == "" {
		return "", false
	}
	switch r.Kind {
	case "exact_domain":
		want := CanonicalInterceptDomain(p)
		if want == "" {
			return "", false
		}
		for _, d := range domains {
			if CanonicalInterceptDomain(d) == want {
				return d, true
			}
		}
	case "exact_ip":
		want, ok := CanonicalInterceptIP(p)
		if !ok {
			return "", false
		}
		for _, ip := range ips {
			if got, ok := CanonicalInterceptIP(ip); ok && got == want {
				return ip, true
			}
		}
	case "exact_url":
		for _, u := range urls {
			if strings.TrimSpace(u) == p {
				return u, true
			}
		}
	case "domain_suffix":
		want := DomainSuffixPattern(p)
		if want == "" {
			return "", false
		}
		for _, d := range domains {
			if cd := CanonicalInterceptDomain(d); cd == want || strings.HasSuffix(cd, "."+want) {
				return d, true
			}
		}
	case "fuzzy_domain":
		lp := CanonicalInterceptDomain(p)
		if lp == "" {
			return "", false
		}
		for _, d := range domains {
			if cd := CanonicalInterceptDomain(d); cd != "" && strings.Contains(cd, lp) {
				return d, true
			}
		}
	case "fuzzy_ip":
		lp := strings.ToLower(p)
		if c, ok := CanonicalInterceptIP(p); ok {
			lp = c
		}
		for _, ip := range ips {
			raw := strings.ToLower(strings.TrimSpace(ip))
			if raw == "" {
				continue
			}
			if strings.Contains(raw, lp) {
				return ip, true
			}
			if c, ok := CanonicalInterceptIP(raw); ok && strings.Contains(c, lp) {
				return ip, true
			}
		}
	case "fuzzy_url":
		lp := strings.ToLower(p)
		for _, u := range urls {
			if u != "" && strings.Contains(strings.ToLower(u), lp) {
				return u, true
			}
		}
	case "cidr":
		_, ipnet, err := net.ParseCIDR(p)
		if err != nil {
			return "", false
		}
		for _, ip := range ips {
			if c, ok := CanonicalInterceptIP(ip); ok && ipnet.Contains(net.ParseIP(c)) {
				return ip, true
			}
		}
	}
	return "", false
}

// MatchAssetInterceptRules 返回第一条命中给定 域名/IP/URL 候选串的启用规则，及命中的具体值。
// 供 insert_assets 用原始输入（尚未落库的 assetInputItem）匹配。
func MatchAssetInterceptRules(rules []AssetInterceptRule, domains, ips, urls []string) (AssetInterceptRule, string, bool) {
	for _, r := range rules {
		if !r.Enabled {
			continue
		}
		if v, ok := matchOne(r, domains, ips, urls); ok {
			return r, v, true
		}
	}
	return AssetInterceptRule{}, "", false
}

// interceptCandidates 提取一个已落库资产用于拦截匹配的 域名/IP/URL 候选串。
// URL 的 host 会被拆出并归类，使「只带 URL」的服务类资产也能被 域名/IP 规则命中。
func (a *Asset) interceptCandidates() (domains, ips, urls []string) {
	add := func(dst *[]string, s string) {
		if s = strings.TrimSpace(s); s != "" {
			*dst = append(*dst, s)
		}
	}
	add(&domains, a.Domain)
	add(&domains, a.RootDomain)
	for _, d := range a.BoundDomains {
		add(&domains, d)
	}
	add(&ips, a.IP)
	add(&urls, a.URL)
	if a.URL != "" {
		if u, err := url.Parse(a.URL); err == nil {
			if h := u.Hostname(); h != "" {
				if _, ok := CanonicalInterceptIP(h); ok {
					add(&ips, h)
				} else {
					add(&domains, h)
				}
			}
		}
	}
	return domains, ips, urls
}

// InterceptLabel 返回资产的简短标识，用于给 agent 的说明消息。
func (a *Asset) InterceptLabel() string {
	var target string
	switch {
	case a.Domain != "":
		target = a.Domain
	case a.URL != "":
		target = a.URL
	case a.IP != "":
		target = a.IP
	default:
		target = fmt.Sprintf("#%d", a.ID)
	}
	return fmt.Sprintf("资产#%d[%s] %s", a.ID, a.Type, target)
}

// hasEnabledRule 判断规则集里是否存在任一启用规则。
func hasEnabledRule(rules []AssetInterceptRule) bool {
	for _, r := range rules {
		if r.Enabled {
			return true
		}
	}
	return false
}

// AssetGateDecision 是「先拦截后允许」闸门对一组候选串的判定结果。
type AssetGateDecision struct {
	Allowed bool
	Reason  string // 被拒原因（不含资产标识）；Allowed=true 时为空
}

// EvaluateAssetGate 执行任务级闸门判定：
//  1. 命中任一启用的 blockRules → 拒绝（拦截原因）。
//  2. 否则若 allowRules 存在启用项且都不命中 → 拒绝（不在允许范围）。
//  3. 否则放行。
//
// allowRules 为空/无启用项时，允许闸门不生效（即不启用白名单，全部放行），
// 避免「未配置允许规则」把所有资产挡掉。
func EvaluateAssetGate(blockRules, allowRules []AssetInterceptRule, domains, ips, urls []string) AssetGateDecision {
	if rule, _, ok := MatchAssetInterceptRules(blockRules, domains, ips, urls); ok {
		return AssetGateDecision{Allowed: false, Reason: rule.Reason()}
	}
	if hasEnabledRule(allowRules) {
		if _, _, ok := MatchAssetInterceptRules(allowRules, domains, ips, urls); !ok {
			return AssetGateDecision{Allowed: false, Reason: "不在任务允许(白名单)范围内，不允许测试"}
		}
	}
	return AssetGateDecision{Allowed: true}
}

// AssetInterceptHit 描述一个被闸门拒绝的资产（拦截命中 或 不在允许范围）。
type AssetInterceptHit struct {
	Asset  *Asset
	Reason string // 可读原因
}

// Describe 返回一条可读的说明：资产信息 + 原因。
func (h AssetInterceptHit) Describe() string {
	return fmt.Sprintf("%s → %s", h.Asset.InterceptLabel(), h.Reason)
}

// ListAssetInterceptRules 是 *DB 同名方法的透传，让只持有 AssetStore 的调用方
// （如 agent 工具）也能读取规则。
func (s *AssetStore) ListAssetInterceptRules() ([]AssetInterceptRule, error) {
	return s.db.ListAssetInterceptRules()
}

// CheckAssetsIntercept 按 id 载入资产，逐个执行「先拦截后允许」闸门判定，返回所有
// 被拒的资产。拦截规则 = 全局 ∪ 任务级 block；允许规则 = 任务级 allow（仅本任务）。
// 无 id 时快速返回。用全局 GetByIDs（不受任务范围过滤）以保证拦截不被 scope 削弱。
func (s *AssetStore) CheckAssetsIntercept(taskID int64, ids []int64) ([]AssetInterceptHit, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	blockRules, err := s.db.ListAssetInterceptRules()
	if err != nil {
		return nil, err
	}
	var allowRules []AssetInterceptRule
	if taskID > 0 {
		tb, ta, err := s.TaskInterceptRulesSplit(taskID)
		if err != nil {
			return nil, err
		}
		blockRules = append(blockRules, tb...)
		allowRules = ta
	}
	// 既无拦截规则、也无启用的允许规则 → 无需判定，全部放行。
	if len(blockRules) == 0 && !hasEnabledRule(allowRules) {
		return nil, nil
	}
	assets, err := s.GetByIDs(ids)
	if err != nil {
		return nil, err
	}
	var hits []AssetInterceptHit
	for _, a := range assets {
		domains, ips, urls := a.interceptCandidates()
		if d := EvaluateAssetGate(blockRules, allowRules, domains, ips, urls); !d.Allowed {
			hits = append(hits, AssetInterceptHit{Asset: a, Reason: d.Reason})
		}
	}
	return hits, nil
}
