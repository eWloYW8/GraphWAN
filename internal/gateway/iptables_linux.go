package gateway

import (
	"context"
	"crypto/sha256"
	"fmt"
	"strings"

	"github.com/eWloYW8/GraphWAN/internal/model"
)

func isIPTablesNotFound(output string) bool {
	lower := strings.ToLower(output)
	return strings.Contains(lower, "no chain/target/match") || strings.Contains(lower, "does a matching rule exist") || strings.Contains(lower, "bad rule")
}

func isIPTablesUnsupported(output string) bool {
	lower := strings.ToLower(output)
	return strings.Contains(lower, "can't initialize") ||
		strings.Contains(lower, "table does not exist") ||
		strings.Contains(lower, "protocol not supported") ||
		strings.Contains(lower, "address family not supported") ||
		strings.Contains(lower, "operation not supported") ||
		strings.Contains(lower, "is incompatible") ||
		(strings.Contains(lower, "extension") && strings.Contains(lower, "not found"))
}

func iptablesRules(chain string, selected []Entry) string {
	var b strings.Builder
	fmt.Fprintf(&b, "*filter\n:%s - [0:0]\n-F %s\n", chain, chain)
	for _, e := range selected {
		switch e.Mode {
		case model.GatewayOff:
			fmt.Fprintf(&b, "-A %s -i %s -d %s -j RETURN\n", chain, e.Interface, e.Subnet)
			fmt.Fprintf(&b, "-A %s -o %s -s %s -j RETURN\n", chain, e.Interface, e.Subnet)
		case model.GatewaySNAT:
			fmt.Fprintf(&b, "-A %s -i %s -d %s -j ACCEPT\n", chain, e.Interface, e.Subnet)
			fmt.Fprintf(&b, "-A %s -o %s -s %s -m conntrack --ctstate ESTABLISHED,RELATED -j ACCEPT\n", chain, e.Interface, e.Subnet)
			fmt.Fprintf(&b, "-A %s -o %s -s %s -j RETURN\n", chain, e.Interface, e.Subnet)
		default:
			fmt.Fprintf(&b, "-A %s -i %s -d %s -j ACCEPT\n", chain, e.Interface, e.Subnet)
			fmt.Fprintf(&b, "-A %s -o %s -s %s -j ACCEPT\n", chain, e.Interface, e.Subnet)
		}
	}
	b.WriteString("COMMIT\n")
	return b.String()
}

// nft base-chain ACCEPT cannot override a later iptables FORWARD policy DROP.
// Install a scoped jump in that chain when the compatibility tools are present.
// Unrelated nft/firewalld base chains and explicit security policies remain intact.
func compatibilityForwarding(ctx context.Context, id model.ID, entries []Entry, configured bool) error {
	digest := sha256.Sum256([]byte(id))
	chain := fmt.Sprintf("GW%x", digest[:12])
	for _, ipv4 := range []bool{true, false} {
		name := "ip6tables"
		if ipv4 {
			name = "iptables"
		}
		if _, err := tool(name); err != nil {
			continue
		}
		var selected []Entry
		for _, e := range entries {
			if e.Overlay.Addr().Is4() == ipv4 {
				selected = append(selected, e)
			}
		}
		if !automatic(selected) {
			// A missing chain is normal on a host that has never enabled this mode.
			if out, err := command(ctx, name, "", "-w", "5", "-S", chain); err != nil {
				if ctx.Err() == nil && (isIPTablesNotFound(out) || isIPTablesUnsupported(out) || (!configured && isUnavailable(out))) {
					continue
				}
				return err
			}
			for i := 0; i < 8; i++ {
				if out, err := command(ctx, name, "", "-w", "5", "-C", "FORWARD", "-j", chain); err != nil {
					if ctx.Err() == nil && isIPTablesNotFound(out) {
						break
					}
					return err
				}
				if _, err := command(ctx, name, "", "-w", "5", "-D", "FORWARD", "-j", chain); err != nil {
					return err
				}
			}
			if _, err := command(ctx, name, "", "-w", "5", "-F", chain); err != nil {
				return err
			}
			if _, err := command(ctx, name, "", "-w", "5", "-X", chain); err != nil {
				return err
			}
			continue
		}
		if out, err := command(ctx, name, "", "-w", "5", "-S", chain); err != nil {
			if ctx.Err() == nil && isIPTablesUnsupported(out) {
				continue
			}
			if ctx.Err() != nil || !isIPTablesNotFound(out) {
				return err
			}
			if out, err := command(ctx, name, "", "-w", "5", "-N", chain); err != nil {
				if ctx.Err() == nil && isIPTablesUnsupported(out) {
					continue
				}
				return err
			}
		}
		if out, err := command(ctx, name+"-restore", iptablesRules(chain, selected), "--wait", "5", "--noflush"); err != nil {
			if ctx.Err() == nil && isIPTablesUnsupported(out) {
				continue
			}
			return err
		}
		if out, err := command(ctx, name, "", "-w", "5", "-C", "FORWARD", "-j", chain); err != nil {
			if ctx.Err() == nil && isIPTablesUnsupported(out) {
				continue
			}
			if ctx.Err() != nil || !isIPTablesNotFound(out) {
				return err
			}
			if _, err := command(ctx, name, "", "-w", "5", "-I", "FORWARD", "1", "-j", chain); err != nil {
				return err
			}
		}
	}
	return nil
}
