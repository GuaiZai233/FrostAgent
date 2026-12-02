package api

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/GuaiZai233/FrostAgent/internal/core"
)

func TestNativeFormatsReportOutputTruncation(t *testing.T) {
	for _, tc := range []struct {
		format           Format
		truncated, whole string
	}{
		{Anthropic,
			`{"type":"message","stop_reason":"max_tokens","content":[{"type":"text","text":"part"}]}`,
			`{"type":"message","stop_reason":"end_turn","content":[{"type":"text","text":"part"}]}`},
		{Gemini,
			`{"candidates":[{"content":{"role":"model","parts":[{"text":"part"}]},"finishReason":"MAX_TOKENS"}]}`,
			`{"candidates":[{"content":{"role":"model","parts":[{"text":"part"}]},"finishReason":"STOP"}]}`},
	} {
		for want, body := range map[bool]string{true: tc.truncated, false: tc.whole} {
			t.Run(fmt.Sprintf("%s/%t", tc.format, want), func(t *testing.T) {
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, body) }))
				defer server.Close()
				resp, err := NewClient(server.URL, "", tc.format, 0).Chat(context.Background(), core.ChatRequest{Model: "test-model", MaxTokens: 16})
				if err != nil || resp.Message.Content != "part" || resp.OutputTruncated != want {
					t.Fatalf("resp = %+v err = %v, want truncated %t", resp, err, want)
				}
			})
		}
	}
}

// A Responses reply cut by max_output_tokens fails the call, so it can never
// be mistaken for a complete answer.
func TestResponsesTruncationFailsTheCall(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},"output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"part"}]}]}`)
	}))
	defer server.Close()
	if _, err := NewClient(server.URL, "", Responses, 0).Chat(context.Background(), core.ChatRequest{Model: "test-model"}); err == nil {
		t.Fatal("truncated Responses reply was accepted")
	}
}

func TestChatCompletionsReportsLengthFinish(t *testing.T) {
	for want, reason := range map[bool]string{true: "length", false: "stop"} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprintf(w, `{"choices":[{"message":{"role":"assistant","content":"part"},"finish_reason":%q}]}`, reason)
		}))
		resp, err := NewClient(server.URL, "", ChatCompletions, 0).Chat(context.Background(), core.ChatRequest{Model: "test-model"})
		server.Close()
		if err != nil || resp.OutputTruncated != want {
			t.Fatalf("finish_reason %s: resp = %+v err = %v", reason, resp, err)
		}
	}
}
