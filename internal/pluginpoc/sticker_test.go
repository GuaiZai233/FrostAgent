//go:build plugins

package pluginpoc

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/GuaiZai233/FrostAgent/internal/plugins"
)

func TestStickerVMReviewedPackages(t *testing.T) {
	for _, name := range []string{"sticker", "sticker-upgrade"} {
		t.Run(name, func(t *testing.T) {
			data, err := os.ReadFile("../plugins/artifacts/" + name + ".json")
			if err != nil {
				t.Fatal(err)
			}
			pkg, err := plugins.Verify(plugins.Sticker, string(data))
			if err != nil {
				t.Fatal(err)
			}
			grants := pkg.Permissions()
			if _, _, err := OpenVerified(t.Context(), pkg, grants[:len(grants)-1]); !errors.Is(err, ErrDenied) {
				t.Fatal("activation without messages.send", err)
			}
			s, start, err := OpenVerified(t.Context(), pkg, grants)
			if err != nil {
				t.Fatal("start", err)
			}
			defer s.Close()
			var metadata struct {
				Guidance        string `json:"guidance"`
				ResumeSummaries bool   `json:"resumeSummaries"`
			}
			if len(start.Tools) != 2 || start.Tools[0].Name != "send_sticker" || start.Tools[1].Name != "steal_sticker" ||
				!slices.Equal(start.Subscriptions, []string{"policy", "observe", "collected"}) ||
				json.Unmarshal(start.Metadata, &metadata) != nil || metadata.Guidance == "" || !metadata.ResumeSummaries {
				t.Fatal(start, metadata)
			}
			call := func(method, payload string, bridge Bridge) string {
				t.Helper()
				out, err := s.Call(t.Context(), method, payload, bridge)
				if err != nil {
					t.Fatalf("%s: %v", method, err)
				}
				return out
			}
			if !strings.Contains(call("observe", `{"sample":0}`, nil), `"collect":true`) || !strings.Contains(call("observe", `{"sample":0.9}`, nil), `"collect":false`) {
				t.Fatal("probability gate")
			}
			call("policy", `{"event":"bot_turns","activity":"10","mode":"bot_turns"}`, nil)
			if out := call("policy", `{"event":"prepare","activity":"10","mode":"bot_turns"}`, nil); !strings.Contains(out, "还剩 4 个 Bot 对话轮次") {
				t.Fatal(out)
			}
			sent := 0
			bridge := func(_ context.Context, method, payload string) (string, error) {
				switch method {
				case "stickers.read":
					return `{"entries":[{"id":"test","keywords":["开心"],"description":"开心","weight":1}],"more":false}`, nil
				case "messages.send":
					if payload != `{"id":"test"}` {
						t.Error(payload)
					}
					sent++
					return "", nil
				default:
					t.Fatal(method)
					return "", ErrDenied
				}
			}
			for _, confirm := range []bool{true, false} {
				payload, _ := json.Marshal(map[string]any{"name": "send_sticker", "args": `{"query":"开心"}`, "activity": "1", "confirm": confirm})
				out := call("invoke", string(payload), bridge)
				if confirm && (sent != 0 || !strings.Contains(out, `"id":"test"`)) || !confirm && (sent != 1 || out != "") {
					t.Fatal(out, sent)
				}
			}
			call("collected", `{"id":"test","message_id":"fixture","duplicate":false}`, nil)
			if _, err := s.Call(t.Context(), "invoke", "", nil); !errors.Is(err, ErrDenied) {
				t.Fatal("missing bridge", err)
			}
			resources := s.Resources()
			if resources.Calls != 7 || resources.Failures != 0 || resources.Busy || resources.AllocatedBytes != s.vm.rt.Stats().AllocatedBytes {
				t.Fatalf("sticker dispatch snapshot: %+v", resources)
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			if _, err := s.Call(t.Context(), "observe", `{}`, nil); !errors.Is(err, ErrDenied) {
				t.Fatal("retired VM", err)
			}
			if *s.Resources() != *resources {
				t.Fatal("close changed the final dispatch snapshot")
			}
		})
	}
}

func TestStickerVMConfirmationBudget(t *testing.T) {
	for _, version := range []string{"sticker", "sticker-upgrade"} {
		data, err := os.ReadFile("../plugins/artifacts/" + version + ".json")
		if err != nil {
			t.Fatal(err)
		}
		pkg, err := plugins.Verify(plugins.Sticker, string(data))
		if err != nil {
			t.Fatal(err)
		}
		s, _, err := OpenVerified(t.Context(), pkg, pkg.Permissions())
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		for _, tc := range []struct {
			name, description string
			count             int
		}{
			{"chinese", strings.Repeat("笑", 180), 120},
			{"escaped", strings.Repeat("<&>\"\\\n\x01", 1600), 24},
			{"long UTF8", strings.Repeat("好", 1500), 24},
		} {
			t.Run(version+"/"+tc.name, func(t *testing.T) {
				offset := 0
				bridge := func(_ context.Context, method, payload string) (string, error) {
					if method != "stickers.read" {
						t.Error(method)
						return "", ErrDenied
					}
					var q struct {
						Offset int `json:"offset"`
					}
					if json.Unmarshal([]byte(payload), &q) != nil || q.Offset != offset {
						t.Error(payload)
						return "", ErrInvalid
					}
					var entries []any
					for range min(tc.count-offset, 3) {
						entries = append(entries, map[string]any{"id": strings.Repeat("a", 64), "weight": 1, "description": tc.description, "keywords": []string{"开心"}})
						offset++
					}
					page, err := json.Marshal(map[string]any{"entries": entries, "more": offset < tc.count})
					return string(page), err
				}
				out, err := s.Call(t.Context(), "invoke", `{"name":"send_sticker","args":"{\"query\":\"开心\"}","activity":"1","confirm":true}`, bridge)
				if err != nil || len(out) <= 4096 || len(out) > 32768 || !json.Valid([]byte(out)) || !strings.Contains(out, `"truncated":true`) {
					t.Fatalf("%s, offset=%d size=%d err=%v %.120s", version, offset, len(out), err, out)
				}
			})
		}
	}
}
