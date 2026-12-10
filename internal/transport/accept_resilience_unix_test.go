//go:build !windows

package transport

import (
	"net"
	"syscall"
	"testing"
)

func TestIsTransientAcceptErrorUnix(t *testing.T) {
	for _, errno := range []syscall.Errno{
		syscall.ECONNABORTED,
		syscall.ECONNRESET,
		syscall.EPROTO,
		syscall.EMFILE,
		syscall.ENFILE,
		syscall.ENETDOWN,
		syscall.EHOSTUNREACH,
	} {
		err := &net.OpError{Op: "accept", Net: "tcp", Err: errno}
		if !IsTransientAcceptError(err) {
			t.Fatalf("expected %v to be transient", errno)
		}
	}
	if IsTransientAcceptError(net.ErrClosed) {
		t.Fatal("net.ErrClosed must not be transient")
	}
	if IsTransientAcceptError(&net.OpError{Op: "accept", Net: "tcp", Err: syscall.EINVAL}) {
		t.Fatal("EINVAL must not be transient")
	}
}
