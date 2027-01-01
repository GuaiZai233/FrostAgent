package llm

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/agentservice"
	"github.com/GuaiZai233/FrostAgent/internal/billing"
	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/sandbox"
	"github.com/GuaiZai233/FrostAgent/internal/security"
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
	claimed, ok := store.take(subagentRunKey{session: "s1", owner: "u1", agent: "Coder"}, "A", now.Add(2*time.Second))
	if !ok {
		t.Fatal("A was not claimed")
	}
	store.restore(claimed, now.Add(3*time.Second))
	latest, ok := store.take(subagentRunKey{session: "s1", owner: "u1", agent: "Coder"}, SubagentResumeLatest, now.Add(4*time.Second))
	if !ok || latest.runID != "B" {
		t.Fatalf("latest = %q, want B", latest.runID)
	}
	if again, ok := store.take(subagentRunKey{session: "s1", owner: "u1", agent: "Coder"}, "A", now.Add(5*time.Second)); !ok || !again.savedAt.Equal(claimed.savedAt) {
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
	claimed, ok := store.take(subagentRunKey{session: "s1", owner: "u1", agent: "Coder"}, "B", now.Add(2*time.Second))
	if !ok {
		t.Fatal("B was not claimed")
	}
	store.restore(claimed, now.Add(3*time.Second))
	latest, ok := store.take(subagentRunKey{session: "s1", owner: "u1", agent: "Coder"}, SubagentResumeLatest, now.Add(4*time.Second))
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

func TestRunSubagentRevocationDuringReservationKeepsResumeCheckpoint(t *testing.T) {
	var engine *Engine
	principal, err := security.NewPrincipal("qq", "u1")
	if err != nil {
		t.Fatal(err)
	}
	var lockOnReserve atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/release") || strings.HasSuffix(r.URL.Path, "/commit") {
			_ = json.NewEncoder(w).Encode(map[string]any{"data": billing.LLMReservationResult{Status: billing.StatusReleased, BalanceMinor: 5000}})
			return
		}
		if lockOnReserve.Load() {
			_ = engine.Security.Lock(principal, "test")
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": billing.LLMReservationResult{ReservationID: "res_r", Decision: billing.DecisionReserved, Status: billing.StatusReserved, BalanceMinor: 4000}})
	}))
	defer server.Close()
	provider := &scriptedSubagentProvider{reply: func(context.Context, int, core.ChatRequest) (*core.ChatResponse, error) {
		return textResponse("done"), nil
	}}
	engine, _ = newSubagentTestEngine(provider, &recordingSandbox{})
	engine.Security = security.NewController(t.TempDir())
	engine.BillingClient = billing.NewClient(server.URL, "test-token", 2*time.Second)
	engine.BillingConfig = billing.Config{Enabled: true, Timeout: 2 * time.Second, MaxOutputTokens: 256, SafetyMultiplier: 1.2}
	ctx := WithRunContext(context.Background(), RunContext{SessionID: "s1", ActorPlatform: "qq", ActorUserID: "u1", Billing: &BillingRunState{ExternalID: "10001", BillingActive: true}})
	first, err := engine.RunSubagent(ctx, subagent.Coder, SubagentTask{Task: "x"})
	if err != nil || !first.Resumable {
		t.Fatalf("first = %+v err = %v", first, err)
	}
	lockOnReserve.Store(true)
	calls := provider.calls()
	denied, err := engine.RunSubagent(ctx, subagent.Coder, SubagentTask{Task: "later", ResumeRunID: first.RunID})
	if err != nil || denied.Status != SubagentStatusFailed || provider.calls() != calls {
		t.Fatalf("denied = %+v err = %v", denied, err)
	}
	lockOnReserve.Store(false)
	if err := engine.Security.Unlock(principal); err != nil {
		t.Fatal(err)
	}
	resumed, err := engine.RunSubagent(ctx, subagent.Coder, SubagentTask{Task: "later", ResumeRunID: first.RunID})
	if err != nil || resumed.Status != SubagentStatusOK || resumed.RunID != first.RunID {
		t.Fatalf("checkpoint was lost: %+v err = %v", resumed, err)
	}
}

func TestProviderAdmissionFencesLateStart(t *testing.T) {
	provider := &scriptedSubagentProvider{reply: func(context.Context, int, core.ChatRequest) (*core.ChatResponse, error) {
		return textResponse("x"), nil
	}}
	admission := &agentservice.ModelAdmission{}
	run := func(a *agentservice.ModelAdmission) error {
		call, err := (&Engine{}).Billing().Prepare(t.Context(), nil, provider, core.ChatRequest{}, "fixture")
		if err != nil {
			t.Fatal(err)
		}
		_, err, _ = call.ChatWithAdmission(nil, a)
		return err
	}
	if admission.Close() {
		t.Fatal("no provider call had started")
	}
	if err := run(admission); err == nil || provider.calls() != 0 {
		t.Fatalf("a late worker invoked the provider after the checkpoint was given back: err = %v calls = %d", err, provider.calls())
	}
	open := &agentservice.ModelAdmission{}
	if err := run(open); err != nil || !open.Close() {
		t.Fatalf("an admitted call must be recorded: err = %v", err)
	}
}

func TestSubagentRunStoreRestoreReportsEviction(t *testing.T) {
	var store subagentRunStore
	now := time.Now()
	msgs := []core.ChatMessage{{Role: core.RoleUser, Content: "x"}}
	for i, id := range []string{"r1", "r2", "r3", "r4"} {
		store.put("s1", subagentSavedRun{runID: id, agent: "Coder", owner: "u1", messages: msgs}, now.Add(time.Duration(i)*time.Second))
	}
	claimed, ok := store.take(subagentRunKey{session: "s1", owner: "u1", agent: "Coder"}, "r1", now.Add(10*time.Second))
	if !ok {
		t.Fatal("r1 was not claimed")
	}
	store.put("s1", subagentSavedRun{runID: "fresh", agent: "Coder", owner: "u1", messages: msgs}, now.Add(11*time.Second))
	if store.restore(claimed, now.Add(12*time.Second)) {
		t.Fatal("restore reported a checkpoint that was evicted as the oldest")
	}
	if _, ok := store.take(subagentRunKey{session: "s1", owner: "u1", agent: "Coder"}, "r1", now.Add(13*time.Second)); ok {
		t.Fatal("the evicted run is still resumable")
	}
	live, ok := store.take(subagentRunKey{session: "s1", owner: "u1", agent: "Coder"}, "r2", now.Add(13*time.Second))
	if !ok {
		t.Fatal("r2 is gone")
	}
	if !store.restore(live, now.Add(14*time.Second)) {
		t.Fatal("restore must report a surviving checkpoint")
	}
}

func TestSubagentRunStoreLatestSkipsAfterUnsavedRun(t *testing.T) {
	var store subagentRunStore
	now := time.Now()
	msgs := []core.ChatMessage{{Role: core.RoleUser, Content: "x"}}
	store.put("s1", subagentSavedRun{runID: "old", agent: "Coder", owner: "u1", messages: msgs}, now)
	store.markUnsaved(subagentRunKey{session: "s1", owner: "u1", agent: "Coder"})
	if _, ok := store.take(subagentRunKey{session: "s1", owner: "u1", agent: "Coder"}, SubagentResumeLatest, now.Add(time.Second)); ok {
		t.Fatal("latest fell back to an older run after a newer one could not be saved")
	}
	if _, ok := store.take(subagentRunKey{session: "s1", owner: "u1", agent: "Coder"}, "old", now.Add(time.Second)); !ok {
		t.Fatal("an explicit run ID must keep working")
	}
	store.put("s1", subagentSavedRun{runID: "new", agent: "Coder", owner: "u1", messages: msgs}, now.Add(2*time.Second))
	if got, ok := store.take(subagentRunKey{session: "s1", owner: "u1", agent: "Coder"}, SubagentResumeLatest, now.Add(3*time.Second)); !ok || got.runID != "new" {
		t.Fatalf("a run saved after the marker must be selectable: %+v ok=%t", got, ok)
	}
}

func TestSubagentCallIDs(t *testing.T) {
	for _, tc := range []struct {
		name      string
		calls     []core.ToolCall
		malformed bool
	}{
		{name: "duplicate", calls: []core.ToolCall{{ID: "a"}, {ID: "b"}, {ID: "a"}}, malformed: true},
		{name: "missing", calls: []core.ToolCall{{ID: "a"}, {}}, malformed: true},
		{name: "blank", calls: []core.ToolCall{{ID: " "}}, malformed: true},
		{name: "valid", calls: []core.ToolCall{{ID: "a"}, {ID: "b"}}},
		{name: "no calls"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := hasMalformedSubagentCallIDs(tc.calls); got != tc.malformed {
				t.Errorf("hasMalformedSubagentCallIDs(%+v) = %t, want %t", tc.calls, got, tc.malformed)
			}
		})
	}
}
