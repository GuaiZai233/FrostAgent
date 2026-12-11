package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/llm"
	"github.com/GuaiZai233/FrostAgent/internal/logs"
	"github.com/GuaiZai233/FrostAgent/internal/richimage"
	"github.com/GuaiZai233/FrostAgent/internal/runtimescope"
	"github.com/GuaiZai233/FrostAgent/internal/storage"
	"github.com/GuaiZai233/FrostAgent/internal/toolhistory"
)

// captureProvider drives one send_rich_image call and echoes the tool result
// back as the final answer so tests can assert what the model sees next.
type captureProvider struct {
	args     string
	requests []core.ChatRequest
}

func (p *captureProvider) Chat(_ context.Context, req core.ChatRequest) (*core.ChatResponse, error) {
	p.requests = append(p.requests, req)
	if len(p.requests) == 1 {
		return &core.ChatResponse{Message: core.ChatMessage{Role: core.RoleAssistant, ToolCalls: []core.ToolCall{{
			ID: "call", Type: "function", Function: core.ToolCallFunction{Name: "send_rich_image", Arguments: p.args},
		}}}}, nil
	}
	for _, message := range req.Messages {
		if message.Role == core.RoleTool {
			return &core.ChatResponse{Message: core.ChatMessage{Role: core.RoleAssistant, Content: message.Content}}, nil
		}
	}
	return nil, errors.New("missing tool result")
}

// runRichImageLoop executes one real send_rich_image call through the agent
// loop and returns the model-visible tool result plus the captured traffic.
func runRichImageLoop(t *testing.T, args string) (string, *captureProvider, *logs.Store, *llm.Engine, llm.RunContext) {
	t.Helper()
	ctx := context.Background()
	db, err := storage.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := db.CreateInstance(ctx, storage.InstanceRecord{ID: "fixture-instance", Name: "Fixture", CreatedAt: time.Now()}, 2); err != nil {
		t.Fatal(err)
	}
	store := logs.New("rich-image-boundary", "test", 100)
	provider := &captureProvider{args: args}
	tool := SendRichImageTool(nil)
	e := &llm.Engine{
		Scope:         runtimescope.New(nil, nil, store),
		ToolRegistry:  map[string]llm.ToolExecutor{tool.Name(): tool},
		MaxIterations: 2,
		Provider:      provider,
		ToolHistory:   toolhistory.NewStore(db, "fixture-instance"),
	}
	run := llm.RunContext{
		SessionID:     "boundary-session",
		ActorPlatform: "qq",
		ActorUserID:   "fixture-actor",
		PlatformActionHook: func(context.Context, string) (core.PlatformActionResult, error) {
			return core.PlatformActionResult{}, nil
		},
	}
	result := e.RunMessagesWithContext([]llm.ChatMessage{{Role: "user", Content: "run"}}, run)
	if result.Error != nil {
		t.Fatal(result.Error)
	}
	return result.Content, provider, store, e, run
}

// TestSendRichImageDiagnosticsDisclosureBoundary pins Maintainer decision B:
// complete underlying errors — host paths included — are disclosed verbatim to
// the model provider and to conversation-scoped history readers. The marker
// must survive every model-facing surface and never degrade into a masked
// [FrostAgent 错误] reference.
func TestSendRichImageDiagnosticsDisclosureBoundary(t *testing.T) {
	t.Run("font path diagnostic", func(t *testing.T) {
		const marker = "synthetic-account-marker"
		t.Setenv(richimage.FontEnvKey, filepath.Join(t.TempDir(), marker, "missing-font.otf"))
		content, provider, store, e, run := runRichImageLoop(t, `{"format":"markdown","content":"你好"}`)
		if !strings.Contains(content, marker) || strings.Contains(content, "Ref_ID") || strings.Contains(content, "FrostAgent 错误") {
			t.Fatalf("font diagnostic must reach the model verbatim: %q", content)
		}
		if len(provider.requests) < 2 {
			t.Fatal("missing follow-up provider request")
		}
		if data, err := json.Marshal(provider.requests[1]); err != nil || !strings.Contains(string(data), marker) {
			t.Fatalf("next provider request lost the diagnostic: %v", err)
		}
		found := false
		for _, entry := range store.Snapshot() {
			if entry.Level == logs.ERROR && strings.Contains(entry.Content, marker) {
				found = true
			}
		}
		if !found {
			t.Fatal("diagnostic missing from the owning log store")
		}
		records, err := e.ToolHistory.Export(context.Background())
		if err != nil || len(records) != 1 {
			t.Fatalf("archive missing: %v %v", records, err)
		}
		historyTool := NewToolHistoryTool(e)
		readCtx := llm.WithRunContext(context.Background(), run)
		out, err := historyTool.executeContext(readCtx, fmt.Sprintf(`{"read_target_ref_id":%q}`, records[0].RefID))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(out, marker) {
			t.Fatalf("history reader lost the disclosed diagnostic: %q", out)
		}
	})
	t.Run("invalid width delivers allowed range", func(t *testing.T) {
		want := fmt.Sprintf("width 必须在 %d..%d 之间", richimage.MinWidth, richimage.MaxWidth)
		content, _, _, _, _ := runRichImageLoop(t, `{"format":"markdown","content":"x","width":5}`)
		if !strings.Contains(content, want) || strings.Contains(content, "Ref_ID") || strings.Contains(content, "FrostAgent 错误") {
			t.Fatalf("width diagnostic must deliver the allowed range verbatim: %q", content)
		}
	})
}
