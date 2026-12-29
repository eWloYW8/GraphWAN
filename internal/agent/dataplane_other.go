//go:build !linux

package agent

import (
	"errors"
	"io"
)

func isTransientReadError(err error) bool {
	return errors.Is(err, io.ErrShortBuffer)
}
