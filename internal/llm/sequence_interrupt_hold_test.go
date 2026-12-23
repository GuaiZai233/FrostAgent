package llm

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/core"
)

func TestSequenceInterruptHoldQueuesResetsAndBatches(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := &Engine{SessionManager: NewInactiveSessionManager(nil), MaxIterations: 2}
		s := e.SessionManager.GetOrCreate("group:interrupt-hold")

		var (
			mu       sync.Mutex
			batchReq core.ChatRequest
		)
		started := make(chan string, 16)
		batchStartedAt := make(chan time.Time, 1)
		e.Provider = injectionProvider(func(ctx context.Context, req core.ChatRequest) (*core.ChatResponse, error) {
			input := injectionText(req)
			started <- input
			if strings.HasPrefix(input, "other-") {
				return finalInjection("other-answer"), nil
			}
			if strings.HasPrefix(input, "burst-5") {
				batchStartedAt <- time.Now()
				mu.Lock()
				batchReq = req
				mu.Unlock()
				return finalInjection("batch-answer"), nil
			}
			<-ctx.Done()
			return nil, ctx.Err()
		})

		first := s.ReserveSequenceTurn("sender:A", true, false)
		lane := first.lane
		results := make([]chan AgentRunResult, 0, 5)
		start := func(turn *SessionTurn, input string) {
			result := make(chan AgentRunResult, 1)
			results = append(results, result)
			go func() { result <- injectionRun(e, s, turn, input, nil) }()
		}
		awaitStart := func(want string) {
			t.Helper()
			got := <-started
			if !strings.HasPrefix(got, want) {
				t.Fatalf("started request %q, want prefix %q", got, want)
			}
		}

		start(first, "burst-1")
		awaitStart("burst-1")
		start(s.ReserveSequenceTurn("sender:A", true, false), "burst-2")
		awaitStart("burst-2")
		start(s.ReserveSequenceTurn("sender:A", true, false), "burst-3")
		awaitStart("burst-3")

		lane.mu.Lock()
		streakBeforeTrigger := lane.interruptStreak
		lane.mu.Unlock()
		if streakBeforeTrigger != 2 {
			t.Fatalf("interrupt streak after two interruptions = %d, want 2", streakBeforeTrigger)
		}

		heldAt := time.Now()
		start(s.ReserveSequenceTurn("sender:A", true, false), "burst-4")
		lane.mu.Lock()
		streakAfterTrigger := lane.interruptStreak
		initialDeadline := lane.holdUntil
		lane.mu.Unlock()
		if streakAfterTrigger != 0 {
			t.Fatalf("interrupt streak after entering hold = %d, want 0", streakAfterTrigger)
		}
		if got := initialDeadline.Sub(heldAt); got != interruptHoldWindow {
			t.Fatalf("initial quiet window = %v, want %v", got, interruptHoldWindow)
		}

		// A second sender in the same session must keep running during A's hold.
		otherResult := make(chan AgentRunResult, 1)
		go func() {
			otherResult <- injectionRun(e, s, s.ReserveSequenceTurn("sender:B", true, false), "other-1", nil)
		}()
		awaitStart("other-1")
		if result := <-otherResult; result.Content != "other-answer" {
			t.Fatalf("other sender result = %+v", result)
		}

		// A message that arrives while held queues behind the batch and restarts
		// the whole quiet window, even when the caller did not request an interrupt.
		time.Sleep(interruptHoldWindow / 2)
		arrivedAt := time.Now()
		start(s.ReserveSequenceTurn("sender:A", false, false), "burst-5")
		lane.mu.Lock()
		extendedDeadline := lane.holdUntil
		lane.mu.Unlock()
		if want := arrivedAt.Add(interruptHoldWindow); !extendedDeadline.Equal(want) {
			t.Fatalf("extended deadline = %v, want %v", extendedDeadline, want)
		}

		// Move just past the original deadline but well before the reset one.
		// All waiting goroutines are durably blocked, so synctest advances only
		// to the root timer and cannot accidentally cross the new deadline.
		time.Sleep(interruptHoldWindow/2 + time.Nanosecond)
		select {
		case got := <-started:
			t.Fatalf("held batch started before the reset timer elapsed: %q", got)
		default:
		}

		if got := <-started; !strings.HasPrefix(got, "burst-5") {
			t.Fatalf("held batch started with %q, want only burst-5", got)
		}
		if got := <-batchStartedAt; !got.Equal(extendedDeadline) {
			t.Fatalf("held batch started at %v, want reset deadline %v", got, extendedDeadline)
		}

		for i, result := range results {
			got := <-result
			if i < 4 {
				if got.Content != "" || !got.Silent {
					t.Fatalf("interrupted turn %d leaked a result: %+v", i+1, got)
				}
				continue
			}
			if got.Content != "batch-answer" {
				t.Fatalf("batch turn result = %+v", got)
			}
		}

		mu.Lock()
		request := batchReq
		mu.Unlock()
		rendered := fmt.Sprint(request.Messages)
		last := -1
		for i := 1; i <= 5; i++ {
			needle := fmt.Sprintf("burst-%d", i)
			position := strings.Index(rendered, needle)
			if position < 0 || position <= last {
				t.Fatalf("batch request missing ordered input %q: %s", needle, rendered)
			}
			last = position
		}
		if strings.Count(rendered, "transient-background") != 1 {
			t.Fatalf("batch request should contain one transient background: %s", rendered)
		}
		synctest.Wait()
	})
}

func TestSequenceCompletedRequestResetsInterruptStreak(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := &Engine{SessionManager: NewInactiveSessionManager(nil), MaxIterations: 2}
		s := e.SessionManager.GetOrCreate("private:interrupt-reset")

		started := make(chan string, 8)
		e.Provider = injectionProvider(func(ctx context.Context, req core.ChatRequest) (*core.ChatResponse, error) {
			input := injectionText(req)
			started <- input
			if strings.HasPrefix(input, "complete-3") {
				return finalInjection("completed"), nil
			}
			<-ctx.Done()
			return nil, ctx.Err()
		})

		first := s.ReserveSequenceTurn("sender:A", true, false)
		lane := first.lane
		results := make([]chan AgentRunResult, 0, 5)
		start := func(turn *SessionTurn, input string) {
			result := make(chan AgentRunResult, 1)
			results = append(results, result)
			go func() { result <- injectionRun(e, s, turn, input, nil) }()
		}
		awaitStart := func(want string) {
			t.Helper()
			got := <-started
			if !strings.HasPrefix(got, want) {
				t.Fatalf("started request %q, want prefix %q", got, want)
			}
		}

		start(first, "complete-1")
		awaitStart("complete-1")
		start(s.ReserveSequenceTurn("sender:A", true, false), "complete-2")
		awaitStart("complete-2")
		start(s.ReserveSequenceTurn("sender:A", true, false), "complete-3")
		awaitStart("complete-3")
		if got := <-results[2]; got.Content != "completed" {
			t.Fatalf("normal completion result = %+v", got)
		}
		<-results[0]
		<-results[1]
		synctest.Wait()

		lane.mu.Lock()
		streakAfterCompletion := lane.interruptStreak
		lane.mu.Unlock()
		if streakAfterCompletion != 0 {
			t.Fatalf("streak after completed request = %d, want 0", streakAfterCompletion)
		}

		start(s.ReserveSequenceTurn("sender:A", true, false), "complete-4")
		awaitStart("complete-4")
		start(s.ReserveSequenceTurn("sender:A", true, false), "complete-5")
		awaitStart("complete-5")
		lane.mu.Lock()
		streak := lane.interruptStreak
		held := !lane.holdUntil.IsZero()
		lane.mu.Unlock()
		if streak != 1 || held {
			t.Fatalf("after a completed request, next interruption should start streak at 1 without hold: streak=%d held=%v", streak, held)
		}

		// Cancel the remaining blocked calls before returning.
		_ = s.ResetSession(nil)
		<-results[3]
		<-results[4]
		synctest.Wait()
	})
}

func TestTrackedDialogueProviderBoundsInFlightAccounting(t *testing.T) {
	s := NewInactiveSessionManager(nil).GetOrCreate("private:provider-boundary")
	turn := s.ReserveSequenceTurn("sender:A", true, false)
	defer turn.Done()
	s.PrepareTurnMessages(turn, "input", "input", nil)
	lane := turn.lane

	lane.mu.Lock()
	lane.interruptStreak = 2
	lane.mu.Unlock()
	if turn.modelInFlight.Load() {
		t.Fatal("reserving turn or preparing messages marked the provider request in flight")
	}

	var sawInFlight bool
	provider := trackedDialogueProvider{
		turn: turn,
		LLMProvider: injectionProvider(func(context.Context, core.ChatRequest) (*core.ChatResponse, error) {
			sawInFlight = turn.modelInFlight.Load()
			return finalInjection("ok"), nil
		}),
	}
	if _, err := provider.Chat(context.Background(), core.ChatRequest{}); err != nil {
		t.Fatalf("successful provider call: %v", err)
	}
	if !sawInFlight {
		t.Fatal("provider call was not marked in flight")
	}
	lane.mu.Lock()
	streakAfterSuccess := lane.interruptStreak
	lane.mu.Unlock()
	if turn.modelInFlight.Load() || streakAfterSuccess != 0 {
		t.Fatalf("successful provider return did not finish accounting: inFlight=%v streak=%d", turn.modelInFlight.Load(), streakAfterSuccess)
	}

	lane.mu.Lock()
	lane.interruptStreak = 2
	lane.mu.Unlock()
	provider.LLMProvider = injectionProvider(func(context.Context, core.ChatRequest) (*core.ChatResponse, error) {
		return nil, errors.New("synthetic provider failure")
	})
	if _, err := provider.Chat(context.Background(), core.ChatRequest{}); err == nil {
		t.Fatal("provider failure unexpectedly succeeded")
	}
	lane.mu.Lock()
	streakAfterFailure := lane.interruptStreak
	lane.mu.Unlock()
	if turn.modelInFlight.Load() || streakAfterFailure != 2 {
		t.Fatalf("failed provider call broke streak accounting: inFlight=%v streak=%d", turn.modelInFlight.Load(), streakAfterFailure)
	}

	provider.LLMProvider = injectionProvider(func(context.Context, core.ChatRequest) (*core.ChatResponse, error) {
		return nil, nil
	})
	if _, err := provider.Chat(context.Background(), core.ChatRequest{}); err != nil {
		t.Fatalf("synthetic nil response returned unexpected error: %v", err)
	}
	lane.mu.Lock()
	streakAfterNilResponse := lane.interruptStreak
	lane.mu.Unlock()
	if turn.modelInFlight.Load() || streakAfterNilResponse != 2 {
		t.Fatalf("malformed nil response broke streak accounting: inFlight=%v streak=%d", turn.modelInFlight.Load(), streakAfterNilResponse)
	}
}

func TestSequenceInterruptBeforeProviderDoesNotExtendStreak(t *testing.T) {
	s := NewInactiveSessionManager(nil).GetOrCreate("private:pre-provider")
	first := s.ReserveSequenceTurn("sender:A", true, false)
	s.PrepareTurnMessages(first, "first", "first", nil)
	lane := first.lane
	lane.mu.Lock()
	lane.interruptStreak = 2
	lane.mu.Unlock()

	second := s.ReserveSequenceTurn("sender:A", true, false)
	lane.mu.Lock()
	streak := lane.interruptStreak
	held := !lane.holdUntil.IsZero()
	lane.mu.Unlock()
	if streak != 2 || held {
		t.Fatalf("cancelling before provider.Chat changed streak accounting: streak=%d held=%v", streak, held)
	}

	// An explicit reset must also discard a pending hold armed on this lane.
	lane.mu.Lock()
	lane.holdUntil = time.Now().Add(interruptHoldWindow)
	lane.mu.Unlock()
	if err := s.ResetSession(nil); err != nil {
		t.Fatal(err)
	}
	lane.mu.Lock()
	streakAfterReset := lane.interruptStreak
	holdCleared := lane.holdUntil.IsZero()
	lane.mu.Unlock()
	if streakAfterReset != 0 || !holdCleared {
		t.Fatalf("session reset kept burst protection state: streak=%d cleared=%v", streakAfterReset, holdCleared)
	}
	first.Done()
	second.Done()
}
