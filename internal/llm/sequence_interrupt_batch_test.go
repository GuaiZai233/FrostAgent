package llm

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/memory"
	"github.com/GuaiZai233/FrostAgent/internal/security"
	"github.com/GuaiZai233/FrostAgent/internal/skills"
)

func runInterruptBatchTurn(e *Engine, s *SessionContext, turn *SessionTurn, durable, prompt string, run RunContext, done chan<- AgentRunResult) {
	turn.Wait()
	messages, _, _ := s.PrepareTurnMessages(turn, durable, prompt, nil)
	run.Turn = turn
	run.SessionID = s.ID()
	run.Epoch = turn.Epoch()
	run.Mock = true
	if run.ActorPlatform == "" {
		run.ActorPlatform = "onebot"
	}
	if run.ActorUserID == "" {
		run.ActorUserID = "fixture-user"
	}
	result := e.RunMessagesWithContext(messages, run)
	turn.Done()
	done <- result
}

func armInterruptHold(turn *SessionTurn) {
	lane := turn.lane
	lane.mu.Lock()
	lane.holdUntil = time.Now().Add(interruptHoldWindow)
	lane.holdGate = make(chan struct{})
	turn.gate = lane.holdGate
	lane.mu.Unlock()
}

func captureInterruptBatchRequest(t *testing.T, engine *Engine) <-chan core.ChatRequest {
	t.Helper()
	requests := make(chan core.ChatRequest, 8)
	var calls atomic.Int32
	engine.Provider = injectionProvider(func(_ context.Context, req core.ChatRequest) (*core.ChatResponse, error) {
		calls.Add(1)
		requests <- req
		return finalInjection(fmt.Sprintf("answer-%d", calls.Load())), nil
	})
	return requests
}

func TestInterruptHoldRevalidatesAccessBeforeProvider(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		controller := security.NewController(t.TempDir())
		principal, err := security.NewPrincipal("onebot", "42")
		if err != nil {
			t.Fatal(err)
		}
		e := &Engine{
			SessionManager: NewInactiveSessionManager(nil),
			MaxIterations:  2,
			Security:       controller,
		}
		s := e.SessionManager.GetOrCreate("private:revoked-during-hold")
		var calls atomic.Int32
		e.Provider = injectionProvider(func(context.Context, core.ChatRequest) (*core.ChatResponse, error) {
			calls.Add(1)
			return finalInjection("must-not-run"), nil
		})

		turn := s.ReserveSequenceTurn("sender:A", true, false)
		armInterruptHold(turn)
		result := make(chan AgentRunResult, 1)
		go runInterruptBatchTurn(e, s, turn, "protected-input", "protected-input", RunContext{ActorPlatform: "onebot", ActorUserID: "42"}, result)
		synctest.Wait()

		if err := controller.Lock(principal, "locked during hold"); err != nil {
			t.Fatal(err)
		}
		time.Sleep(interruptHoldWindow + time.Nanosecond)

		got := <-result
		if !got.Silent || got.SilenceReason != "security_block" || got.Error == nil {
			t.Fatalf("revoked user did not stop as security_block: %+v", got)
		}
		if calls.Load() != 0 {
			t.Fatalf("provider called %d times after access was revoked", calls.Load())
		}
		synctest.Wait()
	})
}

func TestSequenceInterruptHoldRejectedProbeFallsBackToOwner(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := &Engine{SessionManager: NewInactiveSessionManager(nil), MaxIterations: 2}
		s := e.SessionManager.GetOrCreate("private:rejected-tail")
		requests := captureInterruptBatchRequest(t, e)

		owner := s.ReserveSequenceTurn("sender:A", true, false)
		armInterruptHold(owner)
		ownerResult := make(chan AgentRunResult, 1)
		go runInterruptBatchTurn(e, s, owner, "owner-input", "owner-input", RunContext{}, ownerResult)
		synctest.Wait()

		// Simulate an adapter that reserves the newest message but exits before
		// PrepareTurnMessages, for example after its own length check rejects it.
		probe := s.ReserveSequenceTurn("sender:A", true, false)
		if !probe.batchProbe {
			t.Fatal("message accepted during hold was not a probe")
		}
		probe.Wait()
		probe.Done()
		synctest.Wait()

		if got := <-requests; !strings.Contains(fmt.Sprint(got.Messages), "owner-input") {
			t.Fatalf("fallback owner request missing its input: %+v", got)
		}
		if got := <-ownerResult; got.Content != "answer-1" {
			t.Fatalf("fallback owner result = %+v", got)
		}
		if len(requests) != 0 {
			t.Fatalf("unexpected extra provider requests: %d", len(requests))
		}
		time.Sleep(interruptHoldWindow + time.Nanosecond)
		synctest.Wait()
	})
}

func TestSequenceInterruptHoldMergesAttachmentsAndQuotes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := &Engine{SessionManager: NewInactiveSessionManager(nil), MaxIterations: 2}
		s := e.SessionManager.GetOrCreate("group:batch-attachments")
		requests := captureInterruptBatchRequest(t, e)
		const imageURL = "https://example.invalid/synthetic-first.png"

		owner := s.ReserveSequenceTurn("sender:A", true, false)
		armInterruptHold(owner)
		ownerResult := make(chan AgentRunResult, 1)
		ownerPrompt := "User Message: look\n\n<reply_context>\nQUOTE-ONE\n</reply_context>" +
			"\n\n<group_running_summary>\nOLD-SUMMARY\n</group_running_summary>" +
			"\n\n<recent_group_messages>\nOLD-RECENT\n</recent_group_messages>"
		go runInterruptBatchTurn(e, s, owner, "first-durable", ownerPrompt, RunContext{
			DialogueAttachments: []core.ContentPart{{
				Type:     string(core.ContentPartTypeImage),
				ImageURL: &core.ImageURL{URL: imageURL},
			}},
		}, ownerResult)
		synctest.Wait()

		probe := s.ReserveSequenceTurn("sender:A", true, false)
		probeResult := make(chan AgentRunResult, 1)
		probePrompt := "User Message: explain\n\n<reply_context>\nQUOTE-TWO\n</reply_context>" +
			"\n\n<group_running_summary>\nNEW-SUMMARY\n</group_running_summary>" +
			"\n\n<recent_group_messages>\nNEW-RECENT\n</recent_group_messages>"
		go runInterruptBatchTurn(e, s, probe, "second-durable", probePrompt, RunContext{}, probeResult)
		synctest.Wait()
		time.Sleep(interruptHoldWindow + time.Nanosecond)

		req := <-requests
		rendered := fmt.Sprint(req.Messages)
		firstQuote, secondQuote := strings.Index(rendered, "QUOTE-ONE"), strings.Index(rendered, "QUOTE-TWO")
		if firstQuote < 0 || secondQuote < 0 || firstQuote >= secondQuote {
			t.Fatalf("quotes were lost or reordered: %s", rendered)
		}
		for _, stale := range []string{"OLD-SUMMARY", "OLD-RECENT"} {
			if strings.Contains(rendered, stale) {
				t.Fatalf("coalesced request repeated stale group context %q: %s", stale, rendered)
			}
		}
		for _, want := range []string{"NEW-SUMMARY", "NEW-RECENT"} {
			if strings.Count(rendered, want) != 1 {
				t.Fatalf("latest group context %q count = %d, want 1: %s", want, strings.Count(rendered, want), rendered)
			}
		}

		foundAttachment := false
		for _, message := range req.Messages {
			parts, ok := message.Content.([]core.ContentPart)
			if !ok || len(parts) == 0 || parts[0].Type != string(core.ContentPartTypeText) {
				continue
			}
			if !strings.Contains(parts[0].Text, "QUOTE-ONE") {
				continue
			}
			for _, part := range parts[1:] {
				if part.Type == string(core.ContentPartTypeImage) && part.ImageURL != nil && part.ImageURL.URL == imageURL {
					foundAttachment = true
				}
			}
		}
		if !foundAttachment {
			t.Fatalf("first message's vetted native attachment was not attached to its own text: %+v", req.Messages)
		}
		if got := <-ownerResult; !got.Silent || got.Content != "" {
			t.Fatalf("superseded owner result = %+v", got)
		}
		if got := <-probeResult; got.Content != "answer-1" {
			t.Fatalf("batch result = %+v", got)
		}
		synctest.Wait()
	})
}

func TestSequenceInterruptHoldMergesWarningsWithoutCarryover(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := &Engine{SessionManager: NewInactiveSessionManager(nil), MaxIterations: 2}
		s := e.SessionManager.GetOrCreate("private:batch-warnings")
		requests := captureInterruptBatchRequest(t, e)

		owner := s.ReserveSequenceTurn("sender:A", true, false)
		armInterruptHold(owner)
		ownerResult := make(chan AgentRunResult, 1)
		go runInterruptBatchTurn(e, s, owner, "first", "first", RunContext{
			SecurityNotice: "WARN-SHARED\n\nWARN-OLD",
		}, ownerResult)
		synctest.Wait()

		probe := s.ReserveSequenceTurn("sender:A", true, false)
		probeResult := make(chan AgentRunResult, 1)
		go runInterruptBatchTurn(e, s, probe, "second", "second", RunContext{
			SecurityNotice: "WARN-SHARED\n\nWARN-NEW",
		}, probeResult)
		synctest.Wait()
		time.Sleep(interruptHoldWindow + time.Nanosecond)

		batch := fmt.Sprint((<-requests).Messages)
		for want, count := range map[string]int{"WARN-SHARED": 1, "WARN-OLD": 1, "WARN-NEW": 1} {
			if got := strings.Count(batch, want); got != count {
				t.Fatalf("batch warning %q count = %d, want %d: %s", want, got, count, batch)
			}
		}
		<-ownerResult
		if got := <-probeResult; got.Content != "answer-1" {
			t.Fatalf("batch result = %+v", got)
		}
		synctest.Wait()

		next := s.ReserveSequenceTurn("sender:A", true, false)
		nextResult := make(chan AgentRunResult, 1)
		go runInterruptBatchTurn(e, s, next, "third", "third", RunContext{}, nextResult)
		nextReq := fmt.Sprint((<-requests).Messages)
		if strings.Contains(nextReq, "WARN-") {
			t.Fatalf("batch-only security warning leaked into the next task: %s", nextReq)
		}
		if got := <-nextResult; got.Content != "answer-2" {
			t.Fatalf("next task result = %+v", got)
		}
		synctest.Wait()
	})
}

func TestInterruptedBatchReplayDoesNotDuplicateAttachments(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := &Engine{SessionManager: NewInactiveSessionManager(nil), MaxIterations: 2}
		s := e.SessionManager.GetOrCreate("group:batch-replay")
		const imageURL = "https://example.invalid/replay.png"

		startedFirst := make(chan struct{})
		requests := make(chan core.ChatRequest, 2)
		var calls atomic.Int32
		e.Provider = injectionProvider(func(ctx context.Context, req core.ChatRequest) (*core.ChatResponse, error) {
			if calls.Add(1) == 1 {
				close(startedFirst)
				<-ctx.Done()
				return nil, ctx.Err()
			}
			requests <- req
			return finalInjection("replayed-answer"), nil
		})

		owner := s.ReserveSequenceTurn("sender:A", true, false)
		armInterruptHold(owner)
		ownerResult := make(chan AgentRunResult, 1)
		go runInterruptBatchTurn(e, s, owner, "first-input", "first-input", RunContext{
			DialogueAttachments: []core.ContentPart{{
				Type:     string(core.ContentPartTypeImage),
				ImageURL: &core.ImageURL{URL: imageURL},
			}},
		}, ownerResult)
		synctest.Wait()

		probe := s.ReserveSequenceTurn("sender:A", true, false)
		probeResult := make(chan AgentRunResult, 1)
		go runInterruptBatchTurn(e, s, probe, "second-input", "second-input", RunContext{}, probeResult)
		synctest.Wait()
		time.Sleep(interruptHoldWindow + time.Nanosecond)
		<-startedFirst

		// Interrupt the replayed batch while its provider call is in flight.
		next := s.ReserveSequenceTurn("sender:A", true, false)
		nextResult := make(chan AgentRunResult, 1)
		go runInterruptBatchTurn(e, s, next, "third-input", "third-input", RunContext{}, nextResult)
		req := <-requests
		if got := <-ownerResult; !got.Silent {
			t.Fatalf("superseded owner result = %+v", got)
		}
		if got := <-probeResult; !got.Silent {
			t.Fatalf("interrupted batch result = %+v", got)
		}
		if got := <-nextResult; got.Content != "replayed-answer" {
			t.Fatalf("next result = %+v", got)
		}

		count := 0
		for _, message := range req.Messages {
			parts, ok := message.Content.([]core.ContentPart)
			if !ok {
				continue
			}
			for _, part := range parts {
				if part.ImageURL != nil && part.ImageURL.URL == imageURL {
					count++
				}
			}
		}
		if count != 1 {
			t.Fatalf("replayed request contains %d copies of the prior attachment, want 1: %+v", count, req.Messages)
		}
		rendered := fmt.Sprint(req.Messages)
		for _, input := range []string{"first-input", "second-input", "third-input"} {
			if !strings.Contains(rendered, input) {
				t.Fatalf("replayed request lost %q: %s", input, rendered)
			}
		}
		synctest.Wait()
	})
}

func TestTerminalBatchFailureClearsWarningsForNextTask(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := &Engine{SessionManager: NewInactiveSessionManager(nil), MaxIterations: 2}
		s := e.SessionManager.GetOrCreate("private:terminal-batch-failure")
		requests := make(chan core.ChatRequest, 2)
		var calls atomic.Int32
		e.Provider = injectionProvider(func(_ context.Context, req core.ChatRequest) (*core.ChatResponse, error) {
			if calls.Add(1) == 1 {
				return nil, fmt.Errorf("synthetic terminal provider failure")
			}
			requests <- req
			return finalInjection("fresh-answer"), nil
		})

		failed := s.ReserveSequenceTurn("sender:A", true, false)
		failedResult := make(chan AgentRunResult, 1)
		go runInterruptBatchTurn(e, s, failed, "failed-input", "failed-input", RunContext{
			SecurityNotice: "WARN-BATCH-ONLY",
		}, failedResult)
		if got := <-failedResult; got.Error == nil {
			t.Fatalf("provider failure did not fail the batch: %+v", got)
		}
		synctest.Wait()

		lane := failed.lane
		lane.mu.Lock()
		remaining := len(lane.batchInputs)
		lane.mu.Unlock()
		if remaining != 0 {
			t.Fatalf("terminal failure retained %d batch inputs", remaining)
		}

		next := s.ReserveSequenceTurn("sender:A", true, false)
		nextResult := make(chan AgentRunResult, 1)
		go runInterruptBatchTurn(e, s, next, "fresh-input", "fresh-input", RunContext{}, nextResult)
		req := <-requests
		if got := fmt.Sprint(req.Messages); strings.Contains(got, "WARN-BATCH-ONLY") {
			t.Fatalf("terminal batch warning leaked into fresh task: %s", got)
		}
		if got := <-nextResult; got.Content != "fresh-answer" {
			t.Fatalf("fresh task result = %+v", got)
		}
		synctest.Wait()
	})
}

func TestRejectedHoldTriggerDoesNotLeaveOrphanGate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := &Engine{SessionManager: NewInactiveSessionManager(nil), MaxIterations: 2}
		s := e.SessionManager.GetOrCreate("private:rejected-trigger")
		requests := captureInterruptBatchRequest(t, e)

		trigger := s.ReserveSequenceTurn("sender:A", true, false)
		armInterruptHold(trigger)
		trigger.Wait()
		trigger.Done() // rejected before PrepareTurnMessages, e.g. input too long
		time.Sleep(time.Second)

		next := s.ReserveSequenceTurn("sender:A", true, false)
		nextResult := make(chan AgentRunResult, 1)
		go runInterruptBatchTurn(e, s, next, "next-input", "next-input", RunContext{}, nextResult)
		if got := <-requests; !strings.Contains(fmt.Sprint(got.Messages), "next-input") {
			t.Fatalf("normal message after rejected trigger missed its input: %+v", got)
		}
		if got := <-nextResult; got.Content != "answer-1" {
			t.Fatalf("next result = %+v", got)
		}
		synctest.Wait()
	})
}

type failingSkillPolicy struct {
	reject string
}

func (p failingSkillPolicy) Activate(_ context.Context, _ skills.Turn, prompt string) error {
	if strings.Contains(prompt, p.reject) {
		return errors.New("synthetic disabled skill")
	}
	return nil
}

func (failingSkillPolicy) Prompt(context.Context, skills.Turn) (string, error) {
	return "", nil
}

func TestRejectedSkillProbePreservesAcceptedOwner(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := &Engine{
			SessionManager: NewInactiveSessionManager(nil),
			MaxIterations:  2,
			SkillPolicy:    failingSkillPolicy{reject: "/forbidden-skill"},
		}
		s := e.SessionManager.GetOrCreate("private:rejected-skill-probe")
		requests := captureInterruptBatchRequest(t, e)

		owner := s.ReserveSequenceTurn("sender:A", true, false)
		armInterruptHold(owner)
		ownerResult := make(chan AgentRunResult, 1)
		go runInterruptBatchTurn(e, s, owner, "accepted-question", "accepted-question", RunContext{}, ownerResult)
		synctest.Wait()

		probe := s.ReserveSequenceTurn("sender:A", true, false)
		probeResult := make(chan AgentRunResult, 1)
		go runInterruptBatchTurn(e, s, probe, "/forbidden-skill", "/forbidden-skill", RunContext{
			MemorySource: memory.GroupMessage{Content: "/forbidden-skill"},
		}, probeResult)
		if got := <-probeResult; got.Error == nil {
			t.Fatalf("disabled skill command unexpectedly succeeded: %+v", got)
		}
		synctest.Wait()
		if owner.Interrupted() {
			t.Fatal("rejected skill probe canceled the accepted fallback owner")
		}
		time.Sleep(interruptHoldWindow + time.Nanosecond)

		req := <-requests
		rendered := fmt.Sprint(req.Messages)
		if !strings.Contains(rendered, "accepted-question") || strings.Contains(rendered, "/forbidden-skill") {
			t.Fatalf("fallback request has wrong inputs: %s", rendered)
		}
		if got := <-ownerResult; got.Content != "answer-1" {
			t.Fatalf("fallback owner result = %+v", got)
		}
		synctest.Wait()
	})
}

func TestKnownEmptyReplyContextDoesNotScrapeGroupBackground(t *testing.T) {
	base := "User Message: follow up"
	prompt := base + "\n\n<group_running_summary>\nbackground-only\n<reply_context>background-only</reply_context>\n</group_running_summary>"
	got := fmt.Sprint(withPreviousReplyContext(base, prompt, "", true))
	if strings.Contains(got, "background-only") || got != base {
		t.Fatalf("known-empty reply context scraped old group background: %q", got)
	}
}
