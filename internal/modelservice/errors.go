package modelservice

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"

	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
)

var (
	ErrStorage   = errors.New("model configuration storage unavailable")
	ErrNetwork   = errors.New("model network request failed")
	ErrTemporary = fmt.Errorf("%w: temporary failure", ErrNetwork)
	ErrFailed    = errors.New("model request failed")
)

// HTTPError deliberately carries neither an upstream body nor an underlying
// exception. An input limit rejection still matches ErrInputTooLong.
type HTTPError struct {
	StatusCode int
	TooLong    bool
}

func (e HTTPError) Error() string        { return fmt.Sprintf("model request failed: HTTP %d", e.StatusCode) }
func (e HTTPError) HTTPStatus() int      { return e.StatusCode }
func (e HTTPError) Is(target error) bool { return e.TooLong && target == ErrInputTooLong }

func HTTPStatus(err error) (int, bool) {
	var status interface{ HTTPStatus() int }
	if errors.As(err, &status) {
		return status.HTTPStatus(), true
	}
	return 0, false
}

func InputTooLong(err error) bool {
	var limit interface{ InputTooLong() bool }
	return errors.Is(err, ErrInputTooLong) || errors.As(err, &limit) && limit.InputTooLong()
}

// Retryable classifies failures, never retries a request. In particular, an
// invalid certificate or permanent name/address error inside a dial failure
// must not be downgraded to a transient network error.
func Retryable(err error) bool {
	if errors.Is(err, context.Canceled) || errors.Is(err, pluginlife.ErrRetired) {
		return false
	}
	if status, ok := HTTPStatus(err); ok {
		return status == 429 || status >= 500 && status <= 599
	}
	var verification *tls.CertificateVerificationError
	var authority x509.UnknownAuthorityError
	var invalid x509.CertificateInvalidError
	var hostname x509.HostnameError
	if errors.As(err, &verification) || errors.As(err, &authority) || errors.As(err, &invalid) || errors.As(err, &hostname) {
		return false
	}
	var dns *net.DNSError
	if errors.As(err, &dns) {
		return dns.Timeout() || dns.Temporary()
	}
	var address *net.AddrError
	if errors.As(err, &address) {
		return false
	}
	var network net.Error
	if errors.As(err, &network) && (network.Timeout() || network.Temporary()) {
		return true
	}
	var operation *net.OpError
	if errors.As(err, &operation) {
		return operation.Op == "dial" || operation.Op == "read" || operation.Op == "write"
	}
	return errors.Is(err, ErrTemporary) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)
}

// Project each provider error onto safe business data. Wrapping with %w or
// retaining the original error would disclose private URLs, keys or bodies.
func publicError(err error) error {
	if err == nil {
		return nil
	}
	for _, known := range []error{context.Canceled, context.DeadlineExceeded, pluginlife.ErrRetired, pluginlife.ErrOperation, ErrDisabled, ErrNoStream, ErrStorage} {
		if errors.Is(err, known) {
			return known
		}
	}
	if code, ok := HTTPStatus(err); ok {
		return HTTPError{StatusCode: code, TooLong: InputTooLong(err)}
	}
	if InputTooLong(err) {
		return ErrInputTooLong
	}
	var network net.Error
	if errors.As(err, &network) && network.Timeout() {
		return context.DeadlineExceeded
	}
	if Retryable(err) {
		return ErrTemporary
	}
	if network != nil || errors.Is(err, ErrNetwork) {
		return ErrNetwork
	}
	return ErrFailed
}
