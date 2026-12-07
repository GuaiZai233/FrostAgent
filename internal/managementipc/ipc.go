// Package managementipc implements the OS-authenticated local management transport.
package managementipc

import (
	"context"
	"errors"
	"net"
	"net/http"
	"os"

	"github.com/GuaiZai233/FrostAgent/internal/managementauth"
)

type dialError struct {
	error
	diagnostic string
}

func (e *dialError) Unwrap() error { return e.error }

func newDialError(message string) error {
	return &dialError{error: errors.New(message), diagnostic: message}
}

// DialDiagnostic returns the path-free diagnostic carried by a local dial error.
func DialDiagnostic(err error) string {
	var dialErr *dialError
	if errors.As(err, &dialErr) {
		return dialErr.diagnostic
	}
	return ""
}

func Endpoint() string {
	if path := os.Getenv("FROSTAGENT_IPC_PATH"); path != "" {
		return path
	}
	return defaultEndpoint
}
func Server(handler http.Handler) *http.Server {
	return &http.Server{
		Handler: handler,
		ConnContext: func(ctx context.Context, _ net.Conn) context.Context {
			return managementauth.WithLocalAdmin(ctx)
		},
	}
}
