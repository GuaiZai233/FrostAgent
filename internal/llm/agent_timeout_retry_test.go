package llm

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/billing"
	"github.com/GuaiZai233/FrostAgent/internal/provider/llm/openai"
)

func TestDialogueRetryActivation(t *testing.T) {
	for _, tc := range []struct {
		name       string
		run        RunContext
		completion bool
		want       bool
	}{
		{name: "dialogue", want: true},
		{name: "direct chat", run: RunContext{Mock: true}, want: true},
		{name: "temporary dialogue", run: RunContext{TempChat: &TempChat{}, IncomingUserMessage: true}, completion: true, want: true},
		{name: "completion wake", completion: true},
		{name: "proactive", run: RunContext{Proactive: true, IncomingUserMessage: true}},
		{name: "awareness", run: RunContext{Proactive: true, Awareness: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.completion {
				session := &SessionContext{}
				tc.run.Turn = session.ReserveSubagentCompletionTurn(context.Background(), "sender:fixture", session.Epoch())
				defer tc.run.Turn.Done()
			}
			provider := &mockTraceProvider{}
			engine := &Engine{Provider: provider, ModelName: "test-model"}
			result := engine.RunMessagesWithContext([]ChatMessage{{Role: "user", Content: "synthetic prompt"}}, tc.run)
			if result.Error != nil {
				t.Fatal(result.Error)
			}
			if got := provider.lastRequest.RetryDialogue; got != tc.want {
				t.Errorf("RetryDialogue = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestDialogueRetryDoesNotRepeatBillingOrTool(t *testing.T) {
	var attempts, reserves, commits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/chat/completions":
			switch attempts.Add(1) {
			case 1:
				w.Header().Set("Retry-After", "0.001")
				w.WriteHeader(http.StatusTooManyRequests)
			case 2:
				io.WriteString(w, `{"choices":[{"message":{"role":"assistant","tool_calls":[{"id":"fixture-call","type":"function","function":{"name":"lookup","arguments":"{}"}}]}}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`)
			case 3:
				w.Header().Set("Retry-After", "0.001")
				w.WriteHeader(http.StatusBadGateway)
			case 4:
				io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"done"}}],"usage":{"prompt_tokens":20,"completion_tokens":5,"total_tokens":25}}`)
			default:
				t.Error("unexpected model attempt")
				http.NotFound(w, r)
			}
		case "/v1/billing/llm/reservations":
			fmt.Fprintf(w, `{"data":{"reservation_id":"hold-%d","decision":"reserved","status":"reserved","balance_minor":5000}}`, reserves.Add(1))
		case "/v1/billing/llm/reservations/hold-1/commit", "/v1/billing/llm/reservations/hold-2/commit":
			fmt.Fprintf(w, `{"data":{"reservation_id":"hold-%d","status":"committed","balance_minor":4900}}`, commits.Add(1))
		case "/v1/balance":
			io.WriteString(w, `{"data":{"balance_minor":4900}}`)
		default:
			t.Errorf("unexpected request %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	tool := newToggleTool("lookup")
	engine := &Engine{
		MaxIterations: 2, ModelName: "test-model", Provider: openai.NewClient(server.URL, ""),
		ToolRegistry:  map[string]ToolExecutor{tool.Name(): tool},
		BillingClient: billing.NewClient(server.URL, "fixture-token", 2*time.Second),
		BillingConfig: billing.Config{Enabled: true, Timeout: 2 * time.Second, MaxOutputTokens: 128, SafetyMultiplier: 1.2},
	}
	state := &BillingRunState{Platform: "fixture", ExternalID: "fixture-user", TaskID: "fixture-turn", BillingActive: true}
	result := engine.RunMessagesWithContext([]ChatMessage{{Role: "user", Content: "hello"}}, RunContext{Billing: state})
	if result.Error != nil || result.Content != "done" || result.Usage.TotalTokens != 40 || attempts.Load() != 4 || reserves.Load() != 2 || commits.Load() != 2 || tool.runs.Load() != 1 {
		t.Fatalf("result=%+v attempts=%d reserves=%d commits=%d tool runs=%d", result, attempts.Load(), reserves.Load(), commits.Load(), tool.runs.Load())
	}
}

type dialogueTimeoutTransport struct {
	attempts int
}

func (t *dialogueTimeoutTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	t.attempts++
	request.Body.Close()
	return nil, fmt.Errorf("synthetic transport: %w", os.ErrDeadlineExceeded)
}

func TestDialogueInterruptCancelsTimeoutBackoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		transport := &dialogueTimeoutTransport{}
		provider := openai.NewClient("https://upstream.invalid", "")
		provider.HTTPClient.Transport = transport
		engine := &Engine{Provider: provider, ModelName: "test-model"}
		session := &SessionContext{}
		turn := session.ReserveSequenceTurn("sender:fixture", false, false)
		defer turn.Done()
		result := make(chan AgentRunResult, 1)
		go func() {
			result <- engine.RunMessagesWithContext([]ChatMessage{{Role: "user", Content: "synthetic prompt"}}, RunContext{Turn: turn})
		}()
		synctest.Wait()
		if transport.attempts != 1 {
			t.Fatalf("HTTP attempts before interruption = %d, want 1", transport.attempts)
		}
		select {
		case outcome := <-result:
			t.Fatalf("dialogue returned before backoff: %+v", outcome)
		default:
		}

		next := session.ReserveSequenceTurn("sender:fixture", true, false)
		defer next.Done()
		if outcome := <-result; !outcome.Silent || !errors.Is(outcome.Error, context.Canceled) {
			t.Fatalf("interrupted dialogue = %+v", outcome)
		}
		time.Sleep(5 * time.Second)
		synctest.Wait()
		if transport.attempts != 1 {
			t.Errorf("HTTP attempts after interruption = %d, want 1", transport.attempts)
		}
	})
}
