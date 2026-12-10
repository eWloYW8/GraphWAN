package transport

import (
	"errors"
	"net"
	"syscall"

	"golang.org/x/sys/windows"
)

func ipAddressInUse(err error) bool { return errors.Is(err, windows.WSAEADDRINUSE) }
func ipFamilyUnavailable(err error) bool {
	return errors.Is(err, windows.WSAEAFNOSUPPORT) || errors.Is(err, windows.WSAEPROTONOSUPPORT) || errors.Is(err, windows.WSAEADDRNOTAVAIL)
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
	case windows.WSAEINTR,
		windows.WSAEWOULDBLOCK,
		windows.WSAECONNABORTED,
		windows.WSAECONNRESET,
		windows.WSAENETDOWN,
		windows.WSAENETRESET,
		windows.WSAENETUNREACH,
		windows.WSAEHOSTDOWN,
		windows.WSAEHOSTUNREACH,
		windows.WSAEMFILE,
		windows.WSAENOBUFS:
		return true
	default:
		return false
	}
}
