package model_test

import (
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"net/netip"
	"testing"
	"time"

	"github.com/eWloYW8/GraphWAN/internal/model"
	"github.com/eWloYW8/GraphWAN/internal/testutil"
)

func TestValidateTopology(t *testing.T) {
	if err := testutil.Topology().Validate(); err != nil {
		t.Fatal(err)
	}
	tests := map[string]func(*model.State){
		"extension without hole punch": func(s *model.State) {
			s.Networks[0].Edges[0].Methods.HolePunch = false
			s.Networks[0].Edges[0].Methods.HolePunchExtension = true
		},
		"invalid gateway mode": func(s *model.State) {
			s.Networks[0].Nodes[0].AdvertisedSubnets = []model.AdvertisedSubnet{{Prefix: netip.MustParsePrefix("192.168.0.0/24"), GatewayMode: "invalid"}}
		},
		"duplicate advertised subnet": func(s *model.State) {
			for i := 0; i < 2; i++ {
				s.Networks[0].Nodes[i].AdvertisedSubnets = []model.AdvertisedSubnet{{Prefix: netip.MustParsePrefix("192.168.0.0/24"), GatewayMode: model.GatewayOff}}
			}
		},
		"advertised overlay subnet": func(s *model.State) {
			s.Networks[0].Nodes[0].AdvertisedSubnets = []model.AdvertisedSubnet{{Prefix: netip.MustParsePrefix("10.42.0.0/25"), GatewayMode: model.GatewayOff}}
		},
		"duplicate ID":        func(s *model.State) { s.Networks[0].ID = s.Agents[0].ID },
		"zero ID":             func(s *model.State) { s.Networks[0].ID = "00000000000000000000000000000000" },
		"duplicate identity":  func(s *model.State) { s.Agents[1].PublicKey = s.Agents[0].PublicKey },
		"bad key":             func(s *model.State) { s.Agents[0].PublicKey = nil },
		"missing agent":       func(s *model.State) { s.Networks[0].Nodes[0].AgentID = testutil.ID(999) },
		"repeated membership": func(s *model.State) { s.Networks[0].Nodes[1].AgentID = s.Networks[0].Nodes[0].AgentID },
		"duplicate IP":        func(s *model.State) { s.Networks[0].Nodes[1].Address = s.Networks[0].Nodes[0].Address },
		"out of subnet":       func(s *model.State) { s.Networks[0].Nodes[0].Address = netip.MustParseAddr("10.43.0.1") },
		"broadcast":           func(s *model.State) { s.Networks[0].Nodes[0].Address = netip.MustParseAddr("10.42.0.255") },
		"network address":     func(s *model.State) { s.Networks[0].Nodes[0].Address = netip.MustParseAddr("10.42.0.0") },
		"noncanonical prefix": func(s *model.State) { s.Networks[0].CIDR = netip.MustParsePrefix("10.42.0.1/24") },
		"duplicate edge": func(s *model.State) {
			e := s.Networks[0].Edges[0]
			e.ID = testutil.ID(99)
			e.A, e.B = e.B, e.A
			s.Networks[0].Edges = append(s.Networks[0].Edges, e)
		},
		"self edge":      func(s *model.State) { s.Networks[0].Edges[0].B = s.Networks[0].Edges[0].A },
		"dangling edge":  func(s *model.State) { s.Networks[0].Edges[0].B = testutil.ID(999) },
		"zero weight":    func(s *model.State) { s.Networks[0].Edges[0].Weight = 0 },
		"unknown cipher": func(s *model.State) { s.Networks[0].Cipher = "none" },
		"invalid MTU":    func(s *model.State) { s.Networks[0].MTU = 65535 },
		"automatic websocket": func(s *model.State) {
			s.Agents[0].Endpoints[0].Source = model.Interface
			s.Agents[0].Endpoints[0].Transport = model.WSS
		},
		"missing expiry": func(s *model.State) { s.Agents[0].Endpoints[0].Source = model.Observed },
		"overlapping networks": func(s *model.State) {
			n := s.Networks[0]
			n.ID = testutil.ID(99)
			n.Edges = nil
			n.Nodes = []model.Node{n.Nodes[0]}
			n.Nodes[0].ID = testutil.ID(98)
			s.Networks = append(s.Networks, n)
		},
	}
	for name, change := range tests {
		t.Run(name, func(t *testing.T) {
			s := testutil.Topology()
			change(&s)
			if err := s.Validate(); err == nil {
				t.Fatal("accepted invalid state")
			}
		})
	}
}

func TestValidateSubnetsEndpointsAndSnapshot(t *testing.T) {
	// Split-default /1 AutoRoutes remain allowed when disjoint from overlay.
	s := testutil.Topology()
	s.Networks[0].Nodes[0].AutoRoutes = []netip.Prefix{netip.MustParsePrefix("128.0.0.0/1")}
	if err := s.Validate(); err != nil {
		t.Fatalf("rejected split-default AutoRoute: %v", err)
	}
	// Multi-network exit nodes advertising /0 in Network 1 may still use AutoRoutes in Network 2.
	multiNet := testutil.Topology()
	multiNet.Networks[0].Nodes[0].AdvertisedSubnets = []model.AdvertisedSubnet{{Prefix: netip.MustParsePrefix("0.0.0.0/0"), GatewayMode: model.GatewaySNAT}}
	multiNet.Networks = append(multiNet.Networks, model.Network{
		ID: testutil.ID(99), Name: "second", CIDR: netip.MustParsePrefix("10.43.0.0/24"),
		MTU: model.DefaultMTU, Cipher: model.ChaCha20Poly1305,
		Nodes: []model.Node{{
			ID: testutil.ID(98), AgentID: multiNet.Networks[0].Nodes[0].AgentID, Name: "a-second",
			Address:    netip.MustParseAddr("10.43.0.1"),
			AutoRoutes: []netip.Prefix{netip.MustParsePrefix("192.168.50.0/24")},
		}},
		Edges: []model.Edge{},
	})
	if err := multiNet.Validate(); err != nil {
		t.Fatalf("rejected multi-network exit node with AutoRoutes in another network: %v", err)
	}
	for name, change := range map[string]func(*model.State){
		"loopback CIDR": func(s *model.State) {
			s.Networks[0].CIDR = netip.MustParsePrefix("127.0.0.0/24")
			s.Networks[0].Nodes[0].Address = netip.MustParseAddr("127.0.0.1")
			s.Networks[0].Nodes[1].Address = netip.MustParseAddr("127.0.0.2")
		},
		"split-default CIDR": func(s *model.State) {
			s.Networks[0].CIDR = netip.MustParsePrefix("0.0.0.0/1")
		},
		"link-local CIDR": func(s *model.State) {
			s.Networks[0].CIDR = netip.MustParsePrefix("169.254.0.0/16")
			s.Networks[0].Nodes[0].Address = netip.MustParseAddr("169.254.0.1")
			s.Networks[0].Nodes[1].Address = netip.MustParseAddr("169.254.0.2")
		},
		"auto route overlapping loopback": func(s *model.State) {
			s.Networks[0].Nodes[0].AutoRoutes = []netip.Prefix{netip.MustParsePrefix("126.0.0.0/7")}
		},
		"auto route overlapping link-local": func(s *model.State) {
			s.Networks[0].Nodes[0].AutoRoutes = []netip.Prefix{netip.MustParsePrefix("169.0.0.0/8")}
		},
		"auto route unspecified /32": func(s *model.State) {
			s.Networks[0].Nodes[0].AutoRoutes = []netip.Prefix{netip.MustParsePrefix("0.0.0.0/32")}
		},
		"auto route broadcast /32": func(s *model.State) {
			s.Networks[0].Nodes[0].AutoRoutes = []netip.Prefix{netip.MustParsePrefix("255.255.255.255/32")}
		},
		"same-network self-advertised auto route": func(s *model.State) {
			s.Networks[0].Nodes[0].AdvertisedSubnets = []model.AdvertisedSubnet{{Prefix: netip.MustParsePrefix("192.168.50.0/24"), GatewayMode: model.GatewayRoute}}
			s.Networks[0].Nodes[0].AutoRoutes = []netip.Prefix{netip.MustParsePrefix("192.168.50.0/24")}
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := testutil.Topology()
			change(&s)
			if err := s.Validate(); err == nil {
				t.Fatalf("accepted invalid state: %s", name)
			}
		})
	}

	// Endpoint zone rules: link-local Interface/Manual allowed; Observed/non-link-local/ServerEndpoint rejected.
	if err := (model.Endpoint{ID: testutil.ID(1), Transport: model.UDP, Source: model.Interface, URL: "udp://[fe80::1%25eth0]:24752"}).Validate(); err != nil {
		t.Fatalf("rejected link-local interface zone: %v", err)
	}
	if err := (model.Endpoint{ID: testutil.ID(1), Transport: model.UDP, Source: model.Observed, URL: "udp://[fe80::1%25eth0]:24752", ExpiresAt: time.Now().Add(time.Minute)}).Validate(); err == nil {
		t.Fatal("accepted zone on observed endpoint")
	}
	if err := (model.Endpoint{ID: testutil.ID(1), Transport: model.UDP, Source: model.Manual, URL: "udp://[2001:db8::1%25eth0]:24752"}).Validate(); err == nil {
		t.Fatal("accepted zone on non-link-local endpoint")
	}
	if err := (model.Endpoint{ID: testutil.ID(1), Transport: model.UDP, Source: model.Manual, URL: "udp://255.255.255.255:24752"}).Validate(); err == nil {
		t.Fatal("accepted broadcast endpoint")
	}
	if err := (model.ServerEndpoint{ID: testutil.ID(1), Transport: "tcp", Source: model.Interface, URL: "tcp://[fe80::1%25eth0]:8443"}).Validate(); err == nil {
		t.Fatal("accepted zone on server endpoint")
	}
	if err := (model.ServerEndpoint{ID: testutil.ID(1), Transport: "tcp", Source: model.Manual, URL: "tcp://255.255.255.255:8443"}).Validate(); err == nil {
		t.Fatal("accepted broadcast server endpoint")
	}

	// Snapshot.Validate WireGuard peer parity and cross-network self-advertised AutoRoutes.
	wgPriv, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	wgPubRaw := wgPriv.PublicKey().Bytes()
	wgPub := base64.StdEncoding.EncodeToString(wgPubRaw)
	baseSnap := func() model.Snapshot {
		self := model.Node{ID: testutil.ID(10), AgentID: testutil.ID(1), Name: "gw", Address: netip.MustParseAddr("10.42.0.1")}
		p1 := model.Node{ID: testutil.ID(11), Name: "wg1", Address: netip.MustParseAddr("10.42.0.2"), WireGuard: &model.WireGuardNode{PublicKey: wgPub}}
		return model.Snapshot{
			Schema: model.SchemaVersion, Revision: 1, AgentID: testutil.ID(1), ListenPort: model.DefaultPort,
			Networks: []model.NetworkConfig{{
				ID: testutil.ID(20), Name: "net", CIDR: netip.MustParsePrefix("10.42.0.0/24"), MTU: model.DefaultMTU, Cipher: model.ChaCha20Poly1305,
				Self: self,
				Directory: []model.Destination{
					{NodeID: self.ID, Address: self.Address},
					{NodeID: p1.ID, Address: p1.Address},
				},
				Peers: []model.Peer{{
					Node: p1, PublicKey: wgPubRaw,
					Edge: model.Edge{ID: testutil.ID(30), A: self.ID, B: p1.ID, Weight: 1, Enabled: true, Transports: []model.Transport{model.WireGuard}, Methods: model.ConnectionMethods{IPv4Direct: true}},
				}},
			}},
		}
	}
	if err := baseSnap().Validate(testutil.ID(1)); err != nil {
		t.Fatalf("valid WireGuard snapshot rejected: %v", err)
	}
	t.Run("snapshot duplicate WireGuard key", func(t *testing.T) {
		snap := baseSnap()
		p2 := model.Node{ID: testutil.ID(12), Name: "wg2", Address: netip.MustParseAddr("10.42.0.3"), WireGuard: &model.WireGuardNode{PublicKey: wgPub}}
		snap.Networks[0].Directory = append(snap.Networks[0].Directory, model.Destination{NodeID: p2.ID, Address: p2.Address})
		snap.Networks[0].Peers = append(snap.Networks[0].Peers, model.Peer{
			Node: p2, PublicKey: wgPubRaw,
			Edge: model.Edge{ID: testutil.ID(31), A: snap.Networks[0].Self.ID, B: p2.ID, Weight: 1, Enabled: true, Transports: []model.Transport{model.WireGuard}, Methods: model.ConnectionMethods{IPv4Direct: true}},
		})
		if err := snap.Validate(testutil.ID(1)); err == nil {
			t.Fatal("accepted duplicate WireGuard public key in snapshot")
		}
	})
	t.Run("snapshot blank WireGuard peer name", func(t *testing.T) {
		snap := baseSnap()
		snap.Networks[0].Peers[0].Node.Name = ""
		if err := snap.Validate(testutil.ID(1)); err == nil {
			t.Fatal("accepted blank WireGuard peer name in snapshot")
		}
	})
	t.Run("snapshot WireGuard peer with AutoRoutes", func(t *testing.T) {
		snap := baseSnap()
		snap.Networks[0].Peers[0].Node.AutoRoutes = []netip.Prefix{netip.MustParsePrefix("192.168.1.0/24")}
		if err := snap.Validate(testutil.ID(1)); err == nil {
			t.Fatal("accepted WireGuard peer AutoRoutes in snapshot")
		}
	})
	t.Run("snapshot multi-network exit node with AutoRoute in second network", func(t *testing.T) {
		snap := baseSnap()
		adv := []model.AdvertisedSubnet{{Prefix: netip.MustParsePrefix("0.0.0.0/0"), GatewayMode: model.GatewaySNAT}}
		snap.Networks[0].Self.AdvertisedSubnets = adv
		snap.Networks[0].Directory[0].AdvertisedSubnets = adv
		self2 := model.Node{ID: testutil.ID(40), AgentID: testutil.ID(1), Name: "gw2", Address: netip.MustParseAddr("10.43.0.1"), AutoRoutes: []netip.Prefix{netip.MustParsePrefix("192.168.50.0/24")}}
		snap.Networks = append(snap.Networks, model.NetworkConfig{
			ID: testutil.ID(41), Name: "net2", CIDR: netip.MustParsePrefix("10.43.0.0/24"), MTU: model.DefaultMTU, Cipher: model.ChaCha20Poly1305,
			Self: self2, Directory: []model.Destination{{NodeID: self2.ID, Address: self2.Address}},
		})
		if err := snap.Validate(testutil.ID(1)); err != nil {
			t.Fatalf("rejected valid multi-network exit node snapshot: %v", err)
		}
	})
}
