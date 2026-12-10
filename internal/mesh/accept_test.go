package mesh

import (
	"context"
	"errors"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type acceptTimeoutError struct{}

func (acceptTimeoutError) Error() string   { return "temporary accept error" }
func (acceptTimeoutError) Timeout() bool   { return true }
func (acceptTimeoutError) Temporary() bool { return true }

type acceptStep struct {
	conn net.Conn
	err  error
}

type fakeTCPListener struct {
	steps  chan acceptStep
	done   chan struct{}
	once   sync.Once
	closed atomic.Bool
}

func newFakeTCPListener() *fakeTCPListener {
	return &fakeTCPListener{
		steps: make(chan acceptStep, 8),
		done:  make(chan struct{}),
	}
}

func (l *fakeTCPListener) Accept() (net.Conn, error) {
	select {
	case <-l.done:
		return nil, net.ErrClosed
	case step := <-l.steps:
		return step.conn, step.err
	}
}

func (l *fakeTCPListener) Close() error {
	l.once.Do(func() {
		l.closed.Store(true)
		close(l.done)
	})
	return nil
}

func (l *fakeTCPListener) Addr() net.Addr {
	return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 24752}
}

func TestMeshAcceptTCPRetriesTransientAndClosesOnFatal(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	listener := newFakeTCPListener()
	m := &Mesh{
		ctx:        ctx,
		cancel:     cancel,
		listener:   listener,
		sniffSlots: make(chan struct{}, 1),
		pending:    map[net.Conn]bool{},
	}

	// Fill sniffSlots so classify closes any accepted connection immediately
	// without spawning a classifier goroutine.
	m.sniffSlots <- struct{}{}

	a, b := net.Pipe()
	defer b.Close()

	listener.steps <- acceptStep{err: acceptTimeoutError{}}
	listener.steps <- acceptStep{conn: a}
	listener.steps <- acceptStep{err: errors.New("permanent failure")}

	m.wg.Add(1)
	go m.acceptTCP()

	done := make(chan struct{})
	go func() {
		m.wg.Wait()
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("acceptTCP did not exit after fatal error")
	}

	if _, err := a.Write([]byte("x")); err == nil {
		t.Fatal("expected connection accepted after transient error to be processed and closed")
	}
	if !listener.closed.Load() {
		t.Fatal("expected acceptTCP to close listener before exiting on fatal error")
	}
}
