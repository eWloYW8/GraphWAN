package mesh

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"net"
	"net/netip"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/eWloYW8/GraphWAN/internal/link"
	"github.com/eWloYW8/GraphWAN/internal/model"
	"github.com/eWloYW8/GraphWAN/internal/peer"
	"github.com/eWloYW8/GraphWAN/internal/secure"
)

type introDatagramConn struct {
	local, remote *net.UDPAddr
	in            chan []byte
	peer          *introDatagramConn
	ctx           context.Context
	cancel        context.CancelFunc
	dropSendCount atomic.Int32
}

func (c *introDatagramConn) Unreliable() bool     { return true }
func (c *introDatagramConn) LocalAddr() net.Addr  { return c.local }
func (c *introDatagramConn) RemoteAddr() net.Addr { return c.remote }
func (c *introDatagramConn) Close() error         { c.cancel(); return nil }
func (c *introDatagramConn) Send(ctx context.Context, raw []byte) error {
	if c.dropSendCount.Add(-1) >= 0 {
		return nil
	}
	select {
	case <-c.ctx.Done():
		return net.ErrClosed
	case <-c.peer.ctx.Done():
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case c.peer.in <- bytes.Clone(raw):
		return nil
	}
}
func (c *introDatagramConn) Receive(ctx context.Context) ([]byte, error) {
	select {
	case <-c.ctx.Done():
		return nil, net.ErrClosed
	case <-ctx.Done():
		return nil, ctx.Err()
	case raw := <-c.in:
		return raw, nil
	}
}

func TestUnreliableIntroductionRetransmitsAndToleratesAckLoss(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		pubA, privA, _ := ed25519.GenerateKey(rand.Reader)
		pubB, privB, _ := ed25519.GenerateKey(rand.Reader)
		netID := model.ID("00000000000000000000000000000001")
		edgeID := model.ID("00000000000000000000000000000002")
		nodeA := model.ID("00000000000000000000000000000003")
		nodeB := model.ID("00000000000000000000000000000004")

		cfgA := secure.Config{Network: netID, Edge: edgeID, Local: nodeA, Peer: nodeB, Transport: model.UDP, Cipher: model.ChaCha20Poly1305, Identity: privA, PeerIdentity: pubB, Initiator: true}
		cfgB := secure.Config{Network: netID, Edge: edgeID, Local: nodeB, Peer: nodeA, Transport: model.UDP, Cipher: model.ChaCha20Poly1305, Identity: privB, PeerIdentity: pubA}

		aCtx, aCancel := context.WithCancel(ctx)
		bCtx, bCancel := context.WithCancel(ctx)
		addrA := &net.UDPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 10001}
		addrB := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 1), Port: 24752}
		connA := &introDatagramConn{local: addrA, remote: addrB, in: make(chan []byte, 32), ctx: aCtx, cancel: aCancel}
		connB := &introDatagramConn{local: addrB, remote: addrA, in: make(chan []byte, 32), ctx: bCtx, cancel: bCancel}
		connA.peer, connB.peer = connB, connA

		acceptCh := make(chan *peer.Channel, 1)
		go func() {
			ch, err := peer.Accept(ctx, connB, model.UDP, func(peer.Hello) (secure.Config, error) { return cfgB, nil })
			if err != nil {
				acceptCh <- nil
				return
			}
			acceptCh <- ch
		}()
		dialCh, err := peer.Dial(ctx, connA, cfgA)
		if err != nil {
			t.Fatal(err)
		}
		defer dialCh.Close()
		respCh := <-acceptCh
		if respCh == nil {
			t.Fatal("peer accept failed")
		}
		defer respCh.Close()

		// Drop the first introduction AND drop the responder's introduction ACK
		// so the initiator must retransmit intro and then confirm via Link ping/path.
		connA.dropSendCount.Store(1)
		connB.dropSendCount.Store(1)
		intro := introduction{Candidate: "0123456789abcdef0123456789abcdef", Endpoint: "fedcba9876543210fedcba9876543210", PathExchange: true, Ack: true}

		respDone := make(chan *link.Link, 1)
		go func() {
			got, err := receiveIntroduction(ctx, respCh)
			if err != nil || got != intro {
				respDone <- nil
				return
			}
			_ = respCh.Send(ctx, []byte{0}) // dropped by connB.dropSendCount
			l, err := link.New(ctx, respCh, link.Info{NetworkID: netID, EdgeID: edgeID, PeerID: nodeA, CandidateID: intro.Candidate, Transport: model.UDP}, link.Options{PathExchange: true})
			if err != nil {
				respDone <- nil
				return
			}
			respDone <- l
		}()

		if err := sendIntroduction(ctx, dialCh, intro); err != nil {
			t.Fatalf("sendIntroduction failed after dropped intro/ACK: %v", err)
		}
		respLink := <-respDone
		if respLink == nil {
			t.Fatal("responder failed to receive retransmitted introduction")
		}
		defer respLink.Close()

		// A late duplicate introduction arriving after Link is active must not tear it down.
		if err := dialCh.Send(ctx, []byte{0, '{', '}'}); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		select {
		case <-respLink.Done():
			t.Fatal("late duplicate introduction tore down active Link")
		default:
		}
	})
}

type fakeConn struct {
	net.Conn
	remote net.Addr
}

func (c fakeConn) RemoteAddr() net.Addr { return c.remote }

type fakeTransportConn struct {
	remote net.Addr
	closed atomic.Bool
	block  chan struct{}
}

func (c *fakeTransportConn) Send(context.Context, []byte) error { return nil }
func (c *fakeTransportConn) Receive(ctx context.Context) ([]byte, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-c.block:
		return nil, net.ErrClosed
	}
}
func (c *fakeTransportConn) Close() error {
	if c.closed.CompareAndSwap(false, true) {
		close(c.block)
	}
	return nil
}
func (c *fakeTransportConn) LocalAddr() net.Addr {
	return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 24752}
}
func (c *fakeTransportConn) RemoteAddr() net.Addr { return c.remote }

func TestIngressPerIPLimitTrustedBypassAndH2CGate(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m := &Mesh{
		ctx:         ctx,
		cancel:      cancel,
		sniffSlots:  make(chan struct{}, 64),
		acceptSlots: make(chan struct{}, 64),
		pending:     map[net.Conn]bool{},
		pendingIPs:  map[netip.Addr]int{},
		groups:      map[key]*group{},
	}

	// Single non-loopback remote IP can hold at most maxPendingPerIP unauthenticated slots.
	ipA := &net.TCPAddr{IP: net.IPv4(192, 0, 2, 10), Port: 10000}
	ipB := &net.TCPAddr{IP: net.IPv4(192, 0, 2, 11), Port: 10000}
	loopback := &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 10000}
	held := make([]*fakeTransportConn, maxPendingPerIP)
	for i := range held {
		held[i] = &fakeTransportConn{remote: ipA, block: make(chan struct{})}
		m.accept(held[i], model.TCP, false)
	}
	overflow := &fakeTransportConn{remote: ipA, block: make(chan struct{})}
	m.accept(overflow, model.TCP, false)
	if !overflow.closed.Load() {
		t.Fatalf("expected %dth concurrent accept from same IP to be rejected", maxPendingPerIP+1)
	}
	other := &fakeTransportConn{remote: ipB, block: make(chan struct{})}
	m.accept(other, model.TCP, false)
	if other.closed.Load() {
		t.Fatal("per-IP limit blocked an unrelated source IP")
	}

	// Loopback (e.g. local reverse proxies) is exempt from the per-IP cap.
	loopbackHeld := make([]*fakeTransportConn, maxPendingPerIP+2)
	for i := range loopbackHeld {
		loopbackHeld[i] = &fakeTransportConn{remote: loopback, block: make(chan struct{})}
		m.accept(loopbackHeld[i], model.TCP, false)
		if loopbackHeld[i].closed.Load() {
			t.Fatalf("loopback accept #%d was throttled by per-IP cap", i+1)
		}
	}

	// Trusted PunchMux streams bypass unauthenticated acceptSlots and per-IP caps.
	for range cap(m.acceptSlots) - len(held) - 1 - len(loopbackHeld) {
		m.acceptSlots <- struct{}{}
	}
	trusted := &fakeTransportConn{remote: ipA, block: make(chan struct{})}
	m.accept(trusted, model.TCP, true)
	if trusted.closed.Load() {
		t.Fatal("trusted PunchMux accept was blocked by full acceptSlots/per-IP cap")
	}

	// Without a manual gRPC endpoint, cleartext HTTP/2 prior knowledge ('P') is rejected.
	a, b := net.Pipe()
	defer b.Close()
	m.classify(fakeConn{Conn: a, remote: &net.TCPAddr{IP: net.IPv4(192, 0, 2, 12), Port: 20000}})
	if _, err := b.Write([]byte("PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n")); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 1)
	b.SetReadDeadline(time.Now().Add(time.Second))
	if _, err := b.Read(buf); err == nil {
		t.Fatal("expected cleartext h2c connection to be closed when no manual gRPC endpoint exists")
	}

	cancel()
	for _, c := range held {
		c.Close()
	}
	for _, c := range loopbackHeld {
		c.Close()
	}
	other.Close()
	trusted.Close()
	m.wg.Wait()
	if len(m.pendingIPs) != 0 {
		t.Fatalf("pendingIPs leaked: %v", m.pendingIPs)
	}
}

func TestUnreliableIntroductionDoesNotRetransmitPrematurelyOnHighRTTWAN(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		pubA, privA, _ := ed25519.GenerateKey(rand.Reader)
		pubB, privB, _ := ed25519.GenerateKey(rand.Reader)
		netID := model.ID("00000000000000000000000000000001")
		edgeID := model.ID("00000000000000000000000000000002")
		nodeA := model.ID("00000000000000000000000000000003")
		nodeB := model.ID("00000000000000000000000000000004")

		cfgA := secure.Config{Network: netID, Edge: edgeID, Local: nodeA, Peer: nodeB, Transport: model.UDP, Cipher: model.ChaCha20Poly1305, Identity: privA, PeerIdentity: pubB, Initiator: true}
		cfgB := secure.Config{Network: netID, Edge: edgeID, Local: nodeB, Peer: nodeA, Transport: model.UDP, Cipher: model.ChaCha20Poly1305, Identity: privB, PeerIdentity: pubA}

		aCtx, aCancel := context.WithCancel(ctx)
		bCtx, bCancel := context.WithCancel(ctx)
		addrA := &net.UDPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 10001}
		addrB := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 1), Port: 24752}
		connA := &introDatagramConn{local: addrA, remote: addrB, in: make(chan []byte, 32), ctx: aCtx, cancel: aCancel}
		connB := &introDatagramConn{local: addrB, remote: addrA, in: make(chan []byte, 32), ctx: bCtx, cancel: bCancel}
		connA.peer, connB.peer = connB, connA

		acceptCh := make(chan *peer.Channel, 1)
		go func() {
			ch, err := peer.Accept(ctx, connB, model.UDP, func(peer.Hello) (secure.Config, error) { return cfgB, nil })
			if err != nil {
				acceptCh <- nil
				return
			}
			acceptCh <- ch
		}()
		dialCh, err := peer.Dial(ctx, connA, cfgA)
		if err != nil {
			t.Fatal(err)
		}
		defer dialCh.Close()
		respCh := <-acceptCh
		if respCh == nil {
			t.Fatal("peer accept failed")
		}
		defer respCh.Close()

		intro := introduction{Candidate: "0123456789abcdef0123456789abcdef", Endpoint: "fedcba9876543210fedcba9876543210", Ack: true}
		// Simulate a v0.3.3 responder on a 400ms RTT WAN link: no intro ACK,
		// first Link ping (type 2) arrives after 400ms.
		var receivedIntros atomic.Int32
		go func() {
			got, err := receiveIntroduction(ctx, respCh)
			if err != nil || got != intro {
				return
			}
			receivedIntros.Add(1)
			time.Sleep(400 * time.Millisecond)
			_ = respCh.Send(ctx, []byte{2, 0, 0, 0, 0, 0, 0, 0, 1})
			// Drain any unexpected duplicate introductions.
			for {
				raw, err := respCh.Receive(ctx)
				if err != nil {
					return
				}
				if len(raw) > 0 && raw[0] == 0 {
					receivedIntros.Add(1)
				}
			}
		}()

		if err := sendIntroduction(ctx, dialCh, intro); err != nil {
			t.Fatalf("sendIntroduction failed on 400ms RTT v0.3.3 peer: %v", err)
		}
		synctest.Wait()
		if got := receivedIntros.Load(); got != 1 {
			t.Fatalf("expected exactly 1 introduction on 400ms RTT link, got %d", got)
		}
	})
}
