package gateway

import (
	"net/netip"
	"testing"

	"github.com/eWloYW8/GraphWAN/internal/model"
)

func TestEffectivePrefixesCarveOut(t *testing.T) {
	overlay4 := netip.MustParsePrefix("10.42.0.0/24")
	entries := []Entry{
		{Interface: "gw0", Overlay: overlay4, Subnet: netip.MustParsePrefix("192.168.1.0/24"), Mode: model.GatewayOff},
		{Interface: "gw0", Overlay: overlay4, Subnet: netip.MustParsePrefix("0.0.0.0/0"), Mode: model.GatewayRoute},
	}
	prefixes := effectivePrefixes(entries, entries[1])
	if len(prefixes) == 0 {
		t.Fatal("expected non-empty complement prefixes")
	}
	for i, p := range prefixes {
		if p.Bits() == 0 {
			t.Fatalf("unexpected /0 prefix after carve-out: %s", p)
		}
		if p.Overlaps(netip.MustParsePrefix("192.168.1.0/24")) {
			t.Fatalf("carved-out subnet still overlapped by %s", p)
		}
		for j := i + 1; j < len(prefixes); j++ {
			if p.Overlaps(prefixes[j]) {
				t.Fatalf("returned prefixes overlap: %s and %s", p, prefixes[j])
			}
		}
	}
	contains := func(ip string) bool {
		addr := netip.MustParseAddr(ip)
		for _, p := range prefixes {
			if p.Contains(addr) {
				return true
			}
		}
		return false
	}
	if contains("192.168.1.1") || contains("192.168.1.254") {
		t.Fatal("carved-out GatewayOff address was included")
	}
	if !contains("8.8.8.8") || !contains("192.168.2.1") || !contains("10.0.0.1") {
		t.Fatal("non-excluded address missing from complement")
	}

	// IPv6 carve-out
	overlay6 := netip.MustParsePrefix("fd42::/64")
	entries6 := []Entry{
		{Interface: "gw1", Overlay: overlay6, Subnet: netip.MustParsePrefix("fd00:1::/64"), Mode: model.GatewayOff},
		{Interface: "gw1", Overlay: overlay6, Subnet: netip.MustParsePrefix("::/0"), Mode: model.GatewayRoute},
	}
	prefixes6 := effectivePrefixes(entries6, entries6[1])
	for _, p := range prefixes6 {
		if p.Contains(netip.MustParseAddr("fd00:1::1")) {
			t.Fatalf("IPv6 carved-out address included in %s", p)
		}
	}
	matchedV6 := false
	for _, p := range prefixes6 {
		if p.Contains(netip.MustParseAddr("2001:4860:4860::8888")) {
			matchedV6 = true
		}
	}
	if !matchedV6 {
		t.Fatal("IPv6 non-excluded address missing")
	}
}
