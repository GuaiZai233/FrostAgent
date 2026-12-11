//go:build linux || windows

package managementipc

import (
	"context"
	"errors"
	"syscall"
)

func systemDialError(err error) error {
	// System errors can wrap a socket or pipe name. Only expose the OS reason.
	var errno syscall.Errno
	switch {
	case errors.As(err, &errno):
		return &dialError{error: err, diagnostic: errno.Error()}
	case errors.Is(err, context.Canceled):
		return &dialError{error: err, diagnostic: context.Canceled.Error()}
	case errors.Is(err, context.DeadlineExceeded):
		return &dialError{error: err, diagnostic: context.DeadlineExceeded.Error()}
	default:
		return err
	}
}
