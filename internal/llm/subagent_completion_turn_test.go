package llm

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/GuaiZai233/FrostAgent/internal/core"
)

func TestSubagentCompletionTurnPreservesInterruptedDialogue(t *testing.T) {
	session := &SessionContext{}
	const lane = "sender:fixture"
	first := session.ReserveSequenceTurn(lane, false, false)
	first.Wait()
	parent := &BillingRunState{TaskID: "parent", BillingActive: true}
	messages, _, _ := session.PrepareTurnMessages(first, "ordinary input", "ordinary input", parent)
	first.saveTranscript(append(messages, ChatMessage{Role: "tool", Content: "ordinary retained tool result"}))
	if !first.memoryState(true) {
		t.Fatal("fixture did not establish ordinary memory state")
	}

	wake := session.ReserveSubagentCompletionTurn(context.Background(), lane, first.Epoch())
	if wake == nil || first.Interrupted() || wake.wait != first.done {
		t.Fatal("completion should queue behind its predecessor without interrupting it")
	}
	injected := session.ReserveSequenceTurn(lane, true, false)
	if !first.Interrupted() || wake.Interrupted() || injected.wait != wake.done {
		t.Fatal("injection must interrupt dialogue but not the queued completion")
	}
	first.Done()
	wake.Wait()
	if wake.SkillSession() == nil || wake.SkillSession() == first.SkillSession() || wake.memoryState(false) || wake.UnreportedReceipt(nil) != "" {
		t.Fatal("completion inherited private dialogue state")
	}
	if _, _, id := session.PrepareTurnMessages(wake, "not real input", "", nil); id != 0 {
		t.Fatal("completion was allowed to append a synthetic user input")
	}
	wake.saveTranscript([]ChatMessage{{Role: "tool", Content: "internal completion content"}})
	log := NewPublicReplyLog(session, wake.Epoch())
	log.RecordFinalProgress("public completion response", wake)
	wake.Done()
	injected.Wait()
	defer injected.Done()
	got, ledger, _ := session.PrepareTurnMessages(injected, "ordinary interruption", "ordinary interruption", &BillingRunState{TaskID: "fresh"})
	if ledger != parent || !injected.memoryState(false) {
		t.Fatal("interrupted dialogue did not retain its billing and memory state through the wake")
	}
	all := fmt.Sprint(got)
	if !strings.Contains(all, "ordinary retained tool result") || strings.Count(all, "public completion response") != 1 || strings.Contains(all, "internal completion content") || strings.Contains(all, "not real input") {
		t.Fatalf("incorrect ordinary transcript: %s", all)
	}
}

func TestSubagentCompletionTurnReclaimsEphemeralLaneAndRejectsStaleEpoch(t *testing.T) {
	session := &SessionContext{}
	const lane = "tempchat:fixture"
	epoch := session.Epoch()
	barrier := session.ReserveSubagentCompletionTurn(context.Background(), lane, epoch)
	wake := session.ReserveSubagentCompletionTurn(context.Background(), lane, epoch)
	if barrier == nil || wake == nil || wake.wait != barrier.done {
		t.Fatal("temporary wake did not queue behind its barrier")
	}
	barrier.Wait()
	barrier.Done()
	wake.Wait()
	if session.sequences[lane] != wake.lane {
		t.Fatal("lane was reclaimed while the wake was still reserved")
	}
	wake.Done()
	if _, ok := session.sequences[lane]; ok {
		t.Fatal("temporary lane was not reclaimed")
	}
	session.AddMessage(core.ChatMessage{Role: core.RoleUser, Content: "old epoch"})
	stale := session.ReserveSubagentCompletionTurn(context.Background(), lane, epoch)
	if err := session.ResetSession(nil); err != nil {
		t.Fatal(err)
	}
	if !stale.Interrupted() || session.ReserveSubagentCompletionTurn(context.Background(), lane, epoch) != nil {
		t.Fatal("old completion can execute after reset")
	}
	fresh := session.ReserveSubagentCompletionTurn(context.Background(), lane, session.Epoch())
	stale.Wait()
	stale.Done()
	if fresh == nil || session.sequences[lane] != fresh.lane || fresh.Interrupted() {
		t.Fatal("old completion cleanup removed the new epoch lane")
	}
	fresh.Wait()
	fresh.Done()
}
