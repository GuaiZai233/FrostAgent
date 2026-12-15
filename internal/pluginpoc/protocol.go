// Package pluginpoc hosts one repository-controlled example, not a plugin loader.
package pluginpoc

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"unicode/utf8"
)

const (
	maxWire = 32 << 10
	maxText = 4096
)

var (
	ErrRuntime = errors.New("runtime_failed")
	ErrQuota   = errors.New("quota_exceeded")
	ErrDenied  = errors.New("permission_denied")
	ErrInvalid = errors.New("invalid_request")
)

type request struct {
	Version int    `json:"protocolVersion"`
	ID      string `json:"requestId"`
	Method  string `json:"method"`
	Payload string `json:"payload"`
}

type fault struct {
	Code      string `json:"code"`
	Message   string `json:"message"`
	Retryable bool   `json:"retryable"`
}

type response struct {
	Version int     `json:"protocolVersion"`
	ID      string  `json:"requestId"`
	OK      bool    `json:"ok"`
	Data    *string `json:"data,omitempty"`
	Error   *fault  `json:"error,omitempty"`
}

func encode(v any) string {
	// Wire types contain only primitive values and fixed structs.
	b, _ := json.Marshal(v)
	return string(b)
}

func decode(s string, dst any) bool {
	return decodeBounded(s, dst, maxWire)
}

func decodeBounded(s string, dst any, limit int) bool {
	if len(s) > limit || !utf8.ValidString(s) {
		return false
	}
	d := json.NewDecoder(bytes.NewBufferString(s))
	d.DisallowUnknownFields()
	return d.Decode(dst) == nil && d.Decode(new(any)) == io.EOF
}

func reply(id, data string, err error) string {
	res := response{Version: 1, ID: id}
	switch {
	case err == nil:
		res.OK = true
		res.Data = &data
	case errors.Is(err, ErrInvalid):
		res.Error = &fault{"invalid_request", "Invalid request", false}
	case errors.Is(err, ErrQuota):
		res.Error = &fault{"quota_exceeded", "Quota exceeded", false}
	case errors.Is(err, ErrDenied):
		res.Error = &fault{"permission_denied", "Permission is not granted", false}
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		res.Error = &fault{"canceled", "Call canceled", false}
	default:
		res.Error = &fault{"runtime_failed", "Runtime failed", false}
	}
	return encode(res)
}
