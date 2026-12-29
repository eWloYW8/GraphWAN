package transport

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/binary"
	"io"
	"net"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/eWloYW8/GraphWAN/internal/model"
	"github.com/pion/stun/v3"
)

func TestTCPSTUNRetriesClosedCachedConn(t *testing.T) {
	server, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()

	var connections atomic.Int32
	go func() {
		for {
			conn, err := server.Accept()
			if err != nil {
				return
			}
			connections.Add(1)
			go func() {
				defer conn.Close()
				var header [20]byte
				if _, err := io.ReadFull(conn, header[:]); err != nil {
					return
				}
				size := int(binary.BigEndian.Uint16(header[2:4]))
				raw := make([]byte, 20+size)
				copy(raw, header[:])
				if _, err := io.ReadFull(conn, raw[20:]); err != nil {
					return
				}
				req := stun.New()
				req.Raw = raw
				if err := req.Decode(); err != nil {
					return
				}
				remote := conn.RemoteAddr().(*net.TCPAddr)
				resp, err := stun.Build(req, stun.BindingSuccess, &stun.XORMappedAddress{IP: remote.IP, Port: remote.Port}, stun.Fingerprint)
				if err != nil {
					return
				}
				_, _ = conn.Write(resp.Raw)
				// Immediately close after 1 response, simulating idle server FIN.
			}()
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	tcp, err := ListenTCP(ctx, "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer tcp.Close()

	serverAddr := server.Addr().(*net.TCPAddr).AddrPort()
	first, err := tcp.STUNBinding(ctx, serverAddr)
	if err != nil {
		t.Fatalf("first TCP STUN failed: %v", err)
	}
	// Give the server goroutine a moment to send FIN on the cached socket.
	time.Sleep(25 * time.Millisecond)
	second, err := tcp.STUNBinding(ctx, serverAddr)
	if err != nil {
		t.Fatalf("second TCP STUN failed on server-closed cached socket: %v", err)
	}
	if first != second {
		t.Fatalf("mappings differed: %v vs %v", first, second)
	}
	if connections.Load() < 2 {
		t.Fatalf("expected reconnect after closed cached socket, saw %d connections", connections.Load())
	}
}

func TestQUICDialAtNotBlockedByInboundSlots(t *testing.T) {
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	udp, quicHub, err := ListenUDPQUIC("127.0.0.1:0", priv)
	if err != nil {
		t.Fatal(err)
	}
	defer udp.Close()

	for range cap(quicHub.slots) {
		quicHub.slots <- struct{}{}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	ep := model.Endpoint{ID: "00000000000000000000000000000001", Source: model.Manual, Transport: model.QUIC, URL: "quic://127.0.0.1:1"}
	_, err = quicHub.DialAt(ctx, ep, 4, priv.Public().(ed25519.PublicKey), netip.MustParseAddr("127.0.0.1"))
	if err != nil && strings.Contains(err.Error(), "QUIC pending connection limit reached") {
		t.Fatalf("outbound QUIC DialAt was blocked by inbound slots: %v", err)
	}
}
