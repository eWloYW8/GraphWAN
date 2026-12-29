//go:build linux

package agent

import (
	"errors"
	"io"

	wgtun "golang.zx2c4.com/wireguard/tun"
)

func isTransientReadError(err error) bool {
	return errors.Is(err, io.ErrShortBuffer) || errors.Is(err, wgtun.ErrTooManySegments)
}
