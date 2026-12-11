package sandbox

import (
	"net/netip"
	"testing"
)

func TestKubeNAT64DeniedRangesCannotBeApproved(t *testing.T) {
	fake, api := newFakeKubeAPI(t)
	backend := newTestKubeBackend(t, fake, api, func(cfg *KubeConfig) {
		cfg.ProxyDeniedCIDRs = []string{"198.51.100.0/24"}
	})
	policy, err := NewEgressPolicy("fixture", nil, []string{"64:ff9b::/96"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	policy.Never = backend.never
	for _, raw := range []string{
		"64:ff9b::a00:1",     // private IPv4 destination
		"64:ff9b::a9fe:a9fe", // metadata/link-local destination
		"64:ff9b::c633:6401", // configured IPv4 exclusion
	} {
		if policy.HostInScope(raw) {
			t.Errorf("approved NAT64 scope bypassed the deny list for %s", raw)
		}
	}
	for _, raw := range backend.cfg.ProxyDeniedCIDRs {
		translated := nat64Prefix(netip.MustParsePrefix(raw))
		if policy.HostInScope(translated.Addr().String()) {
			t.Errorf("NAT64 mapping of denied prefix %s remained reachable", raw)
		}
	}
}
