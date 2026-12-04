package enrich

import (
	"errors"
	"strings"
	"testing"
)

func TestResolveResolverList(t *testing.T) {
	read := func(string) ([]byte, error) {
		return []byte("# comment\nnameserver 192.0.2.53\nnameserver 2001:db8::53\nnameserver not a server\n"), nil
	}
	got, disabled, err := resolveResolverList("", read)
	if err != nil || disabled || strings.Join(got, ",") != "udp:192.0.2.53:53,udp:[2001:db8::53]:53" {
		t.Fatalf("system resolvers = %v disabled=%v err=%v", got, disabled, err)
	}
	if _, disabled, err = resolveResolverList("off", read); err != nil || !disabled {
		t.Fatalf("off = disabled %v err %v", disabled, err)
	}
	if _, _, err = resolveResolverList("10.1.1.1, tcp:10.1.1.1:53", read); err == nil {
		t.Fatal("tcp resolver accepted")
	}
	got, disabled, err = resolveResolverList("192.0.2.1, 192.0.2.1:5353, dns.example:53", read)
	if err != nil || disabled {
		t.Fatal(err)
	}
	want := "udp:192.0.2.1:53,udp:192.0.2.1:5353,udp:dns.example:53"
	if strings.Join(got, ",") != want {
		t.Fatalf("list = %s, want %s", strings.Join(got, ","), want)
	}
	got, disabled, err = resolveResolverList("", func(string) ([]byte, error) { return nil, errors.New("missing") })
	if err != nil || disabled || len(got) != 0 {
		t.Fatalf("missing resolv.conf = %v %v %v", got, disabled, err)
	}
}

func TestNewResolverOffLeavesDNSDisabled(t *testing.T) {
	if got := newResolver("off", osReadNever); got != nil {
		t.Fatal("off still built a resolver")
	}
	if got := newResolver("not a resolver", osReadNever); got != nil {
		t.Fatal("invalid setting still built a resolver")
	}
}

func osReadNever(string) ([]byte, error) { return nil, errors.New("unread") }
