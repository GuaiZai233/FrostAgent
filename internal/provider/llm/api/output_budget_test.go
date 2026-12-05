package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/GuaiZai233/FrostAgent/internal/core"
)

func TestChatCompletionBoundedOutputOnWire(t *testing.T) {
	for _, tc := range []struct {
		format Format
		key    string
	}{{Legacy, "max_tokens"}, {Custom, "max_tokens"}, {ChatCompletions, "max_tokens"}} {
		t.Run(string(tc.format), func(t *testing.T) {
			for _, bounded := range []bool{false, true} {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					var body map[string]any
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
						t.Error(err)
					}
					for _, key := range []string{"max_tokens", "max_completion_tokens"} {
						value, present := body[key]
						if present != (bounded && key == tc.key) || present && value != float64(16) {
							t.Errorf("bounded=%v format=%s %s=%v", bounded, tc.format, key, value)
						}
					}
					fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":"ok"}}]}`)
				}))
				_, err := NewClient(srv.URL, "", tc.format, 0).Chat(context.Background(), core.ChatRequest{Model: "fixture", MaxTokens: 16, BoundedOutput: bounded})
				srv.Close()
				if err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

func TestBoundedResponsesDoesNotAcceptOtherIncompleteReasons(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"status":"incomplete","incomplete_details":{"reason":"content_filter"},"usage":{"input_tokens":3,"output_tokens":2}}`)
	}))
	defer srv.Close()
	if resp, err := NewClient(srv.URL, "", Responses, 0).Chat(context.Background(), core.ChatRequest{BoundedOutput: true, Model: "fixture"}); err == nil || resp != nil {
		t.Fatalf("resp=%+v err=%v", resp, err)
	}
}
