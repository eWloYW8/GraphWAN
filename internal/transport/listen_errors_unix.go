//go:build !windows

package transport

import (
	"errors"
	"net"
	"syscall"
)

func ipAddressInUse(err error) bool { return errors.Is(err, syscall.EADDRINUSE) }
func ipFamilyUnavailable(err error) bool {
	return errors.Is(err, syscall.EAFNOSUPPORT) || errors.Is(err, syscall.EPROTONOSUPPORT) || errors.Is(err, syscall.EADDRNOTAVAIL)
}

// IsTransientAcceptError reports whether an error returned by Listener.Accept
// represents a per-connection or temporary kernel condition rather than a
// permanently closed listener.
func IsTransientAcceptError(err error) bool {
	if err == nil || errors.Is(err, net.ErrClosed) {
		return false
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return true
	}
	var errno syscall.Errno
	if !errors.As(err, &errno) {
		return false
	}
	switch errno {
	case syscall.EINTR,
		syscall.EAGAIN,
		syscall.ECONNABORTED,
		syscall.ECONNRESET,
		syscall.EPROTO,
		syscall.ENETDOWN,
		syscall.ENETUNREACH,
		syscall.EHOSTDOWN,
		syscall.EHOSTUNREACH,
		syscall.ENOPROTOOPT,
		syscall.EOPNOTSUPP,
		syscall.EMFILE,
		syscall.ENFILE,
		syscall.ENOBUFS,
		syscall.ENOMEM:
		return true
	default:
		return false
	}
}
