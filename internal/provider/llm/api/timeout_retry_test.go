package api

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/provider/llm/openai"
	"golang.org/x/net/http2"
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
		{name: "exhausted", format: ChatCompletions, optIn: true, attempts: 6},
		{name: "opt out", format: ChatCompletions, attempts: 1},
		{name: "deadline before headers", format: ChatCompletions, optIn: true, parentTime: 500 * time.Millisecond, attempts: 1},
		{name: "deadline during backoff", format: ChatCompletions, optIn: true, parentTime: 1250 * time.Millisecond, attempts: 1},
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
					RetryDialogue: tc.optIn,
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
					base := (500 * time.Millisecond) << (i - 1)
					if got := starts[i].Sub(starts[i-1]) - attemptTimeout; got < base-base/10 || got > base+base/10 {
						t.Errorf("backoff before attempt %d = %v, want %v +/-10%%", i+1, got, base)
					}
				}
			})
		})
	}
}

func TestChatRetryHTTPFailures(t *testing.T) {
	for _, tc := range []struct {
		name        string
		status      int
		body, after string
		want        time.Duration // negative for local backoff, zero for no retry
	}{
		{"rate limit", 429, `{"error":{"type":"rate_limit_error"}}`, "0.125", 125 * time.Millisecond},
		{"HTML gateway", 502, "<html>bad gateway</html>", "10", 10 * time.Second},
		{"empty error", 500, "", "", -1},
		{"overloaded", 529, `{"error":{"type":"overloaded_error"}}`, "0", -1},
		{"bad hint", 504, "timeout", "3e1", -1},
		{"date", 503, "busy", "future", 3 * time.Second},
		{"date too late", 503, "busy", "late", 0},
		{"past", 503, "busy", "past", -1},
		{"over cap", 429, "slow down", "10.001", 0},
		{"huge seconds", 503, "slow down", "1000000000000000000", 0},
		{"quota", 429, `{"error":{"code":"insufficient_quota","message":"Quota exceeded for requests per minute."}}`, "2", 0},
		{"rate limit code", 429, `{"error":{"code":"rate_limit_exceeded","message":"Quota exceeded."}}`, "2", 2 * time.Second},
		{"account exhausted", 429, `{"error":{"type":"rate_limit_error","message":"Insufficient balance."}}`, "2", 0},
		{"total quota exhausted", 429, `{"error":{"code":"rate_limit_exceeded","message":"Total quota exhausted."}}`, "2", 0},
		{"quota message", 429, `{"error":{"message":"You exceeded your current quota."}}`, "", 0},
		{"balance", 500, `{"message":"Insufficient Balance"}`, "", 0},
		{"auth", 503, `{"error":{"type":"authentication_error"}}`, "", 0},
		{"permission", 503, `{"error":{"status":"PERMISSION_DENIED","code":403}}`, "", 0},
		{"request", 500, `{"error":{"type":"invalid_request_error"}}`, "", 0},
		{"context", 500, `{"error":{"code":"context_length_exceeded"}}`, "", 0},
		{"bad request", 400, "retry?", "1", 0},
		{"unauthorized", 401, "secret", "", 0},
		{"non-server", 600, "unsupported", "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, format := range []Format{ChatCompletions, Anthropic} {
				synctest.Test(t, func(t *testing.T) {
					client := NewClient("https://upstream.invalid", "", format, 0)
					attempts := 0
					started := time.Now()
					client.HTTPClient.Transport = timeoutTestTransport(func(request *http.Request) (*http.Response, error) {
						attempts++
						after := tc.after
						if d, ok := map[string]time.Duration{"future": 3 * time.Second, "late": 11 * time.Second, "past": -time.Second}[after]; ok {
							after = started.Add(d).UTC().Format(http.TimeFormat)
						}
						if attempts == 1 {
							return &http.Response{StatusCode: tc.status, Header: http.Header{"Retry-After": {after}}, Body: io.NopCloser(strings.NewReader(tc.body))}, nil
						}
						return &http.Response{StatusCode: 403, Body: io.NopCloser(strings.NewReader("last failure"))}, nil
					})
					_, err := client.Chat(context.Background(), core.ChatRequest{Model: "test-model", RetryDialogue: true})
					var status *openai.HTTPError
					if !errors.As(err, &status) {
						t.Fatalf("%s: expected HTTP error, got %v", format, err)
					}
					if tc.want == 0 {
						if attempts != 1 || status.StatusCode != tc.status || status.Body != tc.body {
							t.Fatalf("%s: %d attempts, got %#v", format, attempts, status)
						}
						return
					}
					if attempts != 2 || status.StatusCode != 403 || status.Body != "last failure" {
						t.Fatalf("%s: %d attempts, got %#v", format, attempts, status)
					}
					elapsed := time.Since(started)
					if tc.want > 0 && elapsed != tc.want || tc.want < 0 && (elapsed < 450*time.Millisecond || elapsed > 550*time.Millisecond) {
						t.Fatalf("%s delay=%v want=%v", format, elapsed, tc.want)
					}
				})
			}
		})
	}
}

func TestChatRetryStopsOnCancellationOrPermanentFailure(t *testing.T) {
	for _, tc := range []struct {
		name     string
		failure  error
		deadline time.Duration
		attempts int
	}{
		{"already canceled", nil, -1, 0},
		{"deadline during Retry-After", nil, time.Second, 1},
		{"permanent transport error", errors.New("synthetic configuration error"), 0, 1},
		{"unknown host", &net.DNSError{IsNotFound: true}, 0, 1},
		{"invalid port", &net.OpError{Op: "dial", Err: &net.AddrError{Err: "invalid port", Addr: "65536"}}, 0, 1},
		{"invalid network", &net.OpError{Op: "dial", Err: net.UnknownNetworkError("invalid")}, 0, 1},
		{"stream protocol error", http2.StreamError{StreamID: 1, Code: http2.ErrCodeProtocol}, 0, 1},
		{"stream canceled", http2.StreamError{StreamID: 1, Code: http2.ErrCodeCancel}, 0, 1},
		{"canceled transport", context.Canceled, 0, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := context.Background()
				if tc.deadline != 0 {
					var cancel context.CancelFunc
					ctx, cancel = context.WithTimeout(ctx, tc.deadline)
					defer cancel()
				}
				client := NewClient("https://upstream.invalid", "", ChatCompletions, 0)
				attempts := 0
				client.HTTPClient.Transport = timeoutTestTransport(func(*http.Request) (*http.Response, error) {
					attempts++
					if tc.failure != nil {
						return nil, tc.failure
					}
					return &http.Response{StatusCode: 429, Header: http.Header{"Retry-After": {"10"}}, Body: http.NoBody}, nil
				})
				started := time.Now()
				_, err := client.Chat(ctx, core.ChatRequest{Model: "test-model", RetryDialogue: true})
				want := tc.failure
				if tc.deadline != 0 {
					want = context.DeadlineExceeded
				}
				if !errors.Is(err, want) || attempts != tc.attempts || time.Since(started) != max(tc.deadline, 0) {
					t.Fatalf("attempts=%d elapsed=%v err=%v", attempts, time.Since(started), err)
				}
			})
		})
	}
}

func TestChatRetryShortQuotaWindow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := NewClient("https://upstream.invalid", "", ChatCompletions, 0)
		attempts := 0
		client.HTTPClient.Transport = timeoutTestTransport(func(*http.Request) (*http.Response, error) {
			attempts++
			if attempts == 1 {
				body := `{"error":{"message":"Quota exceeded for requests per minute. Please retry in 2s."}}`
				return &http.Response{StatusCode: 429, Header: http.Header{"Retry-After": {"2"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
			}
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"choices":[{"message":{"role":"assistant","content":"done"}}]}`))}, nil
		})
		started := time.Now()
		result, err := client.Chat(context.Background(), core.ChatRequest{Model: "test-model", RetryDialogue: true})
		if err != nil || attempts != 2 || time.Since(started) != 2*time.Second || result.Message.Content != "done" {
			t.Fatalf("attempts=%d elapsed=%v result=%+v err=%v", attempts, time.Since(started), result, err)
		}
	})
}

func TestChatRetryHTTP2Reset(t *testing.T) {
	for _, tc := range []struct {
		name              string
		stream            bool
		partial, complete string
	}{
		{"json", false, `{"choices":[{"message":{"content":"partial`, `{"choices":[{"message":{"role":"assistant","content":"done"}}],"usage":{"total_tokens":42}}`},
		{"sse", true, `data: {"choices":[{"delta":{"content":"partial"}}],"usage":{"total_tokens":1}}` + "\n\n", `data: {"choices":[{"delta":{"content":"done"},"finish_reason":"stop"}],"usage":{"total_tokens":42}}` + "\n\ndata: [DONE]\n\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var attempts atomic.Int32
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.ProtoMajor != 2 {
					t.Errorf("got %s, want HTTP/2", r.Proto)
				}
				if attempts.Add(1) == 1 {
					w.Header().Set("Retry-After", "0.001")
					io.WriteString(w, tc.partial)
					w.(http.Flusher).Flush()
					panic(http.ErrAbortHandler)
				}
				io.WriteString(w, tc.complete)
			}))
			server.EnableHTTP2 = true
			server.StartTLS()
			defer server.Close()
			client := NewClient(server.URL, "", ChatCompletions, 0)
			client.HTTPClient = server.Client()
			client.Stream = tc.stream
			observed := 0
			client.ObserveUsage = func(u *core.Usage) {
				observed++
				if u == nil || u.TotalTokens != 42 {
					t.Errorf("unexpected usage: %+v", u)
				}
			}
			result, err := client.Chat(context.Background(), core.ChatRequest{Model: "test-model", RetryDialogue: true})
			if err != nil || attempts.Load() != 2 || observed != 1 || result.Message.Content != "done" {
				t.Fatalf("attempts=%d observed=%d result=%+v err=%v", attempts.Load(), observed, result, err)
			}
		})
	}
}

func TestChatRetrySharedBudget(t *testing.T) {
	for _, format := range []Format{ChatCompletions, Anthropic} {
		synctest.Test(t, func(t *testing.T) {
			client := NewClient("https://upstream.invalid", "", format, 0)
			attempts := 0
			client.ObserveUsage = func(*core.Usage) { t.Fatal("failed attempt recorded usage") }
			client.HTTPClient.Transport = timeoutTestTransport(func(request *http.Request) (*http.Response, error) {
				attempts++
				switch attempts {
				case 1:
					if format == Anthropic {
						return nil, &net.OpError{Op: "dial", Err: syscall.ECONNREFUSED}
					}
					return nil, &net.OpError{Op: "read", Err: syscall.ECONNRESET}
				case 2:
					return &http.Response{StatusCode: 429, Body: http.NoBody}, nil
				case 3:
					return &http.Response{StatusCode: 200, Body: io.NopCloser(iotest.ErrReader(os.ErrDeadlineExceeded))}, nil
				case 4:
					return &http.Response{StatusCode: 200, Body: http.NoBody}, nil
				case 5:
					return nil, io.ErrUnexpectedEOF
				default:
					return &http.Response{StatusCode: 503, Body: io.NopCloser(strings.NewReader("last"))}, nil
				}
			})
			_, err := client.Chat(context.Background(), core.ChatRequest{Model: "test-model", RetryDialogue: true})
			var status *openai.HTTPError
			if attempts != 6 || !errors.As(err, &status) || status.StatusCode != 503 || status.Body != "last" {
				t.Fatalf("%s: %d attempts, got %v", format, attempts, err)
			}
		})
	}
}

func TestChatRetryDoesNotReplayCompletedResponses(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		success    bool
	}{
		{"malformed JSON", `{`, false},
		{"silent fallback", `{"choices":[]}`, true},
		{"invalid tool arguments", `{"choices":[{"message":{"role":"assistant","tool_calls":[{"function":{"name":"lookup","arguments":"{"}}]}}]}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				client := NewClient("https://upstream.invalid", "", ChatCompletions, 0)
				attempts := 0
				client.HTTPClient.Transport = timeoutTestTransport(func(*http.Request) (*http.Response, error) {
					attempts++
					return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(tc.body))}, nil
				})
				_, err := client.Chat(context.Background(), core.ChatRequest{Model: "test-model", RetryDialogue: true, Tools: []core.Tool{{Name: "stay_silent"}}})
				if attempts != 1 || (err == nil) != tc.success {
					t.Fatalf("attempts=%d err=%v", attempts, err)
				}
			})
		})
	}
}

func TestChatRetryStreamDiscardsPartialAttempt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := NewClient("https://upstream.invalid", "", ChatCompletions, 0)
		client.Stream = true
		attempts, observed := 0, 0
		client.ObserveUsage = func(*core.Usage) { observed++ }
		client.HTTPClient.Transport = timeoutTestTransport(func(*http.Request) (*http.Response, error) {
			attempts++
			body := `data: {"choices":[{"delta":{"content":"done"},"finish_reason":"stop"}]}` + "\n\ndata: [DONE]\n\n"
			if attempts == 1 {
				body = `data: {"choices":[{"delta":{"content":"partial","tool_calls":[{"index":0,"id":"discard"}]}}]}` + "\n\n"
			}
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
		})
		result, err := client.Chat(context.Background(), core.ChatRequest{Model: "test-model", RetryDialogue: true})
		if err != nil || attempts != 2 || observed != 1 || result.Message.Content != "done" || len(result.Message.ToolCalls) != 0 {
			t.Fatalf("attempts=%d observed=%d result=%+v err=%v", attempts, observed, result, err)
		}
	})
}
