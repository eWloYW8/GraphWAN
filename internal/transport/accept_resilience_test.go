package transport

import (
	"errors"
	"net"
	"sync"
	"sync/atomic"
	"testing"
)

type timeoutError struct{}

func (timeoutError) Error() string   { return "temporary accept timeout" }
func (timeoutError) Timeout() bool   { return true }
func (timeoutError) Temporary() bool { return true }

type stubAcceptResult struct {
	conn net.Conn
	err  error
}

type stubListener struct {
	addr    net.Addr
	results chan stubAcceptResult
	done    chan struct{}
	once    sync.Once
	closed  atomic.Bool
}

func newStubListener() *stubListener {
	return &stubListener{
		addr:    &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 24752},
		results: make(chan stubAcceptResult, 8),
		done:    make(chan struct{}),
	}
}

func (l *stubListener) Accept() (net.Conn, error) {
	select {
	case <-l.done:
		return nil, net.ErrClosed
	case res := <-l.results:
		return res.conn, res.err
	}
}

func (l *stubListener) Close() error {
	l.once.Do(func() {
		l.closed.Store(true)
		close(l.done)
	})
	return nil
}

func (l *stubListener) Addr() net.Addr { return l.addr }

func TestTCPAcceptSkipsConfigureFailure(t *testing.T) {
	prev := configureAcceptedTCP
	defer func() { configureAcceptedTCP = prev }()

	firstA, firstB := net.Pipe()
	defer firstB.Close()
	secondA, secondB := net.Pipe()
	defer secondB.Close()

	var calls atomic.Int32
	configureAcceptedTCP = func(conn net.Conn) error {
		if calls.Add(1) == 1 {
			return errors.New("set TCP unsent backlog: transient failure")
		}
		return nil
	}

	raw := newStubListener()
	raw.results <- stubAcceptResult{conn: firstA}
	raw.results <- stubAcceptResult{conn: secondA}

	tcp := &TCP{Listener: raw, done: make(chan struct{})}
	defer tcp.Close()

	got, err := tcp.Accept()
	if err != nil {
		t.Fatalf("Accept failed after single-connection configure error: %v", err)
	}
	defer got.Close()
	if got != secondA {
		t.Fatal("expected second connection after first configure error was skipped")
	}
	if _, err := firstA.Write([]byte("x")); err == nil {
		t.Fatal("expected failed connection to be closed")
	}
}

func TestListenerSetRetriesTransientAcceptErrors(t *testing.T) {
	l1 := newStubListener()
	l2 := newStubListener()
	merged := mergeListeners([]net.Listener{l1, l2})
	defer merged.Close()

	a, b := net.Pipe()
	defer b.Close()

	l1.results <- stubAcceptResult{err: timeoutError{}}
	l1.results <- stubAcceptResult{conn: a}

	got, err := merged.Accept()
	if err != nil {
		t.Fatalf("merged listener stopped on transient accept error: %v", err)
	}
	defer got.Close()
	if got != a {
		t.Fatal("expected connection after transient error")
	}
	if l1.closed.Load() || l2.closed.Load() {
		t.Fatal("merged listeners should remain open after transient error")
	}
}

func TestListenerSetStopsOnFatalError(t *testing.T) {
	l1 := newStubListener()
	l2 := newStubListener()
	merged := mergeListeners([]net.Listener{l1, l2})
	defer merged.Close()

	fatalErr := errors.New("fatal listener error")
	l1.results <- stubAcceptResult{err: fatalErr}

	if _, err := merged.Accept(); !errors.Is(err, fatalErr) {
		t.Fatalf("expected %v after fatal error, got %v", fatalErr, err)
	}
	if !l1.closed.Load() || !l2.closed.Load() {
		t.Fatal("expected both listeners to close on fatal error")
	}
}

func TestListenerSetExplicitCloseReturnsErrClosed(t *testing.T) {
	l1 := newStubListener()
	l2 := newStubListener()
	merged := mergeListeners([]net.Listener{l1, l2})
	if err := merged.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := merged.Accept(); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("expected net.ErrClosed after explicit Close, got %v", err)
	}
}
