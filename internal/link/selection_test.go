package link

import (
	"bytes"
	"context"
	"encoding/binary"
	"net"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/eWloYW8/GraphWAN/internal/model"
)

func TestSelectionRecoveryAndTimeoutLatch(t *testing.T) {
	now := time.Unix(1000, 0)
	// A link that crosses Timeout latches timedOut and cannot resurrect via late pong.
	l := &Link{ctx: context.Background(), options: (Options{}).defaults(), control: make(chan []byte, 8), pending: map[uint64]time.Time{}}
	l.heartbeat(now)
	raw := <-l.control
	l.recordPong(binary.BigEndian.Uint64(raw[1:]), now.Add(time.Millisecond))
	l.heartbeat(now.Add(10 * time.Second))
	raw = <-l.control
	nonce := binary.BigEndian.Uint64(raw[1:])
	if l.healthyLocked(now.Add(15 * time.Second)) {
		t.Fatal("link stayed healthy at Timeout")
	}
	l.recordPong(nonce, now.Add(15*time.Second+time.Millisecond))
	if l.healthyLocked(now.Add(15*time.Second+2*time.Millisecond)) || l.heartbeat(now.Add(16*time.Second)) {
		t.Fatal("timed-out link resurrected via late pong")
	}

	// Leader must re-initiate selection if e.active was cleared while s.confirmed.
	makeHealthy := func(id string) *Link {
		return &Link{channel: selectionTestChannel{id: id, created: now}, ctx: context.Background(), options: (Options{}).defaults(), info: Info{CandidateID: id}, lastPong: now, rtt: 10 * time.Millisecond, control: make(chan []byte, 8)}
	}
	leader := NewCoordinatedEdge(model.ID("a"), model.ID("b"), "")
	l1 := makeHealthy("link1")
	leader.Add(l1)
	leader.selection.target, leader.selection.accepted, leader.selection.confirmed = "link1", true, true
	leader.selection.sequence = 1
	leader.advanceLocked(now)
	if leader.selection.confirmed || leader.selection.sequence != 2 || len(l1.control) != 1 {
		t.Fatalf("leader did not restart selection: seq=%d confirmed=%v ctrl=%d", leader.selection.sequence, leader.selection.confirmed, len(l1.control))
	}

	// Follower must re-activate its confirmed target if healthy when e.active is empty.
	follower := NewCoordinatedEdge(model.ID("b"), model.ID("a"), "")
	l2 := makeHealthy("link1")
	follower.Add(l2)
	follower.selection.target, follower.selection.accepted, follower.selection.confirmed = "link1", true, true
	follower.advanceLocked(now)
	if follower.active != "link1" {
		t.Fatalf("follower did not restore confirmed active link: active=%q", follower.active)
	}
}

type pathTestChannel struct {
	id            string
	local, remote *net.UDPAddr
	ctx           context.Context
	cancel        context.CancelFunc
	in            chan []byte
	peer          *pathTestChannel
	dropM3        *atomic.Bool
	sentPaths     atomic.Int32
}

func (c *pathTestChannel) ID() string           { return c.id }
func (c *pathTestChannel) Created() time.Time   { return time.Now() }
func (c *pathTestChannel) NeedsRekey() bool     { return false }
func (c *pathTestChannel) LocalAddr() net.Addr  { return c.local }
func (c *pathTestChannel) RemoteAddr() net.Addr { return c.remote }
func (c *pathTestChannel) Close() error         { c.cancel(); return nil }
func (c *pathTestChannel) Send(ctx context.Context, raw []byte) error {
	if raw[0] == pathMessage {
		c.sentPaths.Add(1)
		if c.dropM3 != nil && raw[1] == 1 && c.dropM3.CompareAndSwap(false, true) {
			return nil
		}
	}
	select {
	case <-c.peer.ctx.Done():
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case c.peer.in <- bytes.Clone(raw):
		return nil
	}
}
func (c *pathTestChannel) Receive(ctx context.Context) ([]byte, error) {
	select {
	case <-c.ctx.Done():
		return nil, net.ErrClosed
	case <-ctx.Done():
		return nil, ctx.Err()
	case raw := <-c.in:
		return raw, nil
	}
}

func TestPathExchangeRecoversFromDroppedFinalAck(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		var dropped atomic.Bool
		addrA, _ := net.ResolveUDPAddr("udp", "192.0.2.1:10001")
		addrB, _ := net.ResolveUDPAddr("udp", "198.51.100.1:24752")
		ctxA, cancelA := context.WithCancel(ctx)
		ctxB, cancelB := context.WithCancel(ctx)
		chA := &pathTestChannel{id: "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef", local: addrA, remote: addrB, ctx: ctxA, cancel: cancelA, in: make(chan []byte, 32)}
		chB := &pathTestChannel{id: chA.id, local: addrB, remote: addrA, ctx: ctxB, cancel: cancelB, in: make(chan []byte, 32), dropM3: &dropped}
		chA.peer, chB.peer = chB, chA

		id := func(s string) model.ID { return model.ID(s) }
		opts := Options{Heartbeat: 200 * time.Millisecond, IdleHeartbeat: 200 * time.Millisecond, Timeout: time.Second}
		initLink, err := New(ctx, chA, Info{NetworkID: id("00000000000000000000000000000001"), EdgeID: id("00000000000000000000000000000002"), PeerID: id("00000000000000000000000000000004"), CandidateID: "c1", Transport: model.UDP}, opts)
		if err != nil {
			t.Fatal(err)
		}
		defer initLink.Close()
		respOpts := opts
		respOpts.PathExchange = true
		respLink, err := New(ctx, chB, Info{NetworkID: id("00000000000000000000000000000001"), EdgeID: id("00000000000000000000000000000002"), PeerID: id("00000000000000000000000000000003"), CandidateID: "c1", Transport: model.UDP}, respOpts)
		if err != nil {
			t.Fatal(err)
		}
		defer respLink.Close()

		time.Sleep(2500 * time.Millisecond)
		synctest.Wait()
		if !dropped.Load() {
			t.Fatal("M3 was never dropped")
		}
		if _, ok := initLink.Path(); !ok {
			t.Fatal("initiator path exchange livelocked after dropped M3")
		}
		if _, ok := respLink.Path(); !ok {
			t.Fatal("responder path exchange not ready")
		}
		beforeA, beforeB := chA.sentPaths.Load(), chB.sentPaths.Load()
		time.Sleep(2 * time.Second)
		synctest.Wait()
		if chA.sentPaths.Load() != beforeA || chB.sentPaths.Load() != beforeB {
			t.Fatalf("path messages continued after convergence: init %d->%d resp %d->%d", beforeA, chA.sentPaths.Load(), beforeB, chB.sentPaths.Load())
		}
	})
}
