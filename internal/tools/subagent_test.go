package tools_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/llm"
	"github.com/GuaiZai233/FrostAgent/internal/tools"
	"github.com/GuaiZai233/FrostAgent/subagent"
)

type fakeSubagentRunner struct {
	routeErr error
	run      func(ctx context.Context, def subagent.Definition, task llm.SubagentTask) (llm.SubagentReport, error)
	mu       sync.Mutex
	tasks    []llm.SubagentTask
}

func (f *fakeSubagentRunner) SubagentRouteError(llm.RunContext) error { return f.routeErr }

func (f *fakeSubagentRunner) ReportSubagentFailure(llm.RunContext, error) string {
	return "[FrostAgent 错误] 子Agent内部错误 (Ref_ID: fixture)"
}

func (f *fakeSubagentRunner) RunSubagent(ctx context.Context, def subagent.Definition, task llm.SubagentTask) (llm.SubagentReport, error) {
	f.mu.Lock()
	f.tasks = append(f.tasks, task)
	f.mu.Unlock()
	if f.run != nil {
		return f.run(ctx, def, task)
	}
	return llm.SubagentReport{Agent: def.Name, Status: llm.SubagentStatusOK, Report: "done: " + task.Task}, nil
}

func decodeSubagentResult(t *testing.T, out string) []llm.SubagentReport {
	t.Helper()
	var result struct {
		Notice  string               `json:"notice"`
		Results []llm.SubagentReport `json:"results"`
	}
	if err := json.Unmarshal([]byte(out), &result); err != nil {
		t.Fatalf("invalid tool output %q: %v", out, err)
	}
	if result.Notice == "" {
		t.Fatal("result must carry the untrusted-output notice")
	}
	return result.Results
}

func TestSubAgentToolRunsTasksInParallel(t *testing.T) {
	var running, peak atomic.Int32
	release := make(chan struct{})
	runner := &fakeSubagentRunner{run: func(ctx context.Context, def subagent.Definition, task llm.SubagentTask) (llm.SubagentReport, error) {
		now := running.Add(1)
		for {
			old := peak.Load()
			if now <= old || peak.CompareAndSwap(old, now) {
				break
			}
		}
		<-release
		running.Add(-1)
		return llm.SubagentReport{Agent: def.Name, Status: llm.SubagentStatusOK, Report: task.Task}, nil
	}}
	tool := tools.SubAgentTool(runner)
	done := make(chan string, 1)
	go func() {
		out, err := tool.ExecuteContext(context.Background(), `{"tasks":[{"agent":"Coder","task":"a"},{"agent":"coder","task":"b"},{"agent":"Coder","task":"c"}]}`)
		if err != nil {
			t.Errorf("execute: %v", err)
		}
		done <- out
	}()
	deadline := time.After(5 * time.Second)
	for peak.Load() < 3 {
		select {
		case <-deadline:
			t.Fatalf("tasks did not overlap, peak concurrency %d", peak.Load())
		case <-time.After(5 * time.Millisecond):
		}
	}
	close(release)
	results := decodeSubagentResult(t, <-done)
	if len(results) != 3 || results[0].Report != "a" || results[1].Report != "b" || results[2].Report != "c" {
		t.Fatalf("results out of order or missing: %+v", results)
	}
}

func TestSubAgentToolLimitsConcurrency(t *testing.T) {
	var running, peak atomic.Int32
	runner := &fakeSubagentRunner{run: func(ctx context.Context, def subagent.Definition, task llm.SubagentTask) (llm.SubagentReport, error) {
		now := running.Add(1)
		for {
			old := peak.Load()
			if now <= old || peak.CompareAndSwap(old, now) {
				break
			}
		}
		time.Sleep(30 * time.Millisecond)
		running.Add(-1)
		return llm.SubagentReport{Agent: def.Name, Status: llm.SubagentStatusOK}, nil
	}}
	out, err := tools.SubAgentTool(runner).ExecuteContext(context.Background(),
		`{"tasks":[{"agent":"Coder","task":"1"},{"agent":"Coder","task":"2"},{"agent":"Coder","task":"3"},{"agent":"Coder","task":"4"}]}`)
	if err != nil {
		t.Fatal(err)
	}
	if got := len(decodeSubagentResult(t, out)); got != 4 {
		t.Fatalf("got %d results, want 4", got)
	}
	if peak.Load() > 3 {
		t.Fatalf("peak concurrency %d exceeds the limit of 3", peak.Load())
	}
}

func TestSubAgentToolIsolatesFailures(t *testing.T) {
	runner := &fakeSubagentRunner{run: func(ctx context.Context, def subagent.Definition, task llm.SubagentTask) (llm.SubagentReport, error) {
		if task.Task == "boom" {
			panic("broken subagent")
		}
		return llm.SubagentReport{Agent: def.Name, Status: llm.SubagentStatusOK, Report: "fine"}, nil
	}}
	out, err := tools.SubAgentTool(runner).ExecuteContext(context.Background(), `{"tasks":[{"agent":"Coder","task":"boom"},{"agent":"Coder","task":"ok"}]}`)
	if err != nil {
		t.Fatal(err)
	}
	results := decodeSubagentResult(t, out)
	if results[0].Status != llm.SubagentStatusFailed || !strings.Contains(results[0].Report, "Ref_ID") {
		t.Fatalf("panic not turned into a failed report: %+v", results[0])
	}
	if strings.Contains(results[0].Report, "broken subagent") {
		t.Fatalf("panic text leaked to the main model: %q", results[0].Report)
	}
	if results[1].Status != llm.SubagentStatusOK {
		t.Fatalf("healthy task affected by the failing one: %+v", results[1])
	}
}

func TestSubAgentToolAcceptsLegacyArguments(t *testing.T) {
	runner := &fakeSubagentRunner{}
	out, err := tools.SubAgentTool(runner).ExecuteContext(context.Background(), `{"subagent_name":"Coder","content":"写个 hello world"}`)
	if err != nil {
		t.Fatal(err)
	}
	results := decodeSubagentResult(t, out)
	if len(results) != 1 || results[0].Report != "done: 写个 hello world" {
		t.Fatalf("legacy call = %+v", results)
	}
}

func TestSubAgentToolPassesTaskFields(t *testing.T) {
	runner := &fakeSubagentRunner{}
	_, err := tools.SubAgentTool(runner).ExecuteContext(context.Background(),
		`{"tasks":[{"agent":"Coder","task":"t","context":"c","files":["/sandbox/a.go \t"],"resume_run_id":"sa_1"}]}`)
	if err != nil {
		t.Fatal(err)
	}
	got := runner.tasks[0]
	if got.Task != "t" || got.Context != "c" || len(got.Files) != 1 || got.Files[0] != "/sandbox/a.go \t" || got.ResumeRunID != "sa_1" {
		t.Fatalf("task fields = %+v", got)
	}
}

func TestSubAgentToolRejectsBadArguments(t *testing.T) {
	cases := map[string]string{
		"unknown agent": `{"tasks":[{"agent":"Reviewer","task":"x"}]}`,
		"empty task":    `{"tasks":[{"agent":"Coder","task":"  "}]}`,
		"no tasks":      `{"tasks":[]}`,
		"too many":      `{"tasks":[{"agent":"Coder","task":"1"},{"agent":"Coder","task":"2"},{"agent":"Coder","task":"3"},{"agent":"Coder","task":"4"},{"agent":"Coder","task":"5"}]}`,
		"bad json":      `{`,
	}
	for name, args := range cases {
		runner := &fakeSubagentRunner{}
		if _, err := tools.SubAgentTool(runner).ExecuteContext(context.Background(), args); err == nil {
			t.Fatalf("%s: expected an error", name)
		}
		if len(runner.tasks) != 0 {
			t.Fatalf("%s: no task may start when arguments are invalid", name)
		}
	}
	_, err := tools.SubAgentTool(&fakeSubagentRunner{}).ExecuteContext(context.Background(), `{"tasks":[{"agent":"Reviewer","task":"x"}]}`)
	if err == nil || !strings.Contains(err.Error(), "Coder") {
		t.Fatalf("unknown agent error should list valid names: %v", err)
	}
}

func TestSubAgentToolRefusesWhenRouteDisabled(t *testing.T) {
	runner := &fakeSubagentRunner{routeErr: errors.New("model workload is disabled")}
	_, err := tools.SubAgentTool(runner).ExecuteContext(context.Background(), `{"tasks":[{"agent":"Coder","task":"x"}]}`)
	if err == nil || !strings.Contains(err.Error(), "不要再调用") || len(runner.tasks) != 0 {
		t.Fatalf("err = %v, tasks = %d", err, len(runner.tasks))
	}
}

func TestSubAgentToolPropagatesCancellation(t *testing.T) {
	runner := &fakeSubagentRunner{run: func(ctx context.Context, def subagent.Definition, task llm.SubagentTask) (llm.SubagentReport, error) {
		return llm.SubagentReport{}, context.Canceled
	}}
	_, err := tools.SubAgentTool(runner).ExecuteContext(context.Background(), `{"tasks":[{"agent":"Coder","task":"x"}]}`)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
}

func TestSubAgentToolSchemaListsAgents(t *testing.T) {
	tool := tools.SubAgentTool(&fakeSubagentRunner{})
	if tool.Name() != llm.SubagentToolName {
		t.Fatalf("name = %q", tool.Name())
	}
	if strings.Contains(tool.Description(), "send_message") {
		t.Fatal("description must not require a send_message call before delegating")
	}
	items := tool.Parameters()["properties"].(map[string]any)["tasks"].(map[string]any)["items"].(map[string]any)
	enum := items["properties"].(map[string]any)["agent"].(map[string]any)["enum"].([]string)
	if len(enum) == 0 || enum[0] != "Coder" {
		t.Fatalf("agent enum = %v", enum)
	}
}

func TestSubAgentToolPreservesParallelReportsWhenEnvelopeFits(t *testing.T) {
	// These four reports total 55 KiB, leaving room for the JSON envelope but
	// exceeding the old per-task allocation that reserved room for 12 steps.
	reports := map[string]string{
		"1": strings.Repeat("a", llm.SubagentReportLimit),
		"2": strings.Repeat("b", 13<<10),
		"3": strings.Repeat("c", 13<<10),
		"4": strings.Repeat("d", 13<<10),
	}
	runner := &fakeSubagentRunner{run: func(_ context.Context, def subagent.Definition, task llm.SubagentTask) (llm.SubagentReport, error) {
		return llm.SubagentReport{Agent: def.Name, Status: llm.SubagentStatusOK, Report: reports[task.Task]}, nil
	}}
	out, err := tools.SubAgentTool(runner).ExecuteContext(context.Background(),
		`{"tasks":[{"agent":"Coder","task":"1"},{"agent":"Coder","task":"2"},{"agent":"Coder","task":"3"},{"agent":"Coder","task":"4"}]}`)
	if err != nil {
		t.Fatal(err)
	}
	if len(out) > llm.MaxToolOutputBytes {
		t.Fatalf("output is %d bytes, above the %d byte tool output cap", len(out), llm.MaxToolOutputBytes)
	}
	results := decodeSubagentResult(t, out)
	if len(results) != len(reports) {
		t.Fatalf("got %d results, want %d", len(results), len(reports))
	}
	for i, task := range []string{"1", "2", "3", "4"} {
		if got := results[i]; got.Report != reports[task] || got.Status != llm.SubagentStatusOK {
			t.Fatalf("task %s: report is %d bytes (want %d), status %q", task, len(got.Report), len(reports[task]), got.Status)
		}
	}
}

func TestSubAgentToolKeepsResultWithinToolOutputCap(t *testing.T) {
	runner := &fakeSubagentRunner{run: func(ctx context.Context, def subagent.Definition, task llm.SubagentTask) (llm.SubagentReport, error) {
		steps := make([]llm.SubagentStep, 50)
		for i := range steps {
			steps[i] = llm.SubagentStep{Tool: "execute_command", Error: strings.Repeat("e", 500)}
		}
		return llm.SubagentReport{Agent: def.Name, Status: llm.SubagentStatusOK, Report: strings.Repeat("报告", llm.SubagentReportLimit), Steps: steps}, nil
	}}
	out, err := tools.SubAgentTool(runner).ExecuteContext(context.Background(),
		`{"tasks":[{"agent":"Coder","task":"1"},{"agent":"Coder","task":"2"},{"agent":"Coder","task":"3"},{"agent":"Coder","task":"4"}]}`)
	if err != nil {
		t.Fatal(err)
	}
	if len(out) > llm.MaxToolOutputBytes {
		t.Fatalf("output is %d bytes, above the %d byte tool output cap", len(out), llm.MaxToolOutputBytes)
	}
	for _, r := range decodeSubagentResult(t, out) {
		if len(r.Steps) > 12 {
			t.Fatalf("steps not capped: %d", len(r.Steps))
		}
	}
}

func TestSubAgentToolBudgetsEscapedJSON(t *testing.T) {
	// Each control character becomes six bytes once JSON-encoded. Reuse the
	// runner's steps across tasks to check the encoder leaves them untouched.
	stepError := strings.Repeat("\x02", 200)
	steps := make([]llm.SubagentStep, 12)
	for i := range steps {
		steps[i] = llm.SubagentStep{Tool: "execute_command", Error: stepError}
	}
	report := strings.Repeat("\x01<&>", llm.SubagentReportLimit)
	runner := &fakeSubagentRunner{run: func(_ context.Context, def subagent.Definition, _ llm.SubagentTask) (llm.SubagentReport, error) {
		return llm.SubagentReport{Agent: def.Name, Status: llm.SubagentStatusOK, Report: report, Steps: steps}, nil
	}}
	out, err := tools.SubAgentTool(runner).ExecuteContext(context.Background(),
		`{"tasks":[{"agent":"Coder","task":"1"},{"agent":"Coder","task":"2"},{"agent":"Coder","task":"3"},{"agent":"Coder","task":"4"}]}`)
	if err != nil {
		t.Fatal(err)
	}
	if len(out) > llm.MaxToolOutputBytes || !json.Valid([]byte(out)) {
		t.Fatalf("output is %d bytes (cap %d), valid JSON %t", len(out), llm.MaxToolOutputBytes, json.Valid([]byte(out)))
	}
	results := decodeSubagentResult(t, out)
	if len(results) != 4 {
		t.Fatalf("got %d results, want 4", len(results))
	}
	for _, got := range results {
		prefix, marked := strings.CutSuffix(got.Report, llm.SubagentTruncationNotice(false, false))
		if !marked || prefix == "" || !strings.HasPrefix(report, prefix) || got.Status != llm.SubagentStatusPartial {
			t.Fatalf("clipped report lost its prefix or truncation marker: %d bytes, marked = %t, status = %q", len(got.Report), marked, got.Status)
		}
		if len(got.Steps) != len(steps) || got.Steps[0].Error != stepError[:120] {
			t.Fatalf("steps failed to retain their bounded error text: %d steps", len(got.Steps))
		}
	}
	for _, step := range steps {
		if step.Error != stepError {
			t.Fatal("encoding mutated the runner's report")
		}
	}
}
