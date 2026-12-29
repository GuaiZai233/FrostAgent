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

	base      *url.URL
	ctx       context.Context
	cancel    context.CancelFunc
	mu        sync.Mutex
	body      io.ReadCloser
	reader    *bufio.Reader
	upload    strings.Builder
	remaining string
}

func NewHTTPCall(parent context.Context, approvedBase string) (*HTTPCall, error) {
	base, err := url.Parse(approvedBase)
	if err != nil || (base.Scheme != "http" && base.Scheme != "https") || base.Hostname() == "" ||
		base.User != nil || base.Opaque != "" || base.RawQuery != "" || base.Fragment != "" || !safeHTTPPath(base) {
		return nil, ErrDenied
	}
	ctx, cancel := detachedCallContext(parent)
	return &HTTPCall{base: base, ctx: ctx, cancel: cancel}, nil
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
		c.body, c.reader, c.remaining = nil, nil, ""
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
		if c.upload.Len()+len(input.Chunk) > maxDispatchPayload {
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
		// ReadSlice enforces the allocation limit even for an endless line.
		line, err := c.reader.ReadSlice('\n')
		if errors.Is(err, bufio.ErrBufferFull) || len(line) > 2048 {
			c.closeBody()
			return "", ErrQuota
		}
		if err != nil && !errors.Is(err, io.EOF) {
			c.closeBody()
			return "", c.transportFailure(err)
		}
		if len(line) == 0 && errors.Is(err, io.EOF) {
			c.closeBody()
			return `{"line":"","done":true}`, nil
		}
		if !utf8.Valid(line) {
			c.closeBody()
			return "", ErrInvalid
		}
		c.remaining = string(line)
		return c.lineChunk(), nil
	default:
		return "", ErrDenied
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
	if c.upload.Len()+len(input.Body) > maxDispatchPayload {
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
	client := &http.Client{Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		return "", c.transportFailure(err)
	}
	if request.Operation == "open" && resp.StatusCode >= 200 && resp.StatusCode < 300 {
		c.body, c.reader = resp.Body, bufio.NewReaderSize(resp.Body, 2049)
		return encode(map[string]int{"status": resp.StatusCode}), nil
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		if c.ObserveFailure != nil {
			c.ObserveFailure(resp.StatusCode, io.LimitReader(resp.Body, int64(sessionLimits.result)), nil)
		}
		return encode(map[string]any{"status": resp.StatusCode, "body": ""}), nil
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, int64(sessionLimits.result)+1))
	if err != nil {
		return "", c.transportFailure(err)
	}
	if len(raw) > sessionLimits.result {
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
