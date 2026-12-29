//go:build plugins

package pluginpoc

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// HTTPCall owns at most one response in a single authorized guest dispatch.
// The capability handler supplies the approved base URL and binds this object
// to the calling identity and token. No guest can create a grant by naming a URL.
type HTTPCall struct {
	// ObserveFailure runs synchronously on the trusted side of the capability.
	// It may inspect a bounded response or a transport error for classification.
	// Neither the error body nor the original error crosses the VM bridge.
	ObserveFailure func(status int, body io.Reader, cause error)

	maxUpload, maxResponse int
	timeout                time.Duration
	base                   *url.URL
	ctx                    context.Context
	cancel                 context.CancelFunc
	mu                     sync.Mutex
	body                   io.ReadCloser
	reader                 *bufio.Reader
	crBytes                int // size of the previous CR-terminated line, pending an optional LF
	upload                 strings.Builder
	remaining              string
}

func NewHTTPCall(parent context.Context, approvedBase string) (*HTTPCall, error) {
	base, err := url.Parse(approvedBase)
	if err != nil || (base.Scheme != "http" && base.Scheme != "https") || base.Hostname() == "" ||
		base.User != nil || base.Opaque != "" || base.RawQuery != "" || base.Fragment != "" || !safeHTTPPath(base) {
		return nil, ErrDenied
	}
	ctx, cancel := detachedCallContext(parent)
	return &HTTPCall{base: base, ctx: ctx, cancel: cancel,
		maxUpload: maxDispatchPayload, maxResponse: sessionLimits.result, timeout: 10 * time.Second}, nil
}

// NewServiceHTTPCall is only used by trusted, typed service bindings. The
// enclosing request must have a deadline covering headers and all body reads.
func NewServiceHTTPCall(parent context.Context, approvedBase string) (*HTTPCall, error) {
	if parent == nil {
		return nil, ErrInvalid
	}
	if _, ok := parent.Deadline(); !ok {
		return nil, ErrInvalid
	}
	call, err := NewHTTPCall(parent, approvedBase)
	if err != nil {
		return nil, err
	}
	call.maxUpload, call.maxResponse, call.timeout = serviceInputLimit, serviceResultLimit, 0
	return call, nil
}

func safeHTTPPath(u *url.URL) bool {
	if u.RawPath != "" || strings.ContainsAny(u.Path, "\\%\x00") {
		return false
	}
	for part := range strings.SplitSeq(u.Path, "/") {
		if part == "." || part == ".." {
			return false
		}
	}
	return true
}

func (c *HTTPCall) Close() {
	// Interrupt a blocked Do or Read before waiting for its critical section.
	c.cancel()
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closeBody()
}

func (c *HTTPCall) closeBody() {
	if c.body != nil {
		_ = c.body.Close()
		c.body, c.reader, c.remaining, c.crBytes = nil, nil, "", 0
	}
}

func (c *HTTPCall) Call(ctx context.Context, request CapabilityRequest) (string, error) {
	if _, ok := CapabilityScopeFromContext(ctx); !ok || request.Capability != "network.http" {
		return "", ErrDenied
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	if c.ctx.Err() != nil {
		return "", c.ctx.Err()
	}
	// A single RPC's context ends between reads. Keep the response alive only
	// for the enclosing dispatch and forward revocation during every blocking RPC.
	stop := context.AfterFunc(ctx, c.cancel)
	defer stop()
	switch request.Operation {
	case "write":
		var input struct {
			Token string `json:"token"`
			Chunk string `json:"chunk"`
		}
		if !decodeBounded(request.Input, &input, maxText) || input.Token == "" || input.Chunk == "" || c.body != nil || c.remaining != "" {
			return "", ErrInvalid
		}
		if c.upload.Len()+len(input.Chunk) > c.maxUpload {
			return "", ErrQuota
		}
		c.upload.WriteString(input.Chunk)
		return "{}", nil
	case "receive":
		var input struct {
			Token string `json:"token"`
		}
		if !decodeBounded(request.Input, &input, maxText) || input.Token == "" || c.body != nil || c.remaining == "" {
			return "", ErrInvalid
		}
		return c.nextChunk(0), nil
	case "request", "open":
		if c.body != nil || c.remaining != "" {
			return "", ErrDenied
		}
		return c.send(request)
	case "read", "close":
		var input struct {
			Token string `json:"token"`
		}
		if !decodeBounded(request.Input, &input, maxText) || input.Token == "" {
			return "", ErrInvalid
		}
		if request.Operation == "close" {
			closed := c.body != nil
			c.closeBody()
			return encode(map[string]bool{"closed": closed}), nil
		}
		if c.reader == nil {
			return "", ErrDenied
		}
		if c.remaining != "" {
			return c.lineChunk(), nil
		}
		line, err := c.readLine()
		if err != nil {
			c.closeBody()
			if errors.Is(err, io.EOF) {
				return `{"line":"","done":true}`, nil
			}
			return "", err
		}
		c.remaining = line
		return c.lineChunk(), nil
	default:
		return "", ErrDenied
	}
}

// readLine returns only terminated lines. Deliver CR immediately so a live
// producer need not send another byte before the guest can process the line.
func (c *HTTPCall) readLine() (string, error) {
	var line [2048]byte
	n := 0
	for {
		b, err := c.reader.ReadByte()
		if errors.Is(err, io.EOF) {
			return "", io.EOF
		}
		if err != nil {
			return "", c.transportFailure(err)
		}
		if prev := c.crBytes; prev != 0 {
			c.crBytes = 0
			if b == '\n' {
				if prev == len(line) {
					return "", ErrQuota
				}
				continue
			}
		}
		if n == len(line) {
			return "", ErrQuota
		}
		line[n] = b
		n++
		if b == '\r' {
			c.crBytes = n
		} else if b != '\n' {
			continue
		}
		if !utf8.Valid(line[:n]) {
			return "", ErrInvalid
		}
		return string(line[:n]), nil
	}
}

func (c *HTTPCall) send(request CapabilityRequest) (string, error) {
	var input struct {
		Token   string            `json:"token"`
		Method  string            `json:"method"`
		URL     string            `json:"url"`
		Headers map[string]string `json:"headers"`
		Body    string            `json:"body"`
	}
	if !decodeBounded(request.Input, &input, maxText) || input.Token == "" {
		return "", ErrInvalid
	}
	switch input.Method {
	case http.MethodGet, http.MethodPost, http.MethodPut, http.MethodDelete, http.MethodHead:
	default:
		return "", ErrDenied
	}
	u, err := url.Parse(input.URL)
	basePath := strings.TrimSuffix(c.base.Path, "/")
	if err != nil || u.Scheme != c.base.Scheme || u.Host != c.base.Host || u.User != nil || u.Opaque != "" ||
		u.Fragment != "" || !safeHTTPPath(u) || (u.Path != basePath && !strings.HasPrefix(u.Path, basePath+"/")) {
		return "", ErrDenied
	}
	if c.upload.Len()+len(input.Body) > c.maxUpload {
		return "", ErrQuota
	}
	c.upload.WriteString(input.Body)
	body := c.upload.String()
	c.upload.Reset()
	req, err := http.NewRequestWithContext(c.ctx, input.Method, u.String(), strings.NewReader(body))
	if err != nil {
		return "", ErrInvalid
	}
	for name, value := range input.Headers {
		if name == "" || strings.TrimSpace(name) != name || strings.ContainsAny(name, "\r\n:") || strings.ContainsAny(value, "\r\n") || len(value) > 1024 {
			return "", ErrDenied
		}
		switch strings.ToLower(name) {
		case "host", "connection", "content-length", "transfer-encoding", "upgrade", "trailer", "te", "proxy-connection", "proxy-authorization":
			return "", ErrDenied
		}
		req.Header.Set(name, value)
	}
	client := &http.Client{Timeout: c.timeout, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		return "", c.transportFailure(err)
	}
	if request.Operation == "open" && resp.StatusCode >= 200 && resp.StatusCode < 300 {
		c.body, c.reader = resp.Body, bufio.NewReader(resp.Body)
		return encode(map[string]int{"status": resp.StatusCode}), nil
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		if c.ObserveFailure != nil {
			c.ObserveFailure(resp.StatusCode, io.LimitReader(resp.Body, int64(sessionLimits.result)), nil)
		}
		return encode(map[string]any{"status": resp.StatusCode, "body": ""}), nil
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, int64(c.maxResponse)+1))
	if err != nil {
		return "", c.transportFailure(err)
	}
	if len(raw) > c.maxResponse {
		return "", ErrQuota
	}
	if !utf8.Valid(raw) {
		return "", ErrInvalid
	}
	c.remaining = string(raw)
	return c.nextChunk(resp.StatusCode), nil
}

func (c *HTTPCall) transportFailure(err error) error {
	if c.ctx.Err() != nil {
		return c.ctx.Err()
	}
	if errors.Is(err, context.Canceled) {
		return context.Canceled
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return context.DeadlineExceeded
	}
	if c.ObserveFailure != nil {
		c.ObserveFailure(0, nil, err)
	}
	return ErrRuntime
}

func (c *HTTPCall) lineChunk() string {
	part := c.takeChunk()
	return encode(map[string]any{"line": part, "more": c.remaining != "", "done": false})
}

func (c *HTTPCall) nextChunk(status int) string {
	part := c.takeChunk()
	return encode(map[string]any{"body": part, "more": c.remaining != "", "status": status})
}

// Stay under the capability envelope even if every byte needs a JSON escape.
// Uploads and responses also have separate aggregate dispatch/result limits.
func (c *HTTPCall) takeChunk() string {
	n := min(len(c.remaining), (maxText-128)/6)
	for n < len(c.remaining) && !utf8.RuneStart(c.remaining[n]) {
		n--
	}
	part := c.remaining[:n]
	c.remaining = c.remaining[n:]
	return part
}
