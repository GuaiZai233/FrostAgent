package api

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptrace"
	"os"
	"strings"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/provider/llm/openai"
)

type timeoutTestTransport func(*http.Request) (*http.Response, error)

func (f timeoutTestTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	defer request.Body.Close()
	return f(request)
}

func TestChatRetriesPreHeaderTimeout(t *testing.T) {
	const attemptTimeout = time.Second
	for _, tc := range []struct {
		name       string
		format     Format
		optIn      bool
		reply      string
		parentTime time.Duration
		attempts   int
	}{
		{name: "completions", format: ChatCompletions, optIn: true, reply: `{"choices":[{"message":{"role":"assistant","content":"done"}}]}`, attempts: 2},
		{name: "native", format: Anthropic, optIn: true, reply: `{"type":"message","content":[{"type":"text","text":"done"}]}`, attempts: 2},
		{name: "exhausted", format: ChatCompletions, optIn: true, attempts: 3},
		{name: "opt out", format: ChatCompletions, attempts: 1},
		{name: "deadline before headers", format: ChatCompletions, optIn: true, parentTime: 500 * time.Millisecond, attempts: 1},
		{name: "deadline during backoff", format: ChatCompletions, optIn: true, parentTime: 1500 * time.Millisecond, attempts: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := context.Background()
				if tc.parentTime > 0 {
					var cancel context.CancelFunc
					ctx, cancel = context.WithTimeout(ctx, tc.parentTime)
					defer cancel()
				}
				client := NewClient("https://upstream.invalid", "synthetic-key", tc.format, attemptTimeout)
				var firstPayload string
				var starts []time.Time
				var observations int
				client.ObserveUsage = func(*core.Usage) { observations++ }
				client.HTTPClient.Transport = timeoutTestTransport(func(request *http.Request) (*http.Response, error) {
					starts = append(starts, time.Now())
					payload, err := io.ReadAll(request.Body)
					if err != nil {
						t.Fatal(err)
					}
					if len(starts) == 1 {
						firstPayload = string(payload)
					}
					if !strings.Contains(firstPayload, "synthetic prompt") || string(payload) != firstPayload {
						t.Errorf("unexpected request payload %q", payload)
					}
					if tc.format == Anthropic {
						if request.Header.Get("x-api-key") != "synthetic-key" || request.Header.Get("anthropic-version") == "" {
							t.Error("missing native authentication headers")
						}
					} else if request.Header.Get("Authorization") != "Bearer synthetic-key" {
						t.Error("missing bearer authentication header")
					}
					if tc.reply != "" && len(starts) == 2 {
						return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(tc.reply))}, nil
					}
					<-request.Context().Done()
					return nil, request.Context().Err()
				})

				response, err := client.Chat(ctx, core.ChatRequest{
					Model: "test-model", Messages: []core.ChatMessage{{Role: core.RoleUser, Content: "synthetic prompt"}},
					RetryPreHeaderTimeout: tc.optIn,
				})
				if tc.reply != "" {
					if err != nil || response == nil || response.Message.Content != "done" || observations != 1 {
						t.Fatalf("Chat = %+v, %v, with %d usage observations", response, err, observations)
					}
				} else if !errors.Is(err, context.DeadlineExceeded) || response != nil || observations != 0 {
					t.Fatalf("Chat = %+v, %v, with %d usage observations", response, err, observations)
				}
				if len(starts) != tc.attempts {
					t.Fatalf("HTTP attempts = %d, want %d", len(starts), tc.attempts)
				}
				for i := 1; i < len(starts); i++ {
					want := attemptTimeout + (2*time.Second)<<(i-1)
					if got := starts[i].Sub(starts[i-1]); got < want || got >= want+250*time.Millisecond {
						t.Errorf("interval before attempt %d = %v, want %v plus jitter", i+1, got, want)
					}
				}
			})
		})
	}
}

func TestChatDoesNotRetryOtherFailures(t *testing.T) {
	failure := errors.New("synthetic transport failure")
	for _, tc := range []struct {
		name string
		trip timeoutTestTransport
		want error
	}{
		{"non-timeout", func(*http.Request) (*http.Response, error) { return nil, failure }, failure},
		{"response body timeout", func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(iotest.ErrReader(os.ErrDeadlineExceeded))}, nil
		}, os.ErrDeadlineExceeded},
		{"timeout after first response byte", func(request *http.Request) (*http.Response, error) {
			httptrace.ContextClientTrace(request.Context()).GotFirstResponseByte()
			return nil, os.ErrDeadlineExceeded
		}, os.ErrDeadlineExceeded},
		{"HTTP error", func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusGatewayTimeout, Body: http.NoBody}, nil
		}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				client := NewClient("https://upstream.invalid", "", ChatCompletions, 0)
				attempts := 0
				client.HTTPClient.Transport = timeoutTestTransport(func(request *http.Request) (*http.Response, error) {
					attempts++
					return tc.trip(request)
				})
				_, err := client.Chat(context.Background(), core.ChatRequest{Model: "test-model", RetryPreHeaderTimeout: true})
				if tc.want == nil {
					var status *openai.HTTPError
					if !errors.As(err, &status) || status.StatusCode != http.StatusGatewayTimeout {
						t.Fatalf("expected a gateway timeout status error, got %v", err)
					}
				} else if !errors.Is(err, tc.want) {
					t.Fatalf("Chat error = %v, want %v", err, tc.want)
				}
				if attempts != 1 {
					t.Fatalf("HTTP attempts = %d, want 1", attempts)
				}
			})
		})
	}
}
