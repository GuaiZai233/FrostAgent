package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/llm"
	"github.com/GuaiZai233/FrostAgent/internal/toolhistory"
)

func TestPinToolResultLoop(t *testing.T) {
	for _, mode := range []string{"private", "group", "restricted", "canceled", "reset", "exhausted"} {
		t.Run(mode, func(t *testing.T) {
			e, run := toolHistoryFixture(t)
			if mode != "group" {
				run.RouteScope.GroupID = ""
				run.SessionID = "private:" + run.ActorUserID
			}
			session := e.SessionManager.GetOrCreate(run.SessionID)
			const excerpt = "订单号：fixture-order"
			source := Tool{name: "fixture_lookup", executeResult: func(context.Context, string) (core.ToolExecutionResult, error) {
				return core.ToolExecutionResult{Content: "not-pinned\n" + excerpt, HistoryModelPrivate: mode == "restricted"}, nil
			}}
			pin := NewPinToolResultToContextTool(e)
			e.ToolRegistry = map[string]llm.ToolExecutor{source.Name(): source, pin.Name(): pin}
			if mode == "exhausted" {
				e.MaxIterations = 2
			}
			var ref string
			calls := 0
			call := func(name, args string) core.ChatMessage {
				return core.ChatMessage{Role: core.RoleAssistant, ToolCalls: []core.ToolCall{{ID: fmt.Sprintf("call-%d", calls), Type: "function", Function: core.ToolCallFunction{Name: name, Arguments: args}}}}
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			run.Context = ctx
			finished := make(chan struct{})
			e.Provider = specificReplyProvider{chat: func(req core.ChatRequest) core.ChatMessage {
				calls++
				if !slices.ContainsFunc(req.Tools, func(tool core.Tool) bool { return tool.Name == pin.Name() }) {
					t.Error("pin tool not offered")
				}
				last, _ := req.Messages[len(req.Messages)-1].Content.(string)
				switch calls {
				case 1:
					return call(source.Name(), `{}`)
				case 2:
					_, suffix, _ := strings.Cut(last, "\n(ref_id: ")
					ref = strings.TrimSuffix(suffix, ")")
					if !toolhistory.ValidRef(ref) {
						t.Errorf("missing source ref: %q", last)
					}
					args, _ := json.Marshal(map[string]string{"ref_id": ref, "excerpt": excerpt})
					return call(pin.Name(), string(args))
				case 3:
					defer close(finished)
					if strings.Contains(last, "已暂存") != (mode != "restricted") {
						t.Errorf("unexpected pin response: %q", last)
					}
					if len(session.Snapshot()) != 0 || len(session.GroupCompactBufferMessages()) != 0 {
						t.Error("pin published before loop finished")
					}
					if mode == "canceled" {
						cancel()
					}
					if mode == "reset" {
						if err := session.ResetSession(nil); err != nil {
							t.Error(err)
						}
					}
				}
				return core.ChatMessage{Role: core.RoleAssistant, Content: "final"}
			}}
			result := e.RunMessagesWithContext([]llm.ChatMessage{{Role: "user", Content: "input"}}, run)
			if mode == "reset" || mode == "canceled" {
				select {
				case <-finished:
				case <-time.After(5 * time.Second):
					t.Fatal("provider did not finish")
				}
			}
			if calls < 2 || (mode != "exhausted" && calls != 3) {
				t.Fatalf("unexpected loop length: %d: %v", calls, result.Error)
			}
			_, history := session.SnapshotPrivateContext(10)
			group := session.SnapshotGroupContext(10, 4000, "").RecentStructuredMessages
			var note string
			switch mode {
			case "private":
				if len(history) != 1 || len(group) != 0 || history[0].ToolHistoryRunID == "" || history[0].Role != "assistant" {
					t.Fatalf("unexpected private context: %+v", history)
				}
				next, _, _ := session.PrepareTurnMessages(nil, "next", "next", nil)
				note = next[0].Content.(string)
			case "group":
				if len(group) != 1 || len(history) != 0 || group[0].ToolHistoryRunID == "" {
					t.Fatalf("unexpected group context: %+v, history: %+v", group, history)
				}
				note = llm.FormatRecentGroupMessagesContext(group)
			default:
				if len(history) != 0 || len(group) != 0 {
					t.Fatalf("rejected loop persisted pin: %+v %+v", history, group)
				}
				if mode == "restricted" {
					scope, _ := llm.ToolHistoryScope(run)
					refs, err := e.ToolHistory.References(t.Context(), scope, run.MemorySource.MessageID)
					if err != nil || len(refs) != 2 {
						t.Fatalf("missing refs: %v %v", refs, err)
					}
					for _, id := range refs {
						r := readFixtureRecord(t, e, run, id)
						if !r.Restricted || r.ArgumentsRaw != "" || strings.Contains(r.ModelResultRaw, excerpt) {
							t.Fatalf("pin leaked private data via history: %+v", r)
						}
					}
				}
				return
			}
			if result.Error != nil || result.Content != "final" || strings.Count(note, excerpt) != 1 || !strings.Contains(note, ref) || !strings.Contains(note, source.Name()) || strings.Contains(note, "not-pinned") {
				t.Fatalf("bad context or reply: %q %+v", note, result)
			}
		})
	}
}
