package openai

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptrace"
	"sync/atomic"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/logs"
)

// DoChatRequest sends a prepared chat request. Eligible timeouts get a fresh
// HTTP attempt with the same body, headers, and parent context.
func (c *Client) DoChatRequest(request *http.Request, chat core.ChatRequest) (*http.Response, error) {
	if !chat.RetryPreHeaderTimeout || request.GetBody == nil {
		return c.HTTPClient.Do(request)
	}

	// Do can return a nil response after receiving bytes (for example, after
	// following a redirect). Stop retrying once any response bytes arrive.
	var responseStarted atomic.Bool
	ctx := httptrace.WithClientTrace(request.Context(), &httptrace.ClientTrace{
		GotFirstResponseByte: func() { responseStarted.Store(true) },
	})
	attempt := request.WithContext(ctx)
	const maxRetries = 2
	for retries := 0; ; retries++ {
		response, err := c.HTTPClient.Do(attempt)
		if err == nil || response != nil || responseStarted.Load() || retries == maxRetries {
			return response, err
		}
		// Look through Do's *url.Error, whose Timeout method only checks its direct cause.
		var timeout net.Error
		if !errors.As(errors.Unwrap(err), &timeout) || !timeout.Timeout() {
			return nil, err
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		baseDelay := 2 * time.Second << retries
		delay := baseDelay + rand.N(250*time.Millisecond)
		c.log().Warn(logs.HTTP, fmt.Sprintf("Chat request timed out before response headers. Retrying in %v (%d/%d)", delay, retries+1, maxRetries), chat.TraceID)
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
		if responseStarted.Load() {
			return nil, err
		}

		attempt = request.Clone(ctx)
		attempt.Body, err = request.GetBody()
		if err != nil {
			return nil, err
		}
		if err := ctx.Err(); err != nil {
			attempt.Body.Close()
			return nil, err
		}
	}
}
