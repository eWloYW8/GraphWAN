package forwarding_test

import (
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"net/netip"
	"testing"

	"github.com/eWloYW8/GraphWAN/internal/forwarding"
	"github.com/eWloYW8/GraphWAN/internal/model"
	"github.com/eWloYW8/GraphWAN/internal/routing"
	"github.com/eWloYW8/GraphWAN/internal/testutil"
)

func ipv6(src, dst string) []byte {
	b := make([]byte, 48)
	b[0], b[6], b[7] = 0x60, 17, 64
	binary.BigEndian.PutUint16(b[4:6], 8)
	s, d := netip.MustParseAddr(src).As16(), netip.MustParseAddr(dst).As16()
	copy(b[8:24], s[:])
	copy(b[24:40], d[:])
	return b
}

func TestRouterDropsSelfHairpinWireGuardReflectionAnd4In6(t *testing.T) {
	state := testutil.Topology()
	n := &state.Networks[0]
	n.Nodes[0].AdvertisedSubnets = []model.AdvertisedSubnet{{Prefix: netip.MustParsePrefix("0.0.0.0/0"), GatewayMode: model.GatewayOff}}
	key, _ := ecdh.X25519().GenerateKey(rand.Reader)
	leaf := model.Node{
		ID:        testutil.ID(80),
		Name:      "WGClient",
		Address:   netip.MustParseAddr("10.42.0.10"),
		WireGuard: &model.WireGuardNode{PublicKey: base64.StdEncoding.EncodeToString(key.PublicKey().Bytes())},
	}
	n.Nodes = append(n.Nodes, leaf)
	n.Edges = append(n.Edges, model.Edge{
		ID:         testutil.ID(81),
		A:          n.Nodes[0].ID,
		B:          leaf.ID,
		Weight:     10,
		Enabled:    true,
		Transports: []model.Transport{model.WireGuard},
		Methods:    model.ConnectionMethods{IPv4Direct: true},
	})
	snap, err := routing.Compile(state, n.Nodes[0].AgentID)
	if err != nil {
		t.Fatal(err)
	}
	delivered := 0
	sent := 0
	router, err := forwarding.New(snap, func(context.Context, model.ID, model.ID, []byte) error {
		sent++
		return nil
	}, func(context.Context, model.ID, []byte) error {
		delivered++
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	// FromTunnel to self overlay address must drop, not hairpin back into TUN.
	if err := router.FromTunnel(ctx, n.ID, ipv4("10.42.0.1", "10.42.0.1")); !errors.Is(err, forwarding.ErrDestination) {
		t.Fatalf("expected ErrDestination on self hairpin, got %v", err)
	}
	// FromTunnel to own advertised subnet must drop, not hairpin back into TUN.
	if err := router.FromTunnel(ctx, n.ID, ipv4("10.42.0.1", "8.8.8.8")); !errors.Is(err, forwarding.ErrDestination) {
		t.Fatalf("expected ErrDestination on own-subnet hairpin, got %v", err)
	}
	// FromWireGuard to self client IP must drop, not reflect.
	if err := router.FromWireGuard(ctx, n.ID, ipv4("10.42.0.10", "10.42.0.10")); !errors.Is(err, forwarding.ErrDestination) {
		t.Fatalf("expected ErrDestination on WireGuard self-reflection, got %v", err)
	}
	if delivered != 0 || sent != 0 {
		t.Fatalf("unexpected delivery/send: delivered=%d sent=%d", delivered, sent)
	}
	// FromWireGuard to gateway host IP still delivers locally.
	if err := router.FromWireGuard(ctx, n.ID, ipv4("10.42.0.10", "10.42.0.1")); err != nil || delivered != 1 {
		t.Fatalf("WireGuard -> gateway delivery failed: delivered=%d err=%v", delivered, err)
	}

	// IPv6 network advertising ::/0 must reject IPv4-mapped IPv6 addresses (::ffff:8.8.8.8).
	state6 := testutil.Topology()
	n6 := &state6.Networks[0]
	n6.CIDR = netip.MustParsePrefix("fd42::/64")
	for i := range n6.Nodes {
		n6.Nodes[i].Address = netip.MustParseAddr("fd42::" + string(rune('1'+i)))
	}
	n6.Nodes[1].AdvertisedSubnets = []model.AdvertisedSubnet{{Prefix: netip.MustParsePrefix("::/0"), GatewayMode: model.GatewayOff}}
	snap6, err := routing.Compile(state6, n6.Nodes[0].AgentID)
	if err != nil {
		t.Fatal(err)
	}
	r6, err := forwarding.New(snap6, func(context.Context, model.ID, model.ID, []byte) error {
		return nil
	}, func(context.Context, model.ID, []byte) error {
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := r6.FromTunnel(ctx, n6.ID, ipv6("fd42::1", "::ffff:8.8.8.8")); !errors.Is(err, forwarding.ErrDestination) {
		t.Fatalf("IPv4-mapped IPv6 packet admitted to ::/0 route: %v", err)
	}
	if err := r6.FromTunnel(ctx, n6.ID, ipv6("fd42::1", "2001:4860:4860::8888")); err != nil {
		t.Fatalf("valid IPv6 packet to ::/0 rejected: %v", err)
	}
}
