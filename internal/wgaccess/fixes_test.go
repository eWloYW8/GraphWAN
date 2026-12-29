//go:build linux || darwin || windows || freebsd || openbsd

package wgaccess

import (
	"context"
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"net"
	"net/netip"
	"sync"
	"testing"
	"time"

	"github.com/eWloYW8/GraphWAN/internal/model"
	"github.com/eWloYW8/GraphWAN/internal/testutil"
)

func TestEndpointClearSrcSendRace(t *testing.T) {
	_, identity, _ := ed25519.GenerateKey(rand.Reader)
	hub := New(context.Background(), identity, 24752, func(context.Context, []byte, netip.AddrPort, []byte) error {
		return nil
	}, func(model.ID, []byte) {})
	b := &bind{hub: hub, owner: &network{id: testutil.ID(1)}}
	ep := &endpoint{remote: netip.MustParseAddrPort("127.0.0.1:51820"), control: []byte{1, 2, 3, 4}}
	bufs := [][]byte{make([]byte, 32)}

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for range 500 {
			ep.ClearSrc()
		}
	}()
	go func() {
		defer wg.Done()
		for range 500 {
			_ = b.Send(bufs, ep)
		}
	}()
	wg.Wait()
}

func TestMemoryTUNQueueFullVsClosedAndProbePreservation(t *testing.T) {
	tun := newTUN(1420, testutil.ID(1), func(model.ID, []byte) {})
	for range 256 {
		if err := tun.send([]byte{0x45}); err != nil {
			t.Fatalf("unexpected error before queue full: %v", err)
		}
	}
	if err := tun.send([]byte{0x45}); !errors.Is(err, errQueueFull) {
		t.Fatalf("expected errQueueFull on overflow, got %v", err)
	}
	if err := tun.Close(); err != nil {
		t.Fatal(err)
	}
	if err := tun.send([]byte{0x45}); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("expected net.ErrClosed after Close, got %v", err)
	}

	// Verify deferProbe keeps existing fresh RTT telemetry intact.
	id := testutil.ID(2)
	p := newPinger(netip.MustParseAddr("10.42.0.1"), []model.Peer{{Node: model.Node{ID: id, Address: netip.MustParseAddr("10.42.0.2")}}})
	now := time.Now().Add(-10 * time.Millisecond)
	req, _, _, _ := p.sample(id, true, now)
	if !p.consume(probeReply(req)) {
		t.Fatal("reply not consumed")
	}
	later := now.Add(probeInterval)
	req2, rtt, _, valid := p.sample(id, true, later)
	if req2 == nil || !valid || rtt <= 0 {
		t.Fatalf("expected scheduled probe with valid prior RTT, got valid=%v rtt=%v", valid, rtt)
	}
	p.deferProbe(id, later)
	_, rtt2, _, valid2 := p.sample(id, true, later.Add(time.Second))
	if !valid2 || rtt2 != rtt {
		t.Fatalf("deferProbe wiped valid RTT telemetry: valid=%v rtt=%v", valid2, rtt2)
	}
}

func TestHubRejectsDuplicateKeyAndApplyAfterClose(t *testing.T) {
	_, identity, _ := ed25519.GenerateKey(rand.Reader)
	hub := New(context.Background(), identity, 24752, func(context.Context, []byte, netip.AddrPort, []byte) error {
		return nil
	}, func(model.ID, []byte) {})
	priv, _ := ecdh.X25519().GenerateKey(rand.Reader)
	pubB64 := base64.StdEncoding.EncodeToString(priv.PublicKey().Bytes())
	snap := model.Snapshot{
		Networks: []model.NetworkConfig{{
			ID:   testutil.ID(100),
			MTU:  1420,
			Self: model.Node{Address: netip.MustParseAddr("10.42.0.1")},
			Peers: []model.Peer{
				{Node: model.Node{ID: testutil.ID(101), Address: netip.MustParseAddr("10.42.0.2"), WireGuard: &model.WireGuardNode{PublicKey: pubB64}}, PublicKey: priv.PublicKey().Bytes(), Edge: model.Edge{ID: testutil.ID(110)}},
				{Node: model.Node{ID: testutil.ID(102), Address: netip.MustParseAddr("10.42.0.3"), WireGuard: &model.WireGuardNode{PublicKey: pubB64}}, PublicKey: priv.PublicKey().Bytes(), Edge: model.Edge{ID: testutil.ID(111)}},
			},
		}},
	}
	if err := hub.Apply(snap); err == nil {
		t.Fatal("Hub.Apply admitted duplicate WireGuard public key")
	}
	hub.Close()
	snap.Networks[0].Peers = snap.Networks[0].Peers[:1]
	if err := hub.Apply(snap); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("expected net.ErrClosed from Hub.Apply after Close, got %v", err)
	}
}
