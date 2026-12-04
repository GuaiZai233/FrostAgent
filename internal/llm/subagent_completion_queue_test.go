package llm

import (
	"context"
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestSubagentCompletionQueueCancellationPreservesFIFO(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		session := &SessionContext{}
		const key = "sender:fixture"
		first := session.ReserveSequenceTurn(key, false, false)
		first.Wait()
		ctx, cancel := context.WithCancel(context.Background())
		discard := session.ReserveSubagentCompletionTurn(ctx, key, first.Epoch())
		deadline, stop := context.WithTimeout(context.Background(), time.Minute)
		defer stop()
		expire := session.ReserveSubagentCompletionTurn(deadline, key, first.Epoch())
		kept := session.ReserveSubagentCompletionTurn(context.Background(), key, first.Epoch())
		last := session.ReserveSequenceTurn(key, false, false)
		wait := func(turn *SessionTurn) <-chan bool {
			called := make(chan bool, 1)
			go func() { called <- turn.WaitForCompletion() }()
			return called
		}
		discarded, expired, keptReady := wait(discard), wait(expire), wait(kept)
		lastReady := make(chan struct{})
		go func() { last.Wait(); close(lastReady) }()
		synctest.Wait() // all waiters have started before any cancellation
		cancel()
		if <-discarded {
			t.Fatal("canceled completion admitted")
		}
		time.Sleep(time.Minute) // advance the bubble clock to the deadline
		if <-expired || !errors.Is(expire.Context().Err(), context.DeadlineExceeded) {
			t.Fatal("expired completion admitted or did not observe deadline")
		}
		synctest.Wait()
		select {
		case <-keptReady:
			t.Fatal("live completion overtook the unfinished dialogue")
		case <-lastReady:
			t.Fatal("ordinary successor overtook a predecessor")
		default:
		}
		first.Done()
		if !<-keptReady {
			t.Fatal("live completion not admitted")
		}
		synctest.Wait()
		select {
		case <-lastReady:
			t.Fatal("ordinary successor overtook the live completion")
		default:
		}
		kept.Done()
		<-lastReady
		last.Done()
	})
}

func TestSubagentCompletionQueueRepeatedCancellationReclaimsTail(t *testing.T) {
	session := &SessionContext{}
	const key = "tempchat:fixture"
	barrier := session.ReserveSubagentCompletionTurn(context.Background(), key, session.Epoch())
	barrier.Wait()
	for range 256 {
		ctx, cancel := context.WithCancel(context.Background())
		queued := session.ReserveSubagentCompletionTurn(ctx, key, barrier.Epoch())
		cancel()
		if queued.WaitForCompletion() {
			t.Fatal("canceled completion admitted")
		}
		if session.sequences[key] != barrier.lane || barrier.lane.tail != barrier || barrier.next != nil {
			t.Fatal("cancellation retained queue nodes or lost the live barrier")
		}
	}
	barrier.Done()
	if _, ok := session.sequences[key]; ok {
		t.Fatal("empty ephemeral lane was not reclaimed")
	}
}

func TestSubagentCompletionPreservesPendingSlashInput(t *testing.T) {
	engine, session, _, _ := skillConcurrencyFixture(t)
	const key = "sender:fixture"
	first := session.ReserveSequenceTurn(key, false, false)
	first.Wait()
	const slash = "/alpha ordinary-only"
	messages, _, _ := session.PrepareTurnMessages(first, slash, slash, nil)
	wake := session.ReserveSubagentCompletionTurn(context.Background(), key, first.Epoch())
	next := session.ReserveSequenceTurn(key, true, false)
	turnCtx := func(turn *SessionTurn) context.Context {
		return withRunContext(turn.Context(), RunContext{Turn: turn, Epoch: turn.Epoch(), SkillState: turn.SkillSession()})
	}
	if err := engine.activateRequestedSkill(turnCtx(first), messages); !errors.Is(err, context.Canceled) {
		t.Fatalf("interrupted input did not remain pending: %v", err)
	}
	first.Done()
	if !wake.WaitForCompletion() {
		t.Fatal("live wake was not admitted")
	}
	if err := engine.activateRequestedSkill(turnCtx(wake), []ChatMessage{{Role: "user", Content: "/bravo stale-history"}}); err != nil {
		t.Fatal(err)
	}
	if got := wake.SkillSession().skillSnapshot(); len(got) != 0 {
		t.Fatalf("completion activated slash input: %v", got)
	}
	wake.Done()
	next.Wait()
	defer next.Done()
	messages, _, _ = session.PrepareTurnMessages(next, "continue", "continue", nil)
	if err := engine.activateRequestedSkill(turnCtx(next), messages); err != nil {
		t.Fatal(err)
	}
	prompt, err := engine.skillMessages(turnCtx(next), nil)
	if err != nil || len(prompt) != 1 || !strings.Contains(prompt[0].Content.(string), "INSTRUCTIONS-alpha ordinary-only") {
		t.Fatalf("ordinary successor lost slash activation: %v, %v", prompt, err)
	}
}
