package intercept

import (
	"context"
	"net/netip"
	"testing"
)

func TestWithSandboxIdentityCanonicalizesHostname(t *testing.T) {
	ip := netip.MustParseAddr("203.0.113.5")
	ctx := WithSandboxIdentity(context.Background(), " Example.COM. ", ip)
	host, got, ok := sandboxIdentityFor(ctx, "203.0.113.5:443")
	if !ok || host != "example.com" || got != ip {
		t.Fatalf("identity = %q %v %v", host, got, ok)
	}
	if _, _, ok := sandboxIdentityFor(ctx, "203.0.113.9:443"); ok {
		t.Fatal("a different address must not reuse the hostname")
	}
	mapped := WithSandboxIdentity(context.Background(), "example.com", netip.MustParseAddr("::ffff:203.0.113.5"))
	if _, _, ok := sandboxIdentityFor(mapped, "203.0.113.5:80"); !ok {
		t.Fatal("an IPv4-mapped address must match its unmapped form")
	}
	if ctx := WithSandboxIdentity(context.Background(), "203.0.113.5", ip); ctx.Value(sandboxIdentityKey{}) != nil {
		t.Fatal("a literal IP is not a hostname an operator can pin")
	}
	if ctx := WithSandboxIdentity(context.Background(), "127.1", ip); ctx.Value(sandboxIdentityKey{}) != nil {
		t.Fatal("a short IPv4 form is not a hostname")
	}
}
