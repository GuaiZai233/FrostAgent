package llm

import (
	"strconv"
	"testing"
	"time"
)

func TestUnsavedMarkersBoundedByLiveWork(t *testing.T) {
	var store subagentRunStore
	now := time.Now()
	for i := 0; i < 2*subagentResumeMaxEntries; i++ {
		session := strconv.Itoa(i)
		end := store.begin(subagentRunKey{session: session, owner: "owner", agent: "agent"})
		store.put(session, subagentSavedRun{runID: "old", owner: "owner", agent: "agent"}, now)
		store.markUnsaved(subagentRunKey{session: session, owner: "owner", agent: "agent"})
		end()
	}
	if len(store.activeCutoff) != 0 || len(store.runs) != subagentResumeMaxEntries {
		t.Fatalf("idle store retained %d cutoffs and %d runs", len(store.activeCutoff), len(store.runs))
	}
}

func TestUnsavedMarkerSurvivesClaimWithoutLeaking(t *testing.T) {
	var store subagentRunStore
	now := time.Now()
	store.put("s", subagentSavedRun{runID: "old", owner: "u", agent: "a"}, now)
	old, end, result := store.resume(subagentRunKey{session: "s", owner: "u", agent: "a"}, "old", now)
	if result != subagentResumed {
		t.Fatal("could not claim baseline checkpoint")
	}
	store.markUnsaved(subagentRunKey{session: "s", owner: "u", agent: "a"})
	if !store.restore(old, now) {
		t.Fatal("old checkpoint was not restored")
	}
	end()
	if len(store.activeCutoff) != 0 {
		t.Fatal("retained a cutoff after the last claim ended")
	}
	if _, ok := store.take(subagentRunKey{session: "s", owner: "u", agent: "a"}, SubagentResumeLatest, now); ok {
		t.Fatal("latest unexpectedly selected a superseded restored checkpoint")
	}
	if _, ok := store.take(subagentRunKey{session: "s", owner: "u", agent: "a"}, "old", now); !ok {
		t.Fatal("explicit resume must still work")
	}
}
