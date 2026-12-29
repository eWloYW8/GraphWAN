package tunnel

import (
	"bytes"
	"net/netip"
	"sync"
	"testing"
)

type stubRing struct {
	mu       sync.Mutex
	packets  [][]byte
	released int
	closed   bool
}

func (r *stubRing) receive() ([]byte, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.packets) == 0 {
		return nil, errRingEmpty
	}
	p := r.packets[0]
	r.packets = r.packets[1:]
	return p, nil
}
func (r *stubRing) release([]byte) {
	r.mu.Lock()
	r.released++
	r.mu.Unlock()
}
func (r *stubRing) allocate(n int) ([]byte, error) { return make([]byte, n), nil }
func (r *stubRing) send([]byte)                    {}
func (r *stubRing) wait() error                    { return nil }
func (r *stubRing) wake() error                    { return nil }
func (r *stubRing) close() error                   { r.closed = true; return nil }

func TestRingDeviceDropsOversizedAndNonIPPackets(t *testing.T) {
	valid := make([]byte, 20)
	valid[0] = 0x45
	oversized := make([]byte, 64)
	oversized[0] = 0x45
	nonIP := []byte{0x00, 0x01, 0x02, 0x03}

	ring := &stubRing{packets: [][]byte{oversized, nonIP, valid}}
	dev := &ringDevice{
		ring:   ring,
		config: Config{Name: "gwring0", Address: netip.MustParsePrefix("10.0.0.1/24"), MTU: 1420},
	}
	defer dev.Close()

	buf := make([]byte, 32)
	n, err := dev.Read(buf)
	if err != nil {
		t.Fatalf("Read failed on dropped malformed/oversized frames: %v", err)
	}
	if n != len(valid) || !bytes.Equal(buf[:n], valid) {
		t.Fatalf("unexpected packet read: len=%d", n)
	}
	if ring.released != 3 {
		t.Fatalf("expected all 3 ring packets released, got %d", ring.released)
	}
}
