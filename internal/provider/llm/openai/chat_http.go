package openai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/logs"
	"golang.org/x/net/http2"
)

const (
	maxChatRetries = 5
	maxChatDelay   = 10 * time.Second
)

// DoChatRequest reads a native API response. Chat Completions also supports
// streaming, so it passes a destination for the fully assembled stream.
func (c *Client) DoChatRequest(request *http.Request, chat core.ChatRequest) ([]byte, error) {
	return c.doChatRequest(request, chat, nil)
}

// Only replay the prepared HTTP request. Routing, accounting, validation and
// tool dispatch stay outside the retry budget, even after a partial stream.
func (c *Client) doChatRequest(request *http.Request, chat core.ChatRequest, completion *chatResponse) ([]byte, error) {
	ctx := request.Context()
	attempt := request
	for retries := 0; ; retries++ {
		if err := ctx.Err(); err != nil {
			if attempt.Body != nil {
				attempt.Body.Close()
			}
			return nil, err
		}
		body, header, err := c.chatAttempt(attempt, completion)
		if err == nil {
			if !chat.RetryDialogue || completion != nil && c.Stream || len(bytes.TrimSpace(body)) != 0 {
				return body, nil
			}
			// No wire payload is a failed request, unlike decoded empty content.
			err = io.EOF
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		var delay time.Duration
		if chat.RetryDialogue && request.GetBody != nil && retries < maxChatRetries && retryableChatError(err) {
			delay = chatRetryDelay(header.Get("Retry-After"), retries)
		}
		var upstream *HTTPError
		if delay <= 0 || delay > maxChatDelay {
			if errors.As(err, &upstream) {
				c.log().Error(logs.HTTP, fmt.Sprintf("API error (status %d): %s", upstream.StatusCode, upstream.Body), chat.TraceID)
			} else {
				c.log().Error(logs.HTTP, fmt.Sprintf("HTTP request failed: %v", err), chat.TraceID)
			}
			return nil, err
		}
		// Never put provider text, URLs or credentials into retry notices.
		reason := "transport failure"
		if errors.As(err, &upstream) {
			reason = fmt.Sprintf("HTTP %d", upstream.StatusCode)
		}
		c.log().Warn(logs.HTTP, fmt.Sprintf("Chat request failed (%s). Retrying in %v (%d/%d)", reason, delay, retries+1, maxChatRetries), chat.TraceID)
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
		attempt = request.Clone(ctx)
		attempt.Body, err = request.GetBody()
		if err != nil {
			return nil, err
		}
	}
}

func (c *Client) chatAttempt(request *http.Request, completion *chatResponse) ([]byte, http.Header, error) {
	response, err := c.HTTPClient.Do(request)
	if err != nil {
		return nil, nil, err
	}
	defer response.Body.Close()
	status := response.StatusCode
	if status < 200 || status >= 300 || completion != nil && status != http.StatusOK {
		body, _ := io.ReadAll(response.Body)
		return nil, response.Header, &HTTPError{Status: response.Status, StatusCode: status, Body: string(body)}
	}
	if completion != nil && c.Stream {
		*completion, err = decodeChatStream(response.Body)
		return nil, response.Header, err
	}
	body, err := io.ReadAll(response.Body)
	return body, response.Header, err
}

var retrySeconds = regexp.MustCompile(`^\d+(?:\.\d+)?$`)

func chatRetryDelay(value string, retries int) time.Duration {
	value = strings.TrimSpace(value)
	if retrySeconds.MatchString(value) {
		seconds, _ := strconv.ParseFloat(value, 64)
		// Compare before converting to Duration so an oversized hint can't wrap.
		if seconds > maxChatDelay.Seconds() {
			return maxChatDelay + 1
		}
		if seconds > 0 {
			return max(time.Nanosecond, time.Duration(seconds*float64(time.Second)))
		}
	} else if date, err := http.ParseTime(value); err == nil {
		if delay := time.Until(date); delay > 0 {
			return delay
		}
	}
	base := 500 * time.Millisecond << retries
	return min(maxChatDelay, base-base/10+rand.N(base/5))
}

func retryableChatError(err error) bool {
	var upstream *HTTPError
	if errors.As(err, &upstream) {
		status := upstream.StatusCode
		if status == http.StatusNoContent {
			return true
		}
		return (status == http.StatusTooManyRequests || status >= 500 && status < 600) && !permanentChatError(upstream.Body)
	}
	if errors.Is(err, context.Canceled) {
		return false
	}
	// http.Client wraps transport failures (and permanent URL errors) alike.
	var requestErr *url.Error
	if errors.As(err, &requestErr) {
		err = requestErr.Err
	}
	// net/http supports errors.As into http2.StreamError, also when a
	// response read or SSE decoder wraps a reset after partial output.
	var stream http2.StreamError
	if errors.As(err, &stream) {
		return stream.Code == http2.ErrCodeInternal
	}
	// A dial failure can wrap a permanent address/configuration error.
	var addr *net.AddrError
	var invalid net.InvalidAddrError
	var unknown net.UnknownNetworkError
	var dns *net.DNSError
	if errors.As(err, &addr) || errors.As(err, &invalid) || errors.As(err, &unknown) || errors.As(err, &dns) && dns.IsNotFound {
		return false
	}
	var network net.Error
	var op *net.OpError
	return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.EPIPE) ||
		errors.As(err, &network) && network.Timeout() || errors.As(err, &op)
}

// Only explicit provider diagnostics override a transient HTTP status. A bare
// 429 or an HTML gateway error doesn't need to be valid provider JSON.
var permanentChatFailure = regexp.MustCompile(`(?i)\b(?:` +
	`authentication_error|permission_error|invalid[ _-]api[ _-]key|invalid_request_error|unauthenticated|permission_denied|invalid_argument|` +
	`insufficient[ _-]+(?:quota|balance|credits?)|(?:account|total|billing)[ _-]+quota[ _-]+(?:exceeded|exhausted|reached)|` +
	`(?:balance|credits?)[ _-]+(?:exhausted|depleted)|out[ _-]+of[ _-]+(?:credits?|budget)|` +
	`context[ _-](?:length|window)[ _-](?:exceed(?:ed|s)?|overflow(?:ed)?|limit[ _-]exceeded)|` +
	`max(?:imum)? (?:allowed |supported )?context (?:length|window)|` +
	`(?:input|prompt|request|messages?) (?:is |are )?too (?:long|large) for (?:this |the )?(?:model|context)|` +
	`(?:input|prompt|request|messages?)\b.{0,40}\b(?:exceed(?:s|ed)?|overflows?|is larger than)\b.{0,40}\bcontext` +
	`)\b`)

// Some providers call both account limits and per-minute throttling a
// "quota". An explicit rate limit only overrides ambiguous quota wording.
var quotaLimit = regexp.MustCompile(`(?i)\b(?:` +
	`(?:quota|usage[ _-]+limit)[ _-]+(?:exceeded|exhausted|reached)|` +
	`exceed(?:ed|s)?[ _-]+(?:(?:your|the)[ _-]+)?(?:current[ _-]+)?quota)\b`)
var shortRateLimit = regexp.MustCompile(`(?i)\b(?:rate[ _-]limit(?:[ _-](?:error|exceeded))?|too_many_requests|` +
	`(?:per[ _-]+|/)(?:second|minute|sec|min)s?|rpm|tpm|rps|tps)\b`)

func permanentChatError(body string) bool {
	var detail map[string]any
	if json.Unmarshal([]byte(body), &detail) != nil {
		return false
	}
	if nested, ok := detail["error"].(map[string]any); ok {
		detail = nested
	}
	var quota, rateLimit bool
	for _, field := range []string{"type", "code", "status", "message", "error"} {
		text, _ := detail[field].(string)
		if permanentChatFailure.MatchString(text) {
			return true
		}
		quota = quota || quotaLimit.MatchString(text)
		rateLimit = rateLimit || shortRateLimit.MatchString(text)
	}
	return quota && !rateLimit
}
