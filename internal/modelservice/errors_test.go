package modelservice

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"strings"
	"testing"

	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
)

func TestNativeModelPublicErrors(t *testing.T) {
	for _, tt := range []struct {
		cause error
		want  error
		retry bool
	}{
		{context.Canceled, context.Canceled, false},
		{context.DeadlineExceeded, context.DeadlineExceeded, true},
		{ErrDisabled, ErrDisabled, false},
		{ErrNoStream, ErrNoStream, false},
		{ErrInputTooLong, ErrInputTooLong, false},
		{pluginlife.ErrRetired, pluginlife.ErrRetired, false},
		{io.ErrUnexpectedEOF, ErrTemporary, true},
		{&url.Error{Op: "Post", URL: "private", Err: &net.OpError{Op: "dial", Err: &net.DNSError{IsNotFound: true}}}, ErrNetwork, false},
		{&net.OpError{Op: "dial", Err: x509.UnknownAuthorityError{}}, ErrNetwork, false},
		{&net.OpError{Op: "read", Err: errors.New("private")}, ErrTemporary, true},
		{errors.New("private"), ErrFailed, false},
	} {
		_, c := attach(t, nativeSession{chat: func(context.Context, core.ChatRequest, func(string) error) (*core.ChatResponse, error) {
			return &core.ChatResponse{}, fmt.Errorf("private: %w", tt.cause)
		}})
		out, err := c.Provider(WorkloadDialogue, 0).Chat(t.Context(), core.ChatRequest{})
		if out != nil || !errors.Is(err, tt.want) || Retryable(err) != tt.retry || strings.Contains(err.Error(), "private") {
			t.Errorf("%T: got %T, want %v, retry=%t", tt.cause, err, tt.want, tt.retry)
		}
	}
	for _, code := range []int{400, 429, 502} {
		err := publicError(fmt.Errorf("private: %w", HTTPError{StatusCode: code, TooLong: code == 400}))
		if status, ok := HTTPStatus(err); !ok || status != code || Retryable(err) != (code != 400) || InputTooLong(err) != (code == 400) || errors.Unwrap(err) != nil {
			t.Errorf("status %d: classification lost", code)
		}
	}
}
