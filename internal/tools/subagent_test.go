package tools_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/GuaiZai233/FrostAgent/internal/llm"
	"github.com/GuaiZai233/FrostAgent/internal/tools"
)

type fakeSubagentDispatcher struct {
	routeErr     error
	admissionErr error
	batches      [][]llm.SubagentDispatchTask
}

func (f *fakeSubagentDispatcher) SubagentRouteError(llm.RunContext) error { return f.routeErr }

func (f *fakeSubagentDispatcher) DispatchSubagents(ctx context.Context, tasks []llm.SubagentDispatchTask) ([]llm.SubagentTicket, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if f.admissionErr != nil {
		return nil, f.admissionErr
	}
	f.batches = append(f.batches, tasks)
	tickets := make([]llm.SubagentTicket, len(tasks))
	for i, task := range tasks {
		tickets[i] = llm.SubagentTicket{Agent: task.Agent, TaskID: fmt.Sprintf("ticket-%d-%d", len(f.batches), i)}
	}
	return tickets, nil
}

func TestSubAgentToolReturnsAdmissionTickets(t *testing.T) {
	dispatcher := &fakeSubagentDispatcher{}
	tool := tools.SubAgentTool(dispatcher)
	for i, args := range []string{
		`{"tasks":[{"agent":" coder ","task":"a","context":"constraints","files":["/sandbox/a.go \t"],"resume_run_id":"previous"},{"agent":"Coder","task":"b"}]}`,
		`{"subagent_name":"Coder","content":"follow-up"}`,
	} {
		out, err := tool.ExecuteContext(context.Background(), args)
		if err != nil {
			t.Fatal(err)
		}
		var result struct {
			Accepted []llm.SubagentTicket `json:"accepted"`
		}
		dec := json.NewDecoder(strings.NewReader(out))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&result); err != nil {
			t.Fatal(err)
		}
		if len(result.Accepted) != 2-i {
			t.Fatalf("call %d returned %+v", i, result)
		}
		for j, ticket := range result.Accepted {
			if ticket.TaskID != fmt.Sprintf("ticket-%d-%d", i+1, j) || ticket.Agent != "Coder" {
				t.Fatalf("unexpected ticket for call %d task %d: %+v", i, j, ticket)
			}
		}
	}
	want := [][]llm.SubagentDispatchTask{
		{
			{Agent: "Coder", SubagentTask: llm.SubagentTask{Task: "a", Context: "constraints", Files: []string{"/sandbox/a.go \t"}, ResumeRunID: "previous"}},
			{Agent: "Coder", SubagentTask: llm.SubagentTask{Task: "b"}},
		},
		{{Agent: "Coder", SubagentTask: llm.SubagentTask{Task: "follow-up"}}},
	}
	if !reflect.DeepEqual(dispatcher.batches, want) {
		t.Fatalf("dispatched %+v, want %+v", dispatcher.batches, want)
	}
}

func TestSubAgentToolRejectsBadArguments(t *testing.T) {
	cases := map[string]string{
		"unknown agent": `{"tasks":[{"agent":"Coder","task":"valid"},{"agent":"Reviewer","task":"x"}]}`,
		"empty task":    `{"tasks":[{"agent":"Coder","task":"  "}]}`,
		"no tasks":      `{"tasks":[]}`,
		"too many":      `{"tasks":[{"agent":"Coder","task":"1"},{"agent":"Coder","task":"2"},{"agent":"Coder","task":"3"},{"agent":"Coder","task":"4"},{"agent":"Coder","task":"5"}]}`,
		"bad json":      `{`,
	}
	for name, args := range cases {
		t.Run(name, func(t *testing.T) {
			dispatcher := &fakeSubagentDispatcher{}
			out, err := tools.SubAgentTool(dispatcher).ExecuteContext(context.Background(), args)
			if err == nil || out != "" || len(dispatcher.batches) != 0 {
				t.Fatalf("out=%q err=%v batches=%v", out, err, dispatcher.batches)
			}
			if name == "unknown agent" && !strings.Contains(err.Error(), "Coder") {
				t.Fatalf("unknown agent error should list valid names: %v", err)
			}
		})
	}
}

func TestSubAgentToolReturnsAdmissionErrors(t *testing.T) {
	const args = `{"tasks":[{"agent":"Coder","task":"x"}]}`
	disabled := errors.New("model workload is disabled")
	busy := errors.New("queue is full")
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	for _, tc := range []struct {
		name       string
		ctx        context.Context
		dispatcher *fakeSubagentDispatcher
		want       error
	}{
		{"disabled", context.Background(), &fakeSubagentDispatcher{routeErr: disabled}, disabled},
		{"busy", context.Background(), &fakeSubagentDispatcher{admissionErr: busy}, busy},
		{"canceled", canceled, &fakeSubagentDispatcher{}, context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := tools.SubAgentTool(tc.dispatcher).ExecuteContext(tc.ctx, args)
			if !errors.Is(err, tc.want) || out != "" || len(tc.dispatcher.batches) != 0 {
				t.Fatalf("out=%q err=%v batches=%v", out, err, tc.dispatcher.batches)
			}
		})
	}
}

func TestSubAgentToolSchemaListsAgents(t *testing.T) {
	tool := tools.SubAgentTool(&fakeSubagentDispatcher{})
	if tool.Name() != llm.SubagentToolName {
		t.Fatalf("name = %q", tool.Name())
	}
	if strings.Contains(tool.Description(), "send_message") || !strings.Contains(tool.Description(), "task_id") || !strings.Contains(tool.Description(), "run_id") {
		t.Fatalf("unexpected dispatch instructions: %s", tool.Description())
	}
	items := tool.Parameters()["properties"].(map[string]any)["tasks"].(map[string]any)["items"].(map[string]any)
	enum := items["properties"].(map[string]any)["agent"].(map[string]any)["enum"].([]string)
	if len(enum) == 0 || enum[0] != "Coder" {
		t.Fatalf("agent enum = %v", enum)
	}
}
