//go:build plugins

package agentts

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/modelservice"
	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
	"github.com/GuaiZai233/FrostAgent/internal/pluginpoc"
)

func TestScheduledAction(t *testing.T) {
	for _, tc := range []struct {
		wire  string
		valid bool
	}{
		{`{"output":"forecast"}`, true},
		{`{"silent":true}`, true},
		{`{"query":[{"ID":"a","Function":{"Name":"forecast","Arguments":"{}"}}],"state":{"step":1}}`, true},
		{`null`, false}, {`[]`, false}, {`{}`, false}, {`{"output":null}`, false},
		{`{"output":"forecast","usage":1}`, false}, {`{"output":"x","model":"other"}`, false},
		{`{"silent":false}`, false}, {`{"silent":true,"output":"partial"}`, false},
		{`{"query":[{}]}`, false}, {`{"query":[],"state":null}`, false},
		{`{"query":[{"ID":"x","Function":{"Name":"q","Authorized":true}}],"state":null}`, false},
		{`{"query":[{}],"state":{},"silent":true}`, false},
	} {
		var value any
		if err := json.Unmarshal([]byte(tc.wire), &value); err != nil {
			t.Fatal(err)
		}
		if _, err := decodeAction(value); (err == nil) != tc.valid {
			t.Errorf("action %s: %v", tc.wire, err)
		}
	}
}

func TestScheduledBindingRejectsForeignRun(t *testing.T) {
	activate := func() (*pluginlife.Manager, *pluginlife.Run) {
		graph := pluginlife.New(t.Context(), nil)
		t.Cleanup(func() { _ = graph.Close() })
		var active atomic.Pointer[pluginlife.Run]
		err := graph.Register(t.Context(), pluginlife.Definition{
			ID: "same-agent", Version: "test", Source: pluginlife.Native,
			Activate: func(_ context.Context, r *pluginlife.Run) error { active.Store(r); return nil },
		}, true)
		if err != nil || active.Load() == nil {
			t.Fatalf("register: %v", err)
		}
		return graph, active.Load()
	}
	graph, owner := activate()
	_, other := activate()
	if owner.Generation != other.Generation || owner.ID() != other.ID() {
		t.Fatal("need identical generation counters")
	}
	call, cancel := context.WithCancel(t.Context())
	defer cancel()
	original := &turn{run: owner, live: func() error {
		if !owner.Active() {
			return pluginlife.ErrRetired
		}
		return call.Err()
	}}
	ctx := context.WithValue(t.Context(), turnKey{}, original)
	if client, err := BindDependency(ctx, owner, modelservice.Name); err != nil || client != original {
		t.Fatalf("own call: %v", err)
	}
	deny := func(ctx context.Context, run *pluginlife.Run) {
		t.Helper()
		if c, err := BindDependency(ctx, run, modelservice.Name); c != nil || !errors.Is(err, pluginpoc.ErrDenied) {
			t.Fatalf("accepted foreign turn: %v", err)
		}
	}
	deny(t.Context(), owner)
	deny(ctx, other)
	canceled, stop := context.WithCancel(ctx)
	stop()
	deny(canceled, owner)
	if err := graph.Disable(owner.ID()); err != nil {
		t.Fatal(err)
	}
	deny(ctx, owner)
}

func TestScheduledPrivateToolContinuation(t *testing.T) {
	base := []core.ChatMessage{{Role: core.RoleSystem, Content: "forecast"}, {Role: core.RoleUser, Content: "weather"}}
	calls := []core.ToolCall{{ID: "same", Type: "function", Function: core.ToolCallFunction{Name: "forecast", Arguments: "{}"}}}
	result := core.ChatMessage{Role: core.RoleTool, ToolCallID: "same", Content: "rain"}
	signed := func(value string) *core.ChatResponse {
		return &core.ChatResponse{Message: core.ChatMessage{Role: core.RoleAssistant, Content: "", ToolCalls: slices.Clone(calls),
			ProviderState: &core.ProviderState{Content: json.RawMessage(value)}}}
	}
	one, two := signed(`"private-one"`), signed(`"private-two"`)
	client := turn{called: true}
	client.prepareMessages(base)
	first := client.publicResponse(one)
	if first.Message.ProviderState != nil || one.Message.ProviderState == nil {
		t.Fatal("private state exposed or erased")
	}
	client.reviewedQuery(calls, []string{"rain"})
	transcript := append(slices.Clone(base), first.Message, result)
	for _, change := range []string{"prompt", "text", "arguments", "call ID", "result", "duplicate", "different query", "other task"} {
		t.Run(change, func(t *testing.T) {
			other := client
			messages := slices.Clone(transcript)
			messages[2].ToolCalls = slices.Clone(calls)
			switch change {
			case "prompt":
				messages[0].Content = "other"
			case "text":
				messages[2].Content = "edited"
			case "arguments":
				messages[2].ToolCalls[0].Function.Arguments = `{"day":"tomorrow"}`
			case "call ID":
				messages[2].ToolCalls[0].ID = "other"
			case "result":
				messages[3].Content = "sun"
			case "duplicate":
				messages = append(messages, messages[2:]...)
			case "different query":
				other = turn{called: true}
				other.prepareMessages(base)
				other.publicResponse(one)
				other.reviewedQuery([]core.ToolCall{{ID: "other"}}, []string{"rain"})
			case "other task":
				other = turn{}
			}
			other.prepareMessages(messages)
			for _, m := range messages {
				if m.ProviderState != nil {
					t.Fatal("reused private state")
				}
			}
		})
	}
	// A temporary warning can come and go. Repeating a public call ID in a
	// later batch must not swap the two distinct native signatures.
	client.warning = "temporary"
	warned := slices.Insert(slices.Clone(transcript), 1, core.ChatMessage{Role: core.RoleSystem, Content: client.warning})
	client.prepareMessages(warned)
	if warned[1].Content != client.warning || warned[3].ProviderState != one.Message.ProviderState {
		t.Fatal("warning displaced tool continuation")
	}
	second := client.publicResponse(two)
	client.reviewedQuery(calls, []string{"rain"})
	client.warning = ""
	messages := append(transcript, second.Message, result)
	client.prepareMessages(messages)
	if messages[2].ProviderState != one.Message.ProviderState || messages[4].ProviderState != two.Message.ProviderState {
		t.Fatal("native states did not follow their original positions")
	}
}

func TestScheduledModelRejectsGuestAuthority(t *testing.T) {
	for _, raw := range []string{
		`{"workload":"vision","request":{}}`,
		`{"workload":"dialogue","request":{"UsageModule":"other"}}`,
		`{"workload":"dialogue","request":{"Model":"other"}}`,
		`{"workload":"dialogue","request":{"TraceID":"private"}}`,
		`{"workload":"dialogue","request":{"Route":{"GroupID":"other"}}}`,
		`{"workload":"dialogue","request":{"Messages":[{"provider_state":{}}]}}`,
		`{"workload":"dialogue","request":{"Endpoint":"untrusted"}}`,
		`{"workload":"dialogue","request":{"Tools":[{"Name":"unlisted"}]}}`,
		`{"workload":"dialogue","request":{"Tools":[{"Name":"forecast"},{"Name":"forecast"}]}}`,
	} {
		var value any
		if err := json.Unmarshal([]byte(raw), &value); err != nil {
			t.Fatal(err)
		}
		client := turn{snapshot: &modelservice.Snapshot{}, live: func() error { return nil }, tools: map[string]core.Tool{"forecast": {Name: "forecast"}}}
		if _, err := client.Call(t.Context(), "chat", value); !errors.Is(err, pluginpoc.ErrInvalid) || client.called {
			t.Errorf("accepted %s: %v", raw, err)
		}
	}
}
