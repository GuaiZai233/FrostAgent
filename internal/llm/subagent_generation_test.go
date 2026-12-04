package llm

import (
	"context"
	"testing"
	"time"
)

func TestSubagentLateCheckpointCannotInvalidateReplacement(t *testing.T) {
	var store subagentRunStore
	now := time.Now()
	oldLife, retire := context.WithCancel(context.Background())
	live, stop := context.WithCancel(context.Background())
	defer stop()
	old := subagentSavedRun{session: "fixture", owner: "actor", agent: "Coder", epoch: 1, lifetime: oldLife, runID: "old"}
	replacement := old
	replacement.lifetime, replacement.runID = live, "new"
	end := store.begin(old.key())
	defer end()
	retire()
	if !store.put(replacement.session, replacement, now) || store.put(old.session, old, now) {
		t.Fatal("store did not isolate the replacement generation")
	}
	store.markUnsaved(old.key())
	saved, release, state := store.resume(replacement.key(), SubagentResumeLatest, now)
	if state != subagentResumed || saved.runID != replacement.runID {
		t.Fatalf("late completion changed replacement latest: %v, %q", state, saved.runID)
	}
	release()
}
