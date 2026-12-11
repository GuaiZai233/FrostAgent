//go:build !windows

package managementipc

import "context"

// Preflight checks that the local endpoint can be dialed.
func Preflight(ctx context.Context, path string) error {
	conn, err := Dial(ctx, path)
	if err != nil {
		return err
	}
	conn.Close()
	return nil
}
