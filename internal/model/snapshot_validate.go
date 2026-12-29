package model

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"fmt"
	"net/netip"
	"slices"
)

// Validate checks a compiled snapshot before an Agent persists or applies it.
// It validates forwarding references without needing the controller's full graph.
func (s Snapshot) Validate(agentID ID) error {
	if s.Servers != nil {
		if err := s.Servers.Validate(); err != nil {
			return err
		}
		if s.Servers.Revision != s.Revision {
			return fmt.Errorf("server directory revision mismatch")
		}
	}
	if s.Schema != SchemaVersion {
		return fmt.Errorf("unsupported snapshot schema %d", s.Schema)
	}
	if s.AgentID != agentID {
		return fmt.Errorf("snapshot is for a different agent")
	}
	if err := s.AgentID.Validate(); err != nil {
		return err
	}
	if s.ListenPort == 0 {
		return fmt.Errorf("listen port is zero")
	}
	if err := ValidateSTUNServers(s.STUNServers); err != nil {
		return err
	}
	if err := validateEndpoints(s.Endpoints); err != nil {
		return err
	}
	ids := map[ID]bool{}
	addID := func(id ID) error {
		if err := id.Validate(); err != nil {
			return err
		}
		if ids[id] {
			return fmt.Errorf("duplicate topology ID %s", id)
		}
		ids[id] = true
		return nil
	}
	prefixes := []netip.Prefix{}
	autoRoutes := map[netip.Prefix]bool{}
	identities := map[ID][]byte{}
	wgKeys := map[string]bool{}
	for _, n := range s.Networks {
		if err := addID(n.ID); err != nil {
			return err
		}
		if err := validateName(n.Name); err != nil {
			return err
		}
		if !n.CIDR.IsValid() || n.CIDR != n.CIDR.Masked() || n.CIDR.Addr().Is4In6() || n.CIDR.Bits() == 0 || overlapsReserved(n.CIDR) {
			return fmt.Errorf("invalid network prefix")
		}
		for _, p := range prefixes {
			if p.Overlaps(n.CIDR) {
				return fmt.Errorf("overlapping network prefixes")
			}
		}
		prefixes = append(prefixes, n.CIDR)
		if n.MTU < DefaultMTU || n.MTU > MaxMTU || !n.Cipher.Valid() {
			return fmt.Errorf("invalid MTU or cipher")
		}
		if n.Self.AgentID != agentID || n.Self.WireGuard != nil {
			return fmt.Errorf("network self membership belongs to another agent")
		}
		if err := validateName(n.Self.Name); err != nil {
			return err
		}
		if len(n.Directory) > MaxNodes || len(n.Peers) > MaxNodes || len(n.Routes) > MaxNodes {
			return fmt.Errorf("compiled topology exceeds limits")
		}
		directory := map[ID]netip.Addr{}
		addresses := map[netip.Addr]bool{}
		advertised := map[netip.Prefix]bool{}
		subnetDirectory := map[ID][]AdvertisedSubnet{}
		for _, d := range n.Directory {
			if err := validateAdvertised(n.CIDR, d.AdvertisedSubnets, advertised); err != nil {
				return err
			}
			subnetDirectory[d.NodeID] = d.AdvertisedSubnets
			if err := addID(d.NodeID); err != nil {
				return err
			}
			if err := validateVirtualAddress(n.CIDR, d.Address); err != nil {
				return err
			}
			if addresses[d.Address] {
				return fmt.Errorf("duplicate virtual address")
			}
			addresses[d.Address] = true
			directory[d.NodeID] = d.Address
		}
		if addr, ok := directory[n.Self.ID]; !ok || addr != n.Self.Address {
			return fmt.Errorf("self is absent from address directory")
		}
		if !slices.Equal(n.Self.AdvertisedSubnets, subnetDirectory[n.Self.ID]) {
			return fmt.Errorf("self advertised subnets disagree with directory")
		}
		if err := validateAutoRoutes(n.CIDR, n.Self); err != nil {
			return err
		}
		for _, p := range n.Self.AutoRoutes {
			if autoRoutes[p] {
				return fmt.Errorf("automatic subnet route %s is selected in multiple networks", p)
			}
			autoRoutes[p] = true
			for _, other := range s.Networks {
				if p.Overlaps(other.CIDR) {
					return fmt.Errorf("automatic subnet route %s overlaps a local overlay", p)
				}
			}
		}
		peers := map[ID]Peer{}
		members := map[ID]bool{agentID: true}
		for _, p := range n.Peers {
			if !slices.Equal(p.Node.AdvertisedSubnets, subnetDirectory[p.Node.ID]) {
				return fmt.Errorf("peer advertised subnets disagree with directory")
			}
			if p.Node.ID == n.Self.ID || peers[p.Node.ID].Node.ID != "" {
				return fmt.Errorf("duplicate or self peer")
			}
			if addr, ok := directory[p.Node.ID]; !ok || addr != p.Node.Address {
				return fmt.Errorf("peer is absent from address directory")
			}
			if p.Node.WireGuard != nil {
				if err := validateName(p.Node.Name); err != nil {
					return err
				}
				if err := p.Node.WireGuard.Validate(); err != nil {
					return err
				}
				if wgKeys[p.Node.WireGuard.PublicKey] {
					return fmt.Errorf("duplicate WireGuard public key")
				}
				wgKeys[p.Node.WireGuard.PublicKey] = true
				decoded, _ := base64.StdEncoding.DecodeString(p.Node.WireGuard.PublicKey)
				if p.Node.AgentID != "" || len(p.Node.AdvertisedSubnets) != 0 || len(p.Node.AutoRoutes) != 0 || len(subnetDirectory[p.Node.ID]) != 0 || len(p.Endpoints) != 0 || !bytes.Equal(decoded, p.PublicKey) {
					return fmt.Errorf("invalid WireGuard peer")
				}
			} else {
				if err := p.Node.AgentID.Validate(); err != nil {
					return err
				}
				if members[p.Node.AgentID] {
					return fmt.Errorf("duplicate peer agent")
				}
				members[p.Node.AgentID] = true
				if err := validateName(p.Node.Name); err != nil {
					return err
				}
				if len(p.PublicKey) != ed25519.PublicKeySize {
					return fmt.Errorf("invalid peer identity")
				}
				if prior, ok := identities[p.Node.AgentID]; ok && !bytes.Equal(prior, p.PublicKey) {
					return fmt.Errorf("conflicting peer identities")
				}
				identities[p.Node.AgentID] = p.PublicKey
			}
			if err := validateEndpoints(p.Endpoints); err != nil {
				return err
			}
			e := p.Edge
			if err := addID(e.ID); err != nil {
				return err
			}
			if !e.Enabled || e.Weight == 0 || !(e.A == n.Self.ID && e.B == p.Node.ID || e.B == n.Self.ID && e.A == p.Node.ID) {
				return fmt.Errorf("invalid adjacent edge")
			}
			if e.Methods.HolePunchExtension && !e.Methods.HolePunch {
				return fmt.Errorf("NAT hole punching extension requires NAT hole punching")
			}
			if !e.Methods.IPv4Direct && !e.Methods.IPv6Direct && !e.Methods.HolePunch {
				return fmt.Errorf("edge has no connection methods")
			}
			if len(e.PreferredCandidate) > 256 || len(e.Transports) == 0 {
				return fmt.Errorf("invalid edge transport policy")
			}
			if p.Node.WireGuard != nil {
				if len(e.Transports) != 1 || e.Transports[0] != WireGuard || e.PreferredCandidate != "" {
					return fmt.Errorf("invalid WireGuard edge")
				}
			} else {
				for _, t := range e.Transports {
					if t == WireGuard {
						return fmt.Errorf("invalid regular peer transport")
					}
				}
			}
			transports := map[Transport]bool{}
			for _, t := range e.Transports {
				if !t.Valid() || transports[t] {
					return fmt.Errorf("invalid edge transports")
				}
				transports[t] = true
			}
			peers[p.Node.ID] = p
		}
		routes := map[ID]bool{}
		for _, r := range n.Routes {
			if _, ok := directory[r.Destination]; !ok || r.Destination == n.Self.ID || routes[r.Destination] {
				return fmt.Errorf("invalid route destination")
			}
			peer, ok := peers[r.NextHop]
			if !ok || r.Cost < uint64(peer.Edge.Weight) || r.Cost > uint64(MaxNodes)*uint64(^uint32(0)) {
				return fmt.Errorf("invalid next hop or route cost")
			}
			if peer.Node.WireGuard != nil && r.Destination != r.NextHop {
				return fmt.Errorf("WireGuard peer cannot forward transit traffic")
			}
			if r.Destination == r.NextHop && r.Cost != uint64(peer.Edge.Weight) {
				return fmt.Errorf("invalid direct route cost")
			}
			routes[r.Destination] = true
		}
		// Peers remain admitted for reconnection even when live routing has
		// withdrawn every route through a failed edge.
	}
	return nil
}

func validateEndpoints(endpoints []Endpoint) error {
	if len(endpoints) > MaxEndpoints {
		return fmt.Errorf("too many endpoints")
	}
	ids := map[ID]bool{}
	urls := map[string]bool{}
	for _, e := range endpoints {
		if err := e.Validate(); err != nil {
			return err
		}
		if ids[e.ID] || urls[e.URL] {
			return fmt.Errorf("duplicate endpoint")
		}
		ids[e.ID] = true
		urls[e.URL] = true
	}
	return nil
}

func validateVirtualAddress(prefix netip.Prefix, a netip.Addr) error {
	if !a.IsValid() || a.Zone() != "" || a.Is4In6() || a.IsUnspecified() || a.IsMulticast() || !prefix.Contains(a) {
		return fmt.Errorf("virtual address must be unicast within network CIDR")
	}
	if a.Is4() && prefix.Bits() <= 30 {
		b := a.As4()
		base := prefix.Addr().As4()
		ip := uint32(b[0])<<24 | uint32(b[1])<<16 | uint32(b[2])<<8 | uint32(b[3])
		start := uint32(base[0])<<24 | uint32(base[1])<<16 | uint32(base[2])<<8 | uint32(base[3])
		if ip == start || ip == start|uint32((uint64(1)<<uint(32-prefix.Bits()))-1) {
			return fmt.Errorf("virtual address is network or broadcast address")
		}
	}
	return nil
}
