package peer

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"net"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/eWloYW8/GraphWAN/internal/model"
	"github.com/eWloYW8/GraphWAN/internal/secure"
)

type datagramConn struct {
	local, remote *net.UDPAddr
	in            chan []byte
	peer          *datagramConn
	ctx           context.Context
	cancel        context.CancelFunc
	sent          atomic.Int32
	dropFirst     *atomic.Bool
}

func (c *datagramConn) Unreliable() bool     { return true }
func (c *datagramConn) LocalAddr() net.Addr  { return c.local }
func (c *datagramConn) RemoteAddr() net.Addr { return c.remote }
func (c *datagramConn) Close() error         { c.cancel(); return nil }
func (c *datagramConn) Send(ctx context.Context, raw []byte) error {
	c.sent.Add(1)
	if c.dropFirst != nil && c.dropFirst.CompareAndSwap(false, true) {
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
func (c *datagramConn) Receive(ctx context.Context) ([]byte, error) {
	select {
	case <-c.ctx.Done():
		return nil, net.ErrClosed
	case <-ctx.Done():
		return nil, ctx.Err()
	case raw := <-c.in:
		return raw, nil
	}
}

func newDatagramPair(parent context.Context) (*datagramConn, *datagramConn) {
	aCtx, aCancel := context.WithCancel(parent)
	bCtx, bCancel := context.WithCancel(parent)
	addrA := &net.UDPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 10001}
	addrB := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 1), Port: 24752}
	a := &datagramConn{local: addrA, remote: addrB, in: make(chan []byte, 32), ctx: aCtx, cancel: aCancel}
	b := &datagramConn{local: addrB, remote: addrA, in: make(chan []byte, 32), ctx: bCtx, cancel: bCancel}
	a.peer, b.peer = b, a
	return a, b
}

func TestUDPAcceptDoesNotTimerRetransmitReply(t *testing.T) {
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

		// Part 1: A single hello with no follow-up must trigger exactly one reply
		// (no 250ms timer-driven amplification), and a duplicate hello triggers one resend.
		client, server := newDatagramPair(ctx)
		h, err := secure.NewHandshake(cfgA)
		if err != nil {
			t.Fatal(err)
		}
		first, _, err := h.Write()
		if err != nil {
			t.Fatal(err)
		}
		hello, err := (Hello{Network: netID, Edge: edgeID, Initiator: nodeA, Responder: nodeB, Transport: model.UDP}).marshal(first)
		if err != nil {
			t.Fatal(err)
		}
		acceptCtx, acceptCancel := context.WithTimeout(ctx, 2*time.Second)
		defer acceptCancel()
		done := make(chan error, 1)
		go func() {
			_, err := Accept(acceptCtx, server, model.UDP, func(Hello) (secure.Config, error) { return cfgB, nil })
			done <- err
		}()
		if err := client.Send(ctx, hello); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Second)
		synctest.Wait()
		if got := server.sent.Load(); got != 1 {
			t.Fatalf("responder sent %d replies to a single hello, want 1", got)
		}
		if err := client.Send(ctx, hello); err != nil {
			t.Fatal(err)
		}
		time.Sleep(500 * time.Millisecond)
		synctest.Wait()
		if got := server.sent.Load(); got != 2 {
			t.Fatalf("responder sent %d replies after 1 duplicate hello, want 2", got)
		}
		<-done

		// Part 2: Dropping the responder's first reply still succeeds because the
		// initiator retransmits hello and the responder replies to duplicates.
		client2, server2 := newDatagramPair(ctx)
		var dropped atomic.Bool
		server2.dropFirst = &dropped
		acceptDone := make(chan *Channel, 1)
		go func() {
			ch, err := Accept(ctx, server2, model.UDP, func(Hello) (secure.Config, error) { return cfgB, nil })
			if err != nil {
				acceptDone <- nil
				return
			}
			acceptDone <- ch
		}()
		dialCh, err := Dial(ctx, client2, cfgA)
		if err != nil {
			t.Fatalf("UDP dial failed after dropped reply: %v", err)
		}
		defer dialCh.Close()
		respCh := <-acceptDone
		if respCh == nil {
			t.Fatal("UDP accept failed after dropped reply")
		}
		defer respCh.Close()
		if !dropped.Load() {
			t.Fatal("first reply was not dropped")
		}
	})
}
