package openai

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/logs"
)

func TestChatScopesDashScopeAudioPrefix(t *testing.T) {
	const bareAudio = "c3ludGhldGljLWF1ZGlv"
	const prefix = "data:;base64,"
	for _, tc := range []struct {
		name, host, model string
		stream            bool
		wantAudio         string
	}{
		{"DashScope streaming Omni", "dashscope.aliyuncs.com", "qwen-omni-turbo", true, prefix + bareAudio},
		{"DashScope international streaming Omni", "dashscope-intl.aliyuncs.com", "qwen3-omni-flash", true, prefix + bareAudio},
		{"DashScope US streaming Omni", "dashscope-us.aliyuncs.com", "qwen2.5-omni-7b", true, prefix + bareAudio},
		{"DashScope Singapore workspace streaming Omni", "llm-synthetic-test.ap-southeast-1.maas.aliyuncs.com", "qwen3.5-omni-plus", true, prefix + bareAudio},
		{"DashScope Beijing workspace streaming Omni", "llm-synthetic-test.cn-beijing.maas.aliyuncs.com", "qwen3.5-omni-plus", true, prefix + bareAudio},
		{"DashScope Virginia workspace streaming Omni", "llm-synthetic-test.us-east-1.maas.aliyuncs.com", "qwen3.5-omni-plus", true, prefix + bareAudio},
		{"DashScope Frankfurt workspace streaming Omni", "llm-synthetic-test.eu-central-1.maas.aliyuncs.com", "qwen3.5-omni-plus", true, prefix + bareAudio},
		{"DashScope Tokyo workspace streaming Omni", "llm-synthetic-test.ap-northeast-1.maas.aliyuncs.com", "qwen3.5-omni-plus", true, prefix + bareAudio},
		{"DashScope Hong Kong workspace streaming Omni", "llm-synthetic-test.cn-hongkong.maas.aliyuncs.com", "qwen3.5-omni-plus", true, prefix + bareAudio},
		{"DashScope non-streaming Omni", "dashscope.aliyuncs.com", "qwen-omni-turbo", false, bareAudio},
		{"DashScope workspace non-streaming Omni", "llm-synthetic-test.ap-southeast-1.maas.aliyuncs.com", "qwen3.5-omni-plus", false, bareAudio},
		{"DashScope other streaming model", "dashscope.aliyuncs.com", "qwen-audio-turbo", true, bareAudio},
		{"other streaming endpoint", "dashscope.aliyuncs.com.example.invalid", "qwen-omni-turbo", true, bareAudio},
		{"workspace suffix lookalike", "llm-synthetic-test.ap-southeast-1.maas.aliyuncs.com.example.invalid", "qwen3.5-omni-plus", true, bareAudio},
		{"extra workspace label", "extra.llm-synthetic-test.ap-southeast-1.maas.aliyuncs.com", "qwen3.5-omni-plus", true, bareAudio},
		{"no workspace label", "ap-southeast-1.maas.aliyuncs.com", "qwen3.5-omni-plus", true, bareAudio},
		{"undocumented workspace region", "llm-synthetic-test.ap-southeast-2.maas.aliyuncs.com", "qwen3.5-omni-plus", true, bareAudio},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var wire struct {
					Messages []struct{ Content []core.ContentPart }
				}
				if err := json.NewDecoder(r.Body).Decode(&wire); err != nil {
					t.Errorf("decode wire request: %v", err)
					return
				}
				parts := wire.Messages[0].Content
				if got := parts[0].InputAudio.Data; got != tc.wantAudio {
					t.Errorf("first audio = %q, want %q", got, tc.wantAudio)
				}
				if got := parts[1].InputAudio.Data; got != prefix+bareAudio {
					t.Errorf("already-prefixed audio changed: %q", got)
				}
				if got := parts[2].VideoURL.URL; got != "data:video/mp4;base64,"+bareAudio {
					t.Errorf("video URL changed: %q", got)
				}
				if tc.stream {
					w.Header().Set("Content-Type", "text/event-stream")
					fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
					return
				}
				fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":"ok"}}]}`)
			}))
			defer server.Close()
			transport := &http.Transport{DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, network, server.Listener.Addr().String())
			}}
			defer transport.CloseIdleConnections()
			client := NewClient("http://"+tc.host+"/compatible-mode/v1", "")
			client.HTTPClient.Transport = transport
			client.Stream = tc.stream
			client.Logger = logs.New("synthetic-instance", "synthetic", 100)
			parts := []core.ContentPart{
				{Type: "input_audio", InputAudio: &core.InputAudio{Data: bareAudio, Format: "mp3"}},
				{Type: "input_audio", InputAudio: &core.InputAudio{Data: prefix + bareAudio, Format: "mp3"}},
				{Type: "video_url", VideoURL: &core.VideoURL{URL: "data:video/mp4;base64," + bareAudio}},
			}
			resp, err := client.Chat(context.Background(), core.ChatRequest{Model: tc.model, Messages: []core.ChatMessage{{Role: core.RoleUser, Content: parts}}})
			if err != nil || resp.Message.Content != "ok" {
				t.Fatalf("Chat returned response=%+v error=%v", resp, err)
			}
			if parts[0].InputAudio.Data != bareAudio {
				t.Fatal("Chat mutated the original audio part")
			}
			for _, entry := range client.Logger.Snapshot() {
				if strings.Contains(entry.Content, bareAudio) {
					t.Fatalf("logged media bytes: %s", entry.Content)
				}
			}
		})
	}
}
