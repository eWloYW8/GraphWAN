//go:build linux

package gateway

import (
	"net/netip"
	"strings"
	"testing"

	"github.com/eWloYW8/GraphWAN/internal/model"
)

func TestLinuxRulesStatefulSNATAndRoute(t *testing.T) {
	overlay := netip.MustParsePrefix("10.42.0.0/24")
	entries := []Entry{
		{Interface: "gw0", Overlay: overlay, Subnet: netip.MustParsePrefix("192.168.1.0/24"), Mode: model.GatewayOff},
		{Interface: "gw0", Overlay: overlay, Subnet: netip.MustParsePrefix("10.50.0.0/16"), Mode: model.GatewayRoute},
		{Interface: "gw0", Overlay: overlay, Subnet: netip.MustParsePrefix("0.0.0.0/0"), Mode: model.GatewaySNAT},
	}
	nft := linuxRules("graphwan_test", entries)
	if !strings.Contains(nft, `oifname "gw0" ip saddr 0.0.0.0/0 ct state established,related accept`) {
		t.Fatalf("SNAT nft return rule missing conntrack check:\n%s", nft)
	}
	if !strings.Contains(nft, `oifname "gw0" ip saddr 10.50.0.0/16 accept`) {
		t.Fatalf("Route nft return rule missing:\n%s", nft)
	}
	if !strings.Contains(nft, `oifname "gw0" ip saddr 192.168.1.0/24 return`) {
		t.Fatalf("GatewayOff nft return rule missing:\n%s", nft)
	}

	ipt := iptablesRules("GWtest", entries)
	if !strings.Contains(ipt, "-A GWtest -o gw0 -s 0.0.0.0/0 -m conntrack --ctstate ESTABLISHED,RELATED -j ACCEPT") {
		t.Fatalf("SNAT iptables return rule missing conntrack check:\n%s", ipt)
	}
	if !strings.Contains(ipt, "-A GWtest -o gw0 -s 10.50.0.0/16 -j ACCEPT") {
		t.Fatalf("Route iptables return rule missing:\n%s", ipt)
	}
	if !strings.Contains(ipt, "-A GWtest -o gw0 -s 192.168.1.0/24 -j RETURN") {
		t.Fatalf("GatewayOff iptables return rule missing:\n%s", ipt)
	}
	// Nested GatewaySNAT inside broader GatewayRoute must terminate with return/RETURN
	// before the Route accept rule so unsolicited NEW packets cannot fall through.
	nested := []Entry{
		{Interface: "gw0", Overlay: overlay, Subnet: netip.MustParsePrefix("10.1.0.0/16"), Mode: model.GatewaySNAT},
		{Interface: "gw0", Overlay: overlay, Subnet: netip.MustParsePrefix("10.0.0.0/8"), Mode: model.GatewayRoute},
	}
	nestedNFT := linuxRules("graphwan_nested", nested)
	snatEst := strings.Index(nestedNFT, `oifname "gw0" ip saddr 10.1.0.0/16 ct state established,related accept`)
	snatRet := strings.Index(nestedNFT, `oifname "gw0" ip saddr 10.1.0.0/16 return`)
	routeAcc := strings.Index(nestedNFT, `oifname "gw0" ip saddr 10.0.0.0/8 accept`)
	if snatEst < 0 || snatRet < 0 || routeAcc < 0 || !(snatEst < snatRet && snatRet < routeAcc) {
		t.Fatalf("nested SNAT nft rules missing terminating return before Route accept:\n%s", nestedNFT)
	}
	nestedIPT := iptablesRules("GWnested", nested)
	iptEst := strings.Index(nestedIPT, "-A GWnested -o gw0 -s 10.1.0.0/16 -m conntrack --ctstate ESTABLISHED,RELATED -j ACCEPT")
	iptRet := strings.Index(nestedIPT, "-A GWnested -o gw0 -s 10.1.0.0/16 -j RETURN")
	iptRoute := strings.Index(nestedIPT, "-A GWnested -o gw0 -s 10.0.0.0/8 -j ACCEPT")
	if iptEst < 0 || iptRet < 0 || iptRoute < 0 || !(iptEst < iptRet && iptRet < iptRoute) {
		t.Fatalf("nested SNAT iptables rules missing terminating RETURN before Route ACCEPT:\n%s", nestedIPT)
	}
}

func TestLinuxErrorClassifiers(t *testing.T) {
	if !isNFTTableNotFound("Error: No such file or directory") {
		t.Fatal("failed to recognize missing nft table")
	}
	if isNFTTableNotFound("Error: Operation not permitted") {
		t.Fatal("misclassified permission error as missing nft table")
	}
	if !isIPTablesNotFound("iptables: No chain/target/match by that name.") {
		t.Fatal("failed to recognize missing iptables chain")
	}
	if isIPTablesNotFound("Another app is currently holding the xtables lock.") {
		t.Fatal("misclassified xtables lock timeout as missing chain")
	}
	for _, msg := range []string{
		"ip6tables v1.8.9 (legacy): can't initialize ip6tables table `filter': Table does not exist",
		"ip6tables v1.8.9 (nf_tables): table `filter' is incompatible, use 'nft' tool.",
		"ip6tables: Address family not supported by protocol",
		"iptables: Operation not supported",
	} {
		if !isIPTablesUnsupported(msg) {
			t.Fatalf("failed to recognize unsupported iptables message: %q", msg)
		}
	}
	if !isUnavailable("ip6tables: Address family not supported by protocol") {
		t.Fatal("failed to recognize EAFNOSUPPORT in isUnavailable")
	}
	if isIPTablesUnsupported("Another app is currently holding the xtables lock.") {
		t.Fatal("misclassified xtables lock timeout as unsupported")
	}
}
