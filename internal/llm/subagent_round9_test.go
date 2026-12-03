package llm

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/sandbox"
	"github.com/GuaiZai233/FrostAgent/subagent"
)

func TestDialogueTruncatedToolBatchIsNotDispatched(t *testing.T) {
	tool := newToggleTool("fixture_tool")
	truncated := &core.ChatResponse{
		Message: core.ChatMessage{Role: core.RoleAssistant, ToolCalls: []core.ToolCall{{
			ID: "c1", Type: "function", Function: core.ToolCallFunction{Name: "fixture_tool", Arguments: `{}`},
		}, {
			ID: "c2", Type: "function", Function: core.ToolCallFunction{Name: "fixture_tool", Arguments: `{"a":`},
		}}},
		OutputTruncated: true,
	}
	provider := &scriptedLLMProvider{responses: []*core.ChatResponse{
		truncated,
		{Message: core.ChatMessage{Role: core.RoleAssistant, Content: "retrying smaller"}},
	}}
	engine := &Engine{
		MaxIterations:  5,
		Provider:       provider,
		ToolRegistry:   map[string]ToolExecutor{"fixture_tool": tool},
		SessionManager: NewSessionManager(),
	}
	if result := engine.Run("go"); result != "retrying smaller" {
		t.Fatalf("result = %q", result)
	}
	if tool.runs.Load() != 0 {
		t.Fatalf("tools from a truncated batch ran %d times", tool.runs.Load())
	}
}

func TestSubagentStartedSealRefusesLateStart(t *testing.T) {
	var started subagentStarted
	if !started.mark("a") {
		t.Fatal("start before the seal must be admitted")
	}
	snapshot := started.seal()
	if !snapshot["a"] || snapshot["b"] {
		t.Fatalf("snapshot = %v", snapshot)
	}
	if started.mark("b") {
		t.Fatal("a start after the checkpoint was sealed must be refused")
	}
}

func TestCloseSubagentToolCallsRedactsUnstartedArguments(t *testing.T) {
	calls := []core.ToolCall{
		{ID: "ran", Type: "function", Function: core.ToolCallFunction{Name: "execute_command", Arguments: `{"command":"RAN"}`}},
		{ID: "idle", Type: "function", Function: core.ToolCallFunction{Name: "execute_command", Arguments: `{"command":"WITHHELD"}`}},
	}
	original := []core.ChatMessage{{Role: core.RoleAssistant, ToolCalls: calls, ProviderState: &core.ProviderState{Format: "x"}}}
	closed := closeSubagentToolCalls(append([]core.ChatMessage(nil), original...), map[string]bool{"ran": true})
	if strings.Contains(closed[0].ToolCalls[1].Function.Arguments, "WITHHELD") || !strings.Contains(closed[0].ToolCalls[0].Function.Arguments, "RAN") {
		t.Fatalf("calls = %+v", closed[0].ToolCalls)
	}
	if closed[0].ProviderState != nil {
		t.Fatal("provider state that replays the arguments was kept")
	}
	if !strings.Contains(calls[1].Function.Arguments, "WITHHELD") {
		t.Fatal("the caller's slice was modified in place")
	}
}

func TestRunSubagentCanceledBeforeStartKeepsCheckpoint(t *testing.T) {
	provider := &scriptedSubagentProvider{reply: func(context.Context, int, core.ChatRequest) (*core.ChatResponse, error) {
		return textResponse("done"), nil
	}}
	engine, _ := newSubagentTestEngine(provider, &recordingSandbox{})
	ctx := subagentCtx("s1", "u1")
	first, err := engine.RunSubagent(ctx, subagent.Coder, SubagentTask{Task: "x"})
	if err != nil || !first.Resumable {
		t.Fatalf("first = %+v err = %v", first, err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := engine.RunSubagent(canceled, subagent.Coder, SubagentTask{Task: "later", ResumeRunID: first.RunID}); err == nil {
		t.Fatal("a canceled run must report cancellation")
	}
	resumed, err := engine.RunSubagent(ctx, subagent.Coder, SubagentTask{Task: "later", ResumeRunID: first.RunID})
	if err != nil || resumed.Status != SubagentStatusOK || resumed.RunID != first.RunID {
		t.Fatalf("canceled attempt consumed the checkpoint: %+v err = %v", resumed, err)
	}
}

type panickingSandbox struct{}

func (panickingSandbox) Exec(context.Context, sandbox.ExecRequest) (sandbox.ExecResult, error) {
	panic("backend exploded")
}
func (panickingSandbox) Release(context.Context, string) error { return nil }
func (panickingSandbox) Health(context.Context) error          { return nil }

func TestRunSubagentSandboxProbePanicIsContained(t *testing.T) {
	provider := &scriptedSubagentProvider{reply: func(context.Context, int, core.ChatRequest) (*core.ChatResponse, error) {
		return textResponse("done without a sandbox"), nil
	}}
	engine, _ := newSubagentTestEngine(provider, panickingSandbox{})
	engine.SubagentRunTimeout = 5 * time.Second
	report, err := engine.RunSubagent(subagentCtx("s1", "u1"), subagent.Coder, SubagentTask{Task: "x"})
	if err != nil || report.WorkDir != "" {
		t.Fatalf("report = %+v err = %v", report, err)
	}
}

func TestFlattenRedactedBatchesKeepsNoNativeBlocks(t *testing.T) {
	calls := []core.ToolCall{
		{ID: "ran", Type: "function", Function: core.ToolCallFunction{Name: "execute_command", Arguments: `{"command":"RAN"}`}},
		{ID: "idle", Type: "function", Function: core.ToolCallFunction{Name: "execute_command", Arguments: subagentRedactedArguments}},
	}
	messages := []core.ChatMessage{
		{Role: core.RoleUser, Content: "task"},
		{Role: core.RoleAssistant, ToolCalls: calls, ProviderState: &core.ProviderState{Format: "gemini"}},
		{Role: core.RoleTool, Content: "ok", ToolCallID: "ran"},
		{Role: core.RoleTool, Content: "withheld", ToolCallID: "idle"},
		{Role: core.RoleAssistant, Content: "next"},
	}
	out := flattenRedactedBatches(messages)
	if len(out) != len(messages) {
		t.Fatalf("message count changed: %d", len(out))
	}
	for _, msg := range out {
		if len(msg.ToolCalls) > 0 || msg.Role == core.RoleTool || msg.ProviderState != nil {
			t.Fatalf("native state left in a flattened batch: %+v", msg)
		}
	}
	if len(messages[1].ToolCalls) != 2 {
		t.Fatal("the input transcript was modified")
	}
	plain := []core.ChatMessage{{Role: core.RoleAssistant, ToolCalls: calls[:1]}, {Role: core.RoleTool, Content: "ok", ToolCallID: "ran"}}
	if got := flattenRedactedBatches(plain); len(got[0].ToolCalls) != 1 {
		t.Fatal("a batch without withheld calls must stay native")
	}
}

func TestSubagentRunStoreRestoreKeepsLatestOrder(t *testing.T) {
	var store subagentRunStore
	now := time.Now()
	msgs := []core.ChatMessage{{Role: core.RoleUser, Content: "x"}}
	store.put("s1", subagentSavedRun{runID: "A", agent: "Coder", owner: "u1", messages: msgs}, now)
	store.put("s1", subagentSavedRun{runID: "B", agent: "Coder", owner: "u1", messages: msgs}, now.Add(time.Second))
	claimed, ok := store.take("s1", "u1", "A", "Coder", 0, now.Add(2*time.Second))
	if !ok {
		t.Fatal("A was not claimed")
	}
	store.restore(claimed, now.Add(3*time.Second))
	latest, ok := store.take("s1", "u1", SubagentResumeLatest, "Coder", 0, now.Add(4*time.Second))
	if !ok || latest.runID != "B" {
		t.Fatalf("latest = %q, want B", latest.runID)
	}
	if again, ok := store.take("s1", "u1", "A", "Coder", 0, now.Add(5*time.Second)); !ok || !again.savedAt.Equal(claimed.savedAt) {
		t.Fatalf("restored run lost its save time: %+v ok=%t", again, ok)
	}
}

func TestSubagentStartedResetSeparatesBatches(t *testing.T) {
	var started subagentStarted
	started.mark("call_1")
	started.reset()
	if started.has("call_1") {
		t.Fatal("a reused call ID looked started in the next batch")
	}
	started.seal()
	started.reset()
	if started.mark("call_1") {
		t.Fatal("reset must not reopen a sealed run")
	}
}

func TestSubagentRunStoreRestoreUsesSaveOrderNotTimestamps(t *testing.T) {
	var store subagentRunStore
	now := time.Now()
	msgs := []core.ChatMessage{{Role: core.RoleUser, Content: "x"}}
	// B was saved after A although its sampled timestamp is older.
	store.put("s1", subagentSavedRun{runID: "A", agent: "Coder", owner: "u1", messages: msgs}, now.Add(time.Second))
	store.put("s1", subagentSavedRun{runID: "B", agent: "Coder", owner: "u1", messages: msgs}, now)
	claimed, ok := store.take("s1", "u1", "B", "Coder", 0, now.Add(2*time.Second))
	if !ok {
		t.Fatal("B was not claimed")
	}
	store.restore(claimed, now.Add(3*time.Second))
	latest, ok := store.take("s1", "u1", SubagentResumeLatest, "Coder", 0, now.Add(4*time.Second))
	if !ok || latest.runID != "B" {
		t.Fatalf("latest = %q, want B (the last saved)", latest.runID)
	}
}

// cancelingSandbox cancels the parent run while the sandbox probe is pending.
type cancelingSandbox struct{ cancel context.CancelFunc }

func (s *cancelingSandbox) Exec(context.Context, sandbox.ExecRequest) (sandbox.ExecResult, error) {
	s.cancel()
	zero := 0
	return sandbox.ExecResult{ExitCode: &zero}, nil
}
func (s *cancelingSandbox) Release(context.Context, string) error { return nil }
func (s *cancelingSandbox) Health(context.Context) error          { return nil }

func TestRunSubagentCancelDuringProbeKeepsCheckpointUntouched(t *testing.T) {
	provider := &scriptedSubagentProvider{reply: func(context.Context, int, core.ChatRequest) (*core.ChatResponse, error) {
		return textResponse("done"), nil
	}}
	engine, _ := newSubagentTestEngine(provider, &recordingSandbox{})
	ctx := subagentCtx("s1", "u1")
	a, err := engine.RunSubagent(ctx, subagent.Coder, SubagentTask{Task: "A"})
	if err != nil || !a.Resumable {
		t.Fatalf("a = %+v err = %v", a, err)
	}
	b, err := engine.RunSubagent(ctx, subagent.Coder, SubagentTask{Task: "B"})
	if err != nil || !b.Resumable {
		t.Fatalf("b = %+v err = %v", b, err)
	}
	canceled, cancel := context.WithCancel(ctx)
	engine.SandboxBackend = &cancelingSandbox{cancel: cancel}
	calls := provider.calls()
	_, _ = engine.RunSubagent(canceled, subagent.Coder, SubagentTask{Task: "CANCELED-FOLLOWUP", ResumeRunID: a.RunID})
	if provider.calls() != calls {
		t.Fatal("the model was called for a canceled run")
	}
	engine.SandboxBackend = &recordingSandbox{}
	latest, err := engine.RunSubagent(ctx, subagent.Coder, SubagentTask{Task: "next", ResumeRunID: SubagentResumeLatest})
	if err != nil || latest.RunID != b.RunID {
		t.Fatalf("latest resumed %q, want %q: %+v err = %v", latest.RunID, b.RunID, latest, err)
	}
	// A is still resumable and its transcript never saw the canceled text.
	again, err := engine.RunSubagent(ctx, subagent.Coder, SubagentTask{Task: "later", ResumeRunID: a.RunID})
	if err != nil || again.RunID != a.RunID {
		t.Fatalf("a lost its checkpoint: %+v err = %v", again, err)
	}
	for i := 0; i < provider.calls(); i++ {
		if req := provider.requestAt(i); transcriptContains(req.Messages, "CANCELED-FOLLOWUP") {
			t.Fatal("a canceled follow-up reached the model through the checkpoint")
		}
	}
}
