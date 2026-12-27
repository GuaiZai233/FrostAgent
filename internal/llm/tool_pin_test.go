package llm

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/toolhistory"
)

func TestToolPinRequiresCurrentVisibleResult(t *testing.T) {
	e, ctx, _ := historyEngine(t)
	run := mustRun(ctx)
	run.SessionID, run.ToolHistoryRunID = "private:fixture-actor", "fixture-run"
	session := NewSessionManager().GetOrCreate(run.SessionID)
	run.Epoch = session.Epoch()
	e.enableToolPins(&run, session)
	ctx = WithRunContext(ctx, run)
	const excerpt = "原文\n\"<fixture>"
	for _, tc := range []struct {
		name string
		edit func(*toolhistory.Record)
		text string
	}{
		{"previous run", func(r *toolhistory.Record) { r.RunID = "previous" }, excerpt},
		{"different session", func(r *toolhistory.Record) { r.TargetID = "other" }, excerpt},
		{"unreviewed", func(r *toolhistory.Record) { r.State = "executed" }, excerpt},
		{"restricted", func(r *toolhistory.Record) { r.Restricted = true }, excerpt},
		{"failed", func(r *toolhistory.Record) { r.Error = "private error" }, excerpt},
		{"pin receipt", func(r *toolhistory.Record) { r.Tool = PinToolResultName }, excerpt},
		{"raw only", nil, "fixture-secret-result"},
		{"argument", nil, "fixture-secret-arguments"},
		{"suffix", nil, "(ref_id: "},
		{"paraphrase", nil, "原文改写"},
		{"empty", nil, " \n"},
		{"oversized", nil, strings.Repeat("字", MaxPinExcerptChars+1)},
		{"valid", nil, excerpt},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := activityRecord(run.ToolHistoryRunID, "fixture_tool", "source", 0, "complete")
			r.ModelResultRaw = excerpt + strings.Repeat("字", MaxPinExcerptChars+1) + "\n(ref_id: " + r.RefID + ")"
			if tc.edit != nil {
				tc.edit(&r)
			}
			if err := e.ToolHistory.Save(ctx, r); err != nil {
				t.Fatal(err)
			}
			run.toolPins.observe([]ChatMessage{{Role: "tool", ToolHistoryRefID: r.RefID, Content: r.ModelResultRaw}})
			out := e.PrepareToolPin(ctx, r.RefID, tc.text)
			if tc.name != "valid" {
				if out.ContextPin != "" || !out.HistoryRestricted {
					t.Fatalf("unsafe pin: %+v", out)
				}
				return
			}
			var data map[string]string
			if strings.ContainsAny(out.ContextPin, "<\n") || json.Unmarshal([]byte(out.ContextPin), &data) != nil || data["excerpt"] != excerpt || data["ref_id"] != r.RefID || data["tool"] != r.Tool {
				t.Fatalf("excerpt must round-trip as one escaped JSON line: %q", out.ContextPin)
			}
			run.toolPins.lines = append(run.toolPins.lines, out.ContextPin)
			if dup := e.PrepareToolPin(ctx, r.RefID, excerpt); dup.ContextPin != "" {
				t.Fatal("duplicate pin")
			}
			for i := 1; i < maxPinsPerRun; i++ {
				out := e.PrepareToolPin(ctx, r.RefID, strings.Repeat("字", MaxPinExcerptChars-i+1))
				if out.ContextPin == "" {
					t.Fatalf("rejected valid Unicode excerpt: %+v", out)
				}
				run.toolPins.lines = append(run.toolPins.lines, out.ContextPin)
			}
			if extra := e.PrepareToolPin(ctx, r.RefID, "原文"); extra.ContextPin != "" {
				t.Fatal("unbounded pin batch")
			}
		})
	}
}

func TestToolPinSessionBoundary(t *testing.T) {
	e, ctx, _ := historyEngine(t)
	s := NewSessionManager().GetOrCreate("private:fixture-actor")
	for _, change := range []func(*RunContext){
		func(r *RunContext) { r.Mock = true },
		func(r *RunContext) { r.TempChat = &TempChat{} },
		func(r *RunContext) { r.Proactive = true },
		func(r *RunContext) { r.ActorUserID = "other" },
	} {
		run := mustRun(ctx)
		run.Epoch = s.Epoch()
		change(&run)
		e.enableToolPins(&run, s)
		if run.CanPinToolResult() {
			t.Fatalf("unexpected pin authority: %+v", run)
		}
	}
}

func TestToolPinCheckpointAndCompact(t *testing.T) {
	for _, group := range []bool{false, true} {
		e, ctx, _ := historyEngine(t)
		dir := t.TempDir()
		run := mustRun(ctx)
		run.SessionID, run.ToolHistoryRunID = "private:fixture-actor", "fixture-run"
		if group {
			run.RouteScope.Platform, run.RouteScope.GroupID, run.SessionID = "qq", "fixture-group", "group:fixture-group"
		}
		session := persistentManager(t, dir).GetOrCreate(run.SessionID)
		run.Epoch = session.Epoch()
		e.enableToolPins(&run, session)
		run.toolPins.lines = []string{`{"excerpt":"fixture-pin"}`}
		result := AgentRunResult{Silent: true, StaySilentCalled: true}
		e.commitToolPins(ctx, run, session, AgentRunResult{FinalMessage: &core.ChatMessage{}, OutputBlocked: true})
		e.commitToolPins(ctx, run, session, result)
		restored := persistentManager(t, dir).GetOrCreate(run.SessionID)
		if group {
			snapshot, ok := restored.SnapshotGroupCompact(1)
			if !ok || len(snapshot.Messages) != 1 || !strings.Contains(snapshot.Messages[0].Content, "fixture-pin") || !restored.CommitGroupCompact(snapshot, "summary") || len(restored.GroupCompactBufferMessages()) != 0 {
				t.Fatalf("group pin did not compact normally: %+v", snapshot)
			}
		} else {
			snapshot, err := restored.SnapshotPrivateCompact()
			if err != nil || len(snapshot.Messages) != 1 || !strings.Contains(contentToText(snapshot.Messages[0].Content), "fixture-pin") || !restored.CommitPrivateCompact(snapshot, "summary") {
				t.Fatalf("private pin did not compact normally: %+v %v", snapshot, err)
			}
			for _, msg := range restored.Snapshot() {
				if strings.Contains(contentToText(msg.Content), "fixture-pin") {
					t.Fatal("pin survived compaction outside the summary")
				}
			}
		}
		if err := session.ResetSession(nil); err != nil {
			t.Fatal(err)
		}
		e.commitToolPins(context.Background(), run, session, result)
		if len(session.Snapshot()) != 0 || len(session.GroupCompactBufferMessages()) != 0 {
			t.Fatal("a stale pin crossed reset")
		}
	}
}
