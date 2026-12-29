package model

import (
	"fmt"
	"net/netip"
)

const MaxAdvertisedSubnets = 64
const MaxNetworkSubnets = 1024

var reservedPrefixes = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("127.0.0.0/8"),
	netip.MustParsePrefix("169.254.0.0/16"),
	netip.MustParsePrefix("224.0.0.0/4"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("::/128"),
	netip.MustParsePrefix("::1/128"),
	netip.MustParsePrefix("::ffff:0:0/96"),
	netip.MustParsePrefix("fe80::/10"),
	netip.MustParsePrefix("ff00::/8"),
}

func overlapsReserved(p netip.Prefix) bool {
	for _, r := range reservedPrefixes {
		if p.Overlaps(r) {
			return true
		}
	}
	return false
}

// AutoRoutes is an explicit per-membership allowlist, not an accept-all policy.
// Selections may outlive an advertisement; Agents install only current exports.
func validateAutoRoutes(overlay netip.Prefix, node Node) error {
	if len(node.AutoRoutes) > MaxAdvertisedSubnets || node.WireGuard != nil && len(node.AutoRoutes) != 0 {
		return fmt.Errorf("automatic subnet routes require an Agent and at most %d prefixes", MaxAdvertisedSubnets)
	}
	seen := map[netip.Prefix]bool{}
	for _, p := range node.AutoRoutes {
		if !p.IsValid() || p != p.Masked() || p.Bits() == 0 || p.Addr().Is4In6() || p.Addr().Zone() != "" ||
			p.Addr().BitLen() != overlay.Addr().BitLen() || p.Overlaps(overlay) ||
			(p.Bits() > 1 && overlapsReserved(p)) || seen[p] {
			return fmt.Errorf("invalid or duplicate automatic subnet route %s", p)
		}
		for _, own := range node.AdvertisedSubnets {
			if p.Overlaps(own.Prefix) {
				return fmt.Errorf("automatic route %s overlaps this node's own advertised subnet", p)
			}
		}
		seen[p] = true
	}
	return nil
}

func validateAdvertised(overlay netip.Prefix, entries []AdvertisedSubnet, seen map[netip.Prefix]bool) error {
	if len(entries) > MaxAdvertisedSubnets {
		return fmt.Errorf("at most %d advertised subnets per node", MaxAdvertisedSubnets)
	}
	for _, entry := range entries {
		p := entry.Prefix
		if !p.IsValid() || p != p.Masked() || p.Addr().Is4In6() || p.Addr().Zone() != "" ||
			p.Addr().BitLen() != overlay.Addr().BitLen() || p.Addr().IsMulticast() || p.Addr().IsLoopback() || p.Addr().IsLinkLocalUnicast() {
			return fmt.Errorf("invalid advertised subnet %s (use a canonical prefix of the overlay address family)", p)
		}
		// Broad routes including /0 are permitted. Overlay addresses always take
		// precedence; a subnet wholly inside the overlay is not an external subnet.
		if p.Bits() >= overlay.Bits() && overlay.Contains(p.Addr()) {
			return fmt.Errorf("advertised subnet %s is inside the overlay", p)
		}
		switch entry.GatewayMode {
		case GatewayOff, GatewayRoute, GatewaySNAT:
		default:
			return fmt.Errorf("invalid automatic gateway mode %q", entry.GatewayMode)
		}
		if seen[p] {
			return fmt.Errorf("advertised subnet %s is declared more than once in the network", p)
		}
		seen[p] = true
		if len(seen) > MaxNetworkSubnets {
			return fmt.Errorf("too many advertised subnets in network")
		}
	}
	return nil
}
