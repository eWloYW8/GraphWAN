package gateway

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/eWloYW8/GraphWAN/internal/model"
)

const skipInitialEmptyApply = false

func isNFTTableNotFound(output string) bool {
	return strings.Contains(strings.ToLower(output), "no such file or directory")
}

func applyPlatform(ctx context.Context, id model.ID, entries []Entry, configured bool) error {
	name := "graphwan_" + string(id)
	if !automatic(entries) {
		compatErr := compatibilityForwarding(ctx, id, nil, configured)
		// No dependency on nft for Agents that have never configured a gateway.
		if _, err := tool("nft"); err != nil {
			return compatErr
		}
		if out, err := command(ctx, "nft", "", "list", "table", "inet", name); err != nil {
			if ctx.Err() == nil && (isNFTTableNotFound(out) || (!configured && isUnavailable(out))) {
				return compatErr
			}
			return errors.Join(compatErr, err)
		}
		_, err := command(ctx, "nft", "", "delete", "table", "inet", name)
		return errors.Join(compatErr, err)
	}
	// Validate the complete transaction before changing shared forwarding flags.
	script := linuxRules(name, entries)
	if _, err := command(ctx, "nft", script, "-c", "-f", "-"); err != nil {
		return err
	}
	families := map[bool]bool{}
	for _, e := range entries {
		if e.Mode != model.GatewayOff {
			families[e.Overlay.Addr().Is4()] = true
		}
	}
	for ipv4 := range families {
		path := "/proc/sys/net/ipv6/conf/all/forwarding"
		if ipv4 {
			path = "/proc/sys/net/ipv4/ip_forward"
		}
		// A container may share a host network namespace with read-only
		// sysctls. Respect forwarding already enabled by the host.
		if value, err := os.ReadFile(path); err == nil && strings.TrimSpace(string(value)) == "1" {
			continue
		}
		if err := os.WriteFile(path, []byte("1\n"), 0644); err != nil {
			return fmt.Errorf("enable forwarding (or set it on the host): %w", err)
		}
	}
	if _, err := command(ctx, "nft", script, "-f", "-"); err != nil {
		return err
	}
	return compatibilityForwarding(ctx, id, entries, configured)
}

// Replacing a dedicated table is one atomic nft transaction. iifname in the NAT
// hook scopes masquerading to packets that actually entered through this TUN.
func linuxRules(name string, entries []Entry) string {
	var b strings.Builder
	fmt.Fprintf(&b, "add table inet %s\ndelete table inet %s\nadd table inet %s\n", name, name, name)
	fmt.Fprintf(&b, "add chain inet %s forward { type filter hook forward priority -10; policy accept; }\n", name)
	fmt.Fprintf(&b, "add chain inet %s nat { type nat hook postrouting priority 99; policy accept; }\n", name)
	for _, e := range entries {
		family := "ip6"
		if e.Overlay.Addr().Is4() {
			family = "ip"
		}
		switch e.Mode {
		case model.GatewayOff:
			fmt.Fprintf(&b, "add rule inet %s forward iifname %q %s daddr %s return\n", name, e.Interface, family, e.Subnet)
			fmt.Fprintf(&b, "add rule inet %s forward oifname %q %s saddr %s return\n", name, e.Interface, family, e.Subnet)
		case model.GatewaySNAT:
			fmt.Fprintf(&b, "add rule inet %s forward iifname %q %s daddr %s accept\n", name, e.Interface, family, e.Subnet)
			fmt.Fprintf(&b, "add rule inet %s forward oifname %q %s saddr %s ct state established,related accept\n", name, e.Interface, family, e.Subnet)
			fmt.Fprintf(&b, "add rule inet %s forward oifname %q %s saddr %s return\n", name, e.Interface, family, e.Subnet)
		default:
			fmt.Fprintf(&b, "add rule inet %s forward iifname %q %s daddr %s accept\n", name, e.Interface, family, e.Subnet)
			fmt.Fprintf(&b, "add rule inet %s forward oifname %q %s saddr %s accept\n", name, e.Interface, family, e.Subnet)
		}
		action := "return"
		if e.Mode == model.GatewaySNAT {
			action = "masquerade"
		}
		fmt.Fprintf(&b, "add rule inet %s nat iifname %q oifname != %q %s daddr %s %s daddr != %s %s\n", name, e.Interface, e.Interface, family, e.Subnet, family, e.Overlay, action)
	}
	return b.String()
}
