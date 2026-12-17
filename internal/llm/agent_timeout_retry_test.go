package llm

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"testing"
	"testing/synctest"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/provider/llm/openai"
)

func TestDialogueTimeoutRetryActivation(t *testing.T) {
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
			if got := provider.lastRequest.RetryPreHeaderTimeout; got != tc.want {
				t.Errorf("RetryPreHeaderTimeout = %v, want %v", got, tc.want)
			}
		})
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
